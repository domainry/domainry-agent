package application

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// InteractiveConversationService is the durable subset used to bridge the
// one-shot Enterprise Agent surface to Agent's local conversation harness.
// The bridge does not bypass conversation persistence, tool authorization,
// retries, context control, citations, or model accounting.
type InteractiveConversationService interface {
	Create(context.Context, agentsdk.ConversationCreate, agentsdk.ConversationAuthority) (agentsdk.Conversation, error)
	Send(context.Context, string, agentsdk.ConversationSend, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	AwaitTerminalRun(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Messages(context.Context, string, agentsdk.ConversationMessageQuery, agentsdk.ConversationAuthority) (agentsdk.ConversationMessagePage, error)
}

// ConversationInteractiveRunner makes the local conversation loop a real
// InteractiveRunner. Products can therefore evaluate and deploy one in-process
// Agent harness instead of depending on an unrelated external Agent service.
type ConversationInteractiveRunner struct {
	mu        sync.RWMutex
	service   InteractiveConversationService
	runtimeID string
}

func NewConversationInteractiveRunner(runtimeID string) *ConversationInteractiveRunner {
	return &ConversationInteractiveRunner{runtimeID: strings.TrimSpace(runtimeID)}
}

// Bind is startup-only assembly. The binding is completed before Agent HTTP
// adapters are published and is never replaced while the process is running.
func (r *ConversationInteractiveRunner) Bind(service InteractiveConversationService) error {
	if r == nil || service == nil || r.runtimeID == "" {
		return errors.New("local interactive conversation service is incomplete")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.service != nil {
		return errors.New("local interactive conversation service is already bound")
	}
	r.service = service
	return nil
}

func (r *ConversationInteractiveRunner) Run(ctx context.Context, request agentsdk.InteractiveRequest) (agentsdk.InteractiveResult, error) {
	if r == nil {
		return agentsdk.InteractiveResult{}, interactiveConversationError("unavailable", "agent.interactive.conversation_unavailable")
	}
	r.mu.RLock()
	service, runtimeID := r.service, r.runtimeID
	r.mu.RUnlock()
	if service == nil || runtimeID == "" {
		return agentsdk.InteractiveResult{}, interactiveConversationError("unavailable", "agent.interactive.conversation_unavailable")
	}
	if strings.TrimSpace(request.SessionID) == "" || strings.TrimSpace(request.IdempotencyKey) == "" || strings.TrimSpace(request.Message) == "" ||
		strings.TrimSpace(request.Context.AgentKey) == "" || strings.TrimSpace(request.Context.EntrypointKey) == "" ||
		strings.TrimSpace(request.Context.Principal.WorkspaceID) == "" || strings.TrimSpace(request.Context.Principal.UserID) == "" {
		return agentsdk.InteractiveResult{}, interactiveConversationError("bad_request", "agent.interactive.request_invalid")
	}
	outputSchema, _, schemaErr := compileInteractiveConversationOutputSchema(request.OutputSchema)
	if schemaErr != nil {
		return agentsdk.InteractiveResult{}, interactiveConversationError("bad_request", "agent.interactive.output_schema_invalid")
	}
	authority := agentsdk.ConversationAuthority{
		Known: true, RuntimeID: runtimeID,
		WorkspaceID: strings.TrimSpace(request.Context.Principal.WorkspaceID),
		UserID:      strings.TrimSpace(request.Context.Principal.UserID),
		RoleKey:     strings.TrimSpace(request.Context.Principal.RoleKey),
	}
	identity := interactiveConversationIdentity(request)
	contextReference, err := interactiveConversationReference(request)
	if err != nil {
		return agentsdk.InteractiveResult{}, err
	}
	conversation, err := service.Create(ctx, agentsdk.ConversationCreate{
		AgentID:       strings.TrimSpace(request.Context.AgentKey),
		ClientID:      interactiveConversationKey("session", identity),
		MemoryEnabled: false,
		Binding: &agentsdk.ConversationProductBinding{
			Kind: "interactive_session", Key: interactiveConversationKey("binding", identity),
		},
	}, authority)
	if err != nil {
		return agentsdk.InteractiveResult{}, err
	}
	run, err := service.Send(ctx, conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: interactiveConversationKey("message", request.IdempotencyKey),
		Message:         request.Message,
		References:      []agentsdk.ConversationReference{contextReference},
	}, authority)
	if err != nil {
		return agentsdk.InteractiveResult{}, err
	}
	deadline := request.Deadline
	if deadline.IsZero() {
		deadline = time.Now().Add(60 * time.Second)
	}
	if !run.Terminal() {
		waitCtx, cancel := context.WithDeadline(ctx, deadline)
		run, err = service.AwaitTerminalRun(waitCtx, conversation.ID, run.ID, authority)
		waitErr := waitCtx.Err()
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(waitErr, context.DeadlineExceeded) {
				return agentsdk.InteractiveResult{}, interactiveConversationError("unavailable", "agent.interactive.timeout")
			}
			return agentsdk.InteractiveResult{}, err
		}
	}
	if run.Status != "completed" {
		code := strings.TrimSpace(run.ErrorCode)
		if code == "" {
			code = "agent.interactive.conversation_failed"
		}
		return agentsdk.InteractiveResult{ExternalRunID: run.ID, Status: run.Status, Model: run.Model, Usage: interactiveConversationUsage(run)}, interactiveConversationError("unavailable", code)
	}
	page, err := service.Messages(ctx, conversation.ID, agentsdk.ConversationMessageQuery{AfterSeq: run.UserSeq, Limit: 100}, authority)
	if err != nil {
		return agentsdk.InteractiveResult{}, err
	}
	message, found := interactiveAssistantMessage(page.Items, run.ID)
	if !found {
		return agentsdk.InteractiveResult{}, interactiveConversationError("unavailable", "agent.interactive.conversation_result_missing")
	}
	result := agentsdk.InteractiveResult{
		ExternalRunID: run.ID, Status: "completed", Message: message.Content,
		Model: run.Model, Usage: interactiveConversationUsage(run),
		Citations: interactiveCitations(message.Citations),
	}
	if outputSchema != nil && validateInteractiveConversationOutput(message.Content, outputSchema) != nil {
		return result, interactiveConversationError("unavailable", "agent.interactive.conversation_output_invalid")
	}
	if envelope, ok := decodeInteractiveConversationEnvelope(message.Content); ok {
		result.Message = strings.TrimSpace(envelope.Message)
		result.Structured = cloneTaskMap(envelope.Structured)
		if envelope.Route != nil {
			route := *envelope.Route
			route.Input = cloneTaskMap(route.Input)
			route.IdempotencyKey = interactiveRouteKey(request.IdempotencyKey, route)
			result.Route = &route
		}
	}
	return result, nil
}

func interactiveConversationIdentity(request agentsdk.InteractiveRequest) string {
	return strings.Join([]string{
		strings.TrimSpace(request.Context.AgentKey),
		strings.TrimSpace(request.Context.EntrypointKey),
		strings.TrimSpace(request.SessionID),
	}, "\x00")
}

type interactiveConversationEnvelope struct {
	Message    string                `json:"message,omitempty"`
	Structured map[string]any        `json:"structured,omitempty"`
	Route      *agentsdk.RouteResult `json:"route,omitempty"`
}

func decodeInteractiveConversationEnvelope(content string) (interactiveConversationEnvelope, bool) {
	decoder := json.NewDecoder(bytes.NewBufferString(strings.TrimSpace(content)))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	var envelope interactiveConversationEnvelope
	if err := decoder.Decode(&envelope); err != nil {
		return interactiveConversationEnvelope{}, false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return interactiveConversationEnvelope{}, false
	}
	if envelope.Structured == nil && envelope.Route == nil && strings.TrimSpace(envelope.Message) == "" {
		return interactiveConversationEnvelope{}, false
	}
	return envelope, true
}

func interactiveAssistantMessage(messages []agentsdk.ConversationMessage, runID string) (agentsdk.ConversationMessage, bool) {
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if message.Role == "assistant" && message.RunID == runID {
			return message, true
		}
	}
	return agentsdk.ConversationMessage{}, false
}

func interactiveConversationUsage(run agentsdk.ConversationRun) map[string]any {
	usage := cloneTaskMap(run.Usage)
	if usage == nil {
		usage = map[string]any{}
	}
	usage["steps"] = run.Metrics.Steps
	usage["model_calls"] = run.Metrics.ModelCalls
	usage["model_retries"] = run.Metrics.ModelRetries
	usage["tool_calls"] = run.Metrics.ToolCalls
	usage["human_interventions"] = run.Metrics.HumanInterventions
	usage["context_compactions"] = run.Metrics.ContextCompactions
	return usage
}

func interactiveCitations(citations []agentsdk.ConversationCitation) []agentsdk.InteractiveCitationReference {
	seen := map[string]bool{}
	result := make([]agentsdk.InteractiveCitationReference, 0, len(citations))
	for _, citation := range citations {
		value := strings.TrimSpace(citation.ID)
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, agentsdk.InteractiveCitationReference{
				ID: value, Provider: citation.Provider, Operation: citation.Operation,
				ObjectKey: citation.ObjectKey, RecordID: citation.RecordID,
				DocumentID: citation.DocumentID, PageID: citation.PageID, PageVersion: citation.PageVersion,
				ChunkID: citation.ChunkID, DocumentVersion: citation.DocumentVersion,
				ContentSHA256: citation.ContentSHA256, SourceRevision: citation.SourceRevision,
			})
		}
	}
	return result
}

func interactiveConversationKey(kind, value string) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(kind) + "\x00" + strings.TrimSpace(value)))
	return "interactive:" + kind + ":" + hex.EncodeToString(digest[:16])
}

func interactiveRouteKey(requestKey string, route agentsdk.RouteResult) string {
	digest := sha256.Sum256([]byte(strings.TrimSpace(requestKey) + "\x00" + strings.TrimSpace(route.RouteType) + "\x00" + strings.TrimSpace(route.TargetKey) + "\x00" + strings.TrimSpace(route.TargetVersion)))
	return "interactive:route:" + hex.EncodeToString(digest[:16])
}

func interactiveConversationError(class agentsdk.ErrorClass, code string) error {
	return &agentsdk.Error{Class: class, Code: strings.TrimSpace(code)}
}

var _ agentsdk.InteractiveRunner = (*ConversationInteractiveRunner)(nil)
