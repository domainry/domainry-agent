// Package saas exposes the HTTP server for a standalone Agent deployment.
package saas

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-foundation/httpresponse"
	"github.com/domainry/domainry-foundation/modulehttp"
	"github.com/domainry/domainry-foundation/telemetry"
)

const maxRequestBytes = 2 << 20

type Config struct {
	APIKey                string
	Conversations         agentsdk.ConversationService
	ConversationRuntimeID string
	ConversationTenantID  string // optional fixed scope of a standalone deployment
	Runner                agentsdk.TaskRunner
	Interactive           agentsdk.InteractiveRunner
	DialogState           agentsdk.AgentDialogStateService
	Repositories          agentpersistence.Binding
	Lifecycle             dataaccess.LifecycleBatchRepository
}
type Server struct {
	config  Config
	handler http.Handler
}

func New(config Config) (*Server, error) {
	if config.Conversations != nil && strings.TrimSpace(config.ConversationRuntimeID) == "" {
		return nil, fmt.Errorf("conversation runtime identity required")
	}
	s := &Server{config: config}
	mux := http.NewServeMux()
	handlers := map[string]http.Handler{
		actionAgentSaaSDescriptorRead: http.HandlerFunc(s.descriptor), actionAgentSaaSReadinessRead: http.HandlerFunc(s.ready),
		actionAgentSaaSTaskProviderStart: http.HandlerFunc(s.start), actionAgentSaaSTaskProviderPoll: http.HandlerFunc(s.poll), actionAgentSaaSTaskProviderCancel: http.HandlerFunc(s.cancel),
		actionAgentSaaSInteractiveRun: http.HandlerFunc(s.interactive),
		actionAgentSaaSSessionsQuery:  http.HandlerFunc(s.listSessions), actionAgentSaaSSessionsUpsert: http.HandlerFunc(s.upsertSession), actionAgentSaaSSessionsSetArchived: http.HandlerFunc(s.setSessionArchived),
		actionAgentSaaSProposalsQuery: http.HandlerFunc(s.listProposals), actionAgentSaaSProposalsGet: http.HandlerFunc(s.getProposal), actionAgentSaaSProposalsStore: http.HandlerFunc(s.storeProposal), actionAgentSaaSProposalsDecide: http.HandlerFunc(s.decideProposal),
		agentsdk.ActionAgentScheduledConversationTaskStart:      http.HandlerFunc(s.conversationHandler("scheduled_task_start")),
		agentsdk.ActionAgentBusinessEventConversationTaskAccept: http.HandlerFunc(s.conversationHandler("business_event_task_accept")),
	}
	actions, err := SaaSAuthorizationActions()
	if err != nil {
		return nil, err
	}
	for _, action := range actions {
		handler, found := handlers[action.Key]
		if strings.HasPrefix(action.Key, agentSaaSRepositoryActionPrefix) {
			operation := strings.TrimPrefix(action.Key, agentSaaSRepositoryActionPrefix)
			handler, found = http.HandlerFunc(s.repositoryHandler(operation)), operation != ""
		}
		if strings.HasPrefix(action.Key, conversationSaaSActionPrefix) {
			handler, found = http.HandlerFunc(s.conversationHandler(strings.TrimPrefix(action.Key, conversationSaaSActionPrefix))), true
		}
		if !found || handler == nil {
			return nil, fmt.Errorf("Agent SaaS Action %q has no handler", action.Key)
		}
		route, err := modulehttp.RouteFromAction(action)
		if err != nil {
			return nil, fmt.Errorf("project Agent SaaS Action %q: %w", action.Key, err)
		}
		pattern := route.Pattern()
		mux.Handle(pattern, telemetry.HTTPRoute(pattern, s.authorizeServiceAction(action.Key, handler)))
		delete(handlers, action.Key)
	}
	if len(handlers) != 0 {
		return nil, fmt.Errorf("Agent SaaS handlers have no source Action")
	}
	s.handler = mux
	return s, nil
}
func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	definitions, hasDefinitions := s.config.Repositories.(agentpersistence.DefinitionBinding)
	legacy := s.config.Runner != nil || s.config.Interactive != nil
	if legacy && (s.config.Runner == nil || s.config.Interactive == nil || s.config.DialogState == nil || s.config.Repositories == nil || s.config.Repositories.AgentStateRepository() == nil || !agentExecutionRepositoriesReady(s.config.Repositories.AgentTaskRunRepository()) || !hasDefinitions || definitions.DefinitionRepository() == nil || s.config.Lifecycle == nil) {
		writeError(w, http.StatusServiceUnavailable, "agent.saas.not_ready", "required Agent capability unavailable")
		return
	}
	if !legacy && s.config.Conversations == nil {
		writeError(w, 503, "agent.saas.not_ready", "no execution capability configured")
		return
	}
	if status, ok := s.config.Conversations.(agentsdk.ConversationStatusProvider); ok {
		if err := status.ConversationReady(r.Context()); err != nil {
			writeError(w, 503, "agent.saas.conversation_not_ready", "conversation configuration, persistence or worker unavailable")
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func agentExecutionRepositoriesReady(repository agentpersistence.AgentTaskRunRepository) bool {
	if repository == nil {
		return false
	}
	_, systemWorker := repository.(agentpersistence.AgentTaskRunSystemWorkerRepository)
	_, directClaim := repository.(agentpersistence.AgentTaskRunDirectClaimRepository)
	_, interactive := repository.(agentpersistence.AgentInteractiveRunRepository)
	_, toolLedger := repository.(agentpersistence.AgentToolCallLedger)
	_, workflowCompletion := repository.(taskWorkflowCompletionRepository)
	return systemWorker && directClaim && interactive && toolLedger && workflowCompletion
}
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Drain keeps operations/metrics transport alive while the assembled Runtime
// closes its claim gate and settles in-flight work. Legacy provider-only mode
// has no locally owned Harness Runtime.
func (s *Server) Drain(ctx context.Context) error {
	if s == nil || s.config.Conversations == nil {
		return nil
	}
	drainer, ok := s.config.Conversations.(interface{ Drain(context.Context) error })
	if !ok {
		return fmt.Errorf("Conversation service does not expose Deploy Drain")
	}
	return drainer.Drain(ctx)
}

// Conversations exposes only the already assembled service capability so the
// standalone composition root can attach source-owned monitoring. It does not
// reveal transport credentials or private persistence.
func (s *Server) Conversations() agentsdk.ConversationService {
	if s == nil {
		return nil
	}
	return s.config.Conversations
}

func (s *Server) LegacyExecutionConfigured() bool {
	return s != nil && (s.config.Runner != nil || s.config.Interactive != nil)
}

func (s *Server) authorizeServiceAction(actionKey string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		expected := strings.TrimSpace(s.config.APIKey)
		actual := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if expected == "" || subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
			writeError(w, http.StatusUnauthorized, "agent.saas.unauthorized", "unauthorized")
			return
		}
		ctx := agentsdk.WithAuthorizedServiceAction(r.Context(), actionKey, agentsdk.AgentRuntimeServiceAudience)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}
func (s *Server) descriptor(w http.ResponseWriter, _ *http.Request) {
	descriptor := agentsdk.Descriptor{ProtocolVersion: agentsdk.ProtocolVersionV2, Mode: agentsdk.DeploymentModeSaaS, Capabilities: []string{}}
	if s.config.Runner != nil {
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityTaskStart, agentsdk.CapabilityTaskPoll, agentsdk.CapabilityTaskCancel)
	}
	if s.config.Interactive != nil {
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityInteractiveRun)
	}
	if s.config.DialogState != nil {
		descriptor.Capabilities = append(descriptor.Capabilities, "dialog.state")
	}
	if s.config.Repositories != nil && agentExecutionRepositoriesReady(s.config.Repositories.AgentTaskRunRepository()) {
		descriptor.Capabilities = append(descriptor.Capabilities, "execution.state")
	}
	if s.config.Lifecycle != nil {
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityLifecycleExecute)
	}
	if s.config.Runner != nil || s.config.Interactive != nil {
		descriptor.Capabilities = append(descriptor.Capabilities, "structured_output", "usage", "tool_callback")
	}
	if s.config.Conversations != nil {
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationV1)
		scheduledAvailable := true
		if status, ok := s.config.Conversations.(agentsdk.ConversationExecutionStatusProvider); ok {
			scheduledAvailable = status.ConversationExecutionEnabled()
		}
		if _, ok := s.config.Conversations.(agentsdk.ScheduledConversationTaskService); ok && scheduledAvailable {
			descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityScheduledConversationTask)
		}
		if _, ok := s.config.Conversations.(agentsdk.BusinessEventConversationTaskService); ok && scheduledAvailable {
			descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityBusinessEventConversationTask)
		}
		if status, ok := s.config.Conversations.(agentsdk.ConversationStatusProvider); ok && status.ConversationStreaming() {
			descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationStreamV1)
		}
		if status, ok := s.config.Conversations.(agentsdk.ConversationExecutionStatusProvider); ok && status.ConversationExecutionEnabled() {
			descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationExecutionV1)
			if _, ok := s.config.Conversations.(agentsdk.ConversationCollaborationService); ok {
				descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationCollaborationV1)
			}
		}
		if _, ok := s.config.Conversations.(agentsdk.ConversationExternalAgentService); ok {
			descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationExternalAgentV1)
		}
	}
	writeJSON(w, http.StatusOK, descriptor)
}
func (s *Server) start(w http.ResponseWriter, r *http.Request) {
	if s.config.Runner == nil {
		writeError(w, http.StatusServiceUnavailable, "agent.saas.runner_unavailable", "runner unavailable")
		return
	}
	var request agentsdk.TaskRequest
	if err := decode(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "agent.saas.request_invalid", err.Error())
		return
	}
	if header := strings.TrimSpace(r.Header.Get("Idempotency-Key")); header == "" || request.IdempotencyKey != header {
		writeError(w, http.StatusBadRequest, "agent.saas.idempotency_invalid", "Idempotency-Key must match request")
		return
	}
	result, err := s.config.Runner.Start(r.Context(), request)
	writeRunnerResult(w, result, err)
}
func (s *Server) poll(w http.ResponseWriter, r *http.Request) {
	if s.config.Runner == nil {
		writeError(w, http.StatusServiceUnavailable, "agent.saas.runner_unavailable", "runner unavailable")
		return
	}
	result, err := s.config.Runner.Poll(r.Context(), r.PathValue("id"), r.Header.Get("Idempotency-Key"))
	writeRunnerResult(w, result, err)
}
func (s *Server) cancel(w http.ResponseWriter, r *http.Request) {
	if s.config.Runner == nil {
		writeError(w, http.StatusServiceUnavailable, "agent.saas.runner_unavailable", "runner unavailable")
		return
	}
	result, err := s.config.Runner.Cancel(r.Context(), r.PathValue("id"), r.Header.Get("Idempotency-Key"))
	writeRunnerResult(w, result, err)
}
func (s *Server) interactive(w http.ResponseWriter, r *http.Request) {
	if s.config.Interactive == nil {
		writeError(w, http.StatusServiceUnavailable, "agent.saas.interactive_unavailable", "interactive runner unavailable")
		return
	}
	var request agentsdk.InteractiveRequest
	if err := decode(r, &request); err != nil {
		writeError(w, http.StatusBadRequest, "agent.saas.request_invalid", err.Error())
		return
	}
	if header := strings.TrimSpace(r.Header.Get("Idempotency-Key")); header == "" || request.IdempotencyKey != header {
		writeError(w, http.StatusBadRequest, "agent.saas.idempotency_invalid", "Idempotency-Key must match request")
		return
	}
	result, err := s.config.Interactive.Run(r.Context(), request)
	if err != nil {
		writeError(w, http.StatusBadGateway, "agent.saas.provider_failed", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, result)
}
func writeRunnerResult(w http.ResponseWriter, result agentsdk.TaskResult, err error) {
	if err != nil {
		status := http.StatusBadGateway
		if result.ErrorClass == "provider_http" && !result.Retryable {
			status = http.StatusUnprocessableEntity
		}
		writeJSON(w, status, result)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
func decode(r *http.Request, out any) error {
	return decodeLimit(r, out, maxRequestBytes)
}
func decodeLimit(r *http.Request, out any, limit int64) error {
	reader := http.MaxBytesReader(nil, r.Body, limit)
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(out); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("request must contain one JSON value")
	}
	return nil
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	httpresponse.WriteJSON(w, status, value)
}
func writeError(w http.ResponseWriter, status int, code, message string) {
	httpresponse.WriteError(w, nil, httpresponse.Failure{Status: status, Code: code, Message: message})
}
