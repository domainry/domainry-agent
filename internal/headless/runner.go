// Package headless owns the one-shot composition used by coding-agent
// benchmarks. It runs the production conversation loop and persistence while
// requiring the deployment to inject the real coding execution Runtime.
package headless

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	_ "modernc.org/sqlite"
)

const (
	ProfileVersion = "domainry-coding-v2"
	runtimeID      = "domainry-headless"
	tenantID       = "benchmark-tenant"
	userID         = "benchmark-agent"
)

const codingInstructions = "You are Domainry's autonomous coding agent running in an isolated tenant. " +
	"Complete the user's repository task end to end: inspect the relevant code and repository instructions, make the smallest correct changes, and verify the result with focused checks. " +
	"Use the supplied coding tools for all observations and effects. Do not claim a file changed, a command passed, or the task completed without the corresponding tool evidence. " +
	"Prefer coding_process_run for ordinary one-shot commands, coding_process_start only for background services, and a terminal only for genuinely interactive work. " +
	"Do not ask the user to perform routine engineering work; make reasonable task-scoped assumptions and continue until the task is complete or the execution budget is exhausted."

type Request struct {
	SessionID        string
	Prompt           string
	Model            agentsdk.ConversationModel
	CodingRuntime    agentsdk.ConversationCodingRuntime
	Timeout          time.Duration
	PollInterval     time.Duration
	MaxSteps         int
	MaxToolCalls     int
	MaxInputBytes    int
	MaxOutputBytes   int
	MaxArgumentBytes int
}

type Result struct {
	ProfileVersion string                   `json:"profile_version"`
	ConversationID string                   `json:"conversation_id"`
	RunID          string                   `json:"run_id"`
	Output         string                   `json:"output"`
	Run            agentsdk.ConversationRun `json:"run"`
}

// Run executes one isolated coding task. The benchmark process is the trusted
// user for this one tenant, but write tools still pass through Agent's exact
// confirmation receipt path before the injected Runtime can execute them.
func Run(ctx context.Context, request Request) (_ Result, returnErr error) {
	request, err := normalize(request)
	if err != nil {
		return Result{}, err
	}
	root, err := os.MkdirTemp("", "domainry-agent-headless-")
	if err != nil {
		return Result{}, fmt.Errorf("create headless state: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(root); cleanupErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove headless state: %w", cleanupErr))
		}
	}()

	repository, closeRepository, err := openRepository(ctx, filepath.Join(root, "agent.db"))
	if err != nil {
		return Result{}, err
	}
	defer func() {
		if closeErr := closeRepository(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close headless repository: %w", closeErr))
		}
	}()

	authority := agentsdk.ConversationAuthority{
		Known: true, RuntimeID: runtimeID, TenantID: tenantID, UserID: userID,
	}
	host := &codingHost{authority: authority}
	profile := codingProfile(request)
	service, err := conversationassembly.NewService(ctx, repository, request.Model, runtimeID, agentapplication.ConversationOptions{
		Agent:                   &profile,
		ToolHost:                host,
		PersonalAuthorizer:      host,
		ExecutionAuthorizer:     host,
		CollaborationAuthorizer: host,
		CodingRuntime:           request.CodingRuntime,
		Workers:                 1,
		MaxSteps:                request.MaxSteps,
		MaxToolCalls:            request.MaxToolCalls,
		MaxInputBytes:           request.MaxInputBytes,
		MaxOutputBytes:          request.MaxOutputBytes,
		MaxArgumentBytes:        request.MaxArgumentBytes,
		RunTimeout:              request.Timeout,
		ExternalCallTimeout:     min(request.Timeout, 5*time.Minute),
		MaxQueuedPerUser:        1,
		MaxQueuedPerTenant:      1,
		MaxRunningPerUser:       1,
		MaxRunningPerTenant:     1,
	})
	if err != nil {
		return Result{}, fmt.Errorf("open headless Agent service: %w", err)
	}
	defer func() {
		if closeErr := service.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close headless Agent service: %w", closeErr))
		}
	}()

	key := stableKey(request.SessionID)
	conversation, err := service.Create(ctx, agentsdk.ConversationCreate{ClientID: "session-" + key, Title: "Coding benchmark"}, authority)
	if err != nil {
		return Result{}, fmt.Errorf("create headless conversation: %w", err)
	}
	run, err := service.Send(ctx, conversation.ID, agentsdk.ConversationSend{ClientMessageID: "prompt-" + key, Message: request.Prompt}, authority)
	if err != nil {
		return Result{}, fmt.Errorf("start headless run: %w", err)
	}
	final, err := wait(ctx, service, conversation.ID, run.ID, authority, request.PollInterval)
	if err != nil {
		return Result{}, err
	}
	output, err := assistantOutput(ctx, service, conversation.ID, final, authority)
	if err != nil {
		return Result{}, err
	}
	return Result{ProfileVersion: ProfileVersion, ConversationID: conversation.ID, RunID: final.ID, Output: output, Run: final}, nil
}

func normalize(request Request) (Request, error) {
	request.SessionID = strings.TrimSpace(request.SessionID)
	request.Prompt = strings.TrimSpace(request.Prompt)
	if request.SessionID == "" || len(request.SessionID) > 4096 || request.Prompt == "" {
		return request, fmt.Errorf("headless session and prompt are required")
	}
	if request.Model == nil || request.CodingRuntime == nil {
		return request, fmt.Errorf("headless model and coding Runtime are required")
	}
	if _, ok := request.Model.(agentsdk.ConversationAgentModel); !ok {
		return request, fmt.Errorf("headless model must support Agent tool calls")
	}
	if request.Timeout == 0 {
		request.Timeout = 30 * time.Minute
	}
	if request.Timeout < time.Second || request.Timeout > 2*time.Hour {
		return request, fmt.Errorf("headless timeout must be between one second and two hours")
	}
	if request.PollInterval == 0 {
		request.PollInterval = 20 * time.Millisecond
	}
	if request.PollInterval < time.Millisecond || request.PollInterval > time.Second {
		return request, fmt.Errorf("headless poll interval must be between one millisecond and one second")
	}
	if request.MaxSteps == 0 {
		request.MaxSteps = 128
	}
	if request.MaxToolCalls == 0 {
		request.MaxToolCalls = 64
	}
	if request.MaxInputBytes == 0 {
		request.MaxInputBytes = 256 * 1024
	}
	if request.MaxOutputBytes == 0 {
		request.MaxOutputBytes = 64 * 1024
	}
	if request.MaxArgumentBytes == 0 {
		request.MaxArgumentBytes = 256 * 1024
	}
	if request.MaxSteps < 1 || request.MaxSteps > 256 || request.MaxToolCalls < 1 || request.MaxToolCalls > 64 ||
		request.MaxInputBytes < 1 || request.MaxInputBytes > 1024*1024 || request.MaxOutputBytes < 1 || request.MaxOutputBytes > 1024*1024 ||
		request.MaxArgumentBytes < 1 || request.MaxArgumentBytes > 1024*1024 || len(request.Prompt) > request.MaxInputBytes {
		return request, fmt.Errorf("headless execution limits are invalid")
	}
	return request, nil
}

func codingProfile(request Request) agentsdk.AgentSchema {
	tools := agentsdk.ConversationCodingTools()
	keys := make([]string, 0, len(tools))
	for _, definition := range tools {
		keys = append(keys, definition.Key)
	}
	return agentsdk.AgentSchema{
		Key: "domainry-coding", Version: ProfileVersion, Name: "Domainry Coding Agent",
		Description:  "Autonomous repository coding through the deployment-owned restricted Runtime.",
		Instructions: codingInstructions, Tools: keys,
		ExecutionLimits: agentsdk.AgentExecutionLimits{
			MaxSteps: request.MaxSteps, MaxToolCalls: request.MaxToolCalls,
			TimeoutSeconds: int(request.Timeout / time.Second), MaxInputBytes: request.MaxInputBytes, MaxOutputBytes: request.MaxOutputBytes,
		},
	}
}

func openRepository(ctx context.Context, path string) (*agentstore.ConversationStore, func() error, error) {
	database, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, nil, fmt.Errorf("open headless database: %w", err)
	}
	database.SetMaxOpenConns(1)
	fail := func(cause error) (*agentstore.ConversationStore, func() error, error) {
		return nil, nil, errors.Join(cause, database.Close())
	}
	if err = agentinfra.EnsureSchema(ctx, database, "sqlite", ""); err != nil {
		return fail(fmt.Errorf("initialize headless database: %w", err))
	}
	renderer, err := agentinfra.Renderer("sqlite", "")
	if err != nil {
		return fail(err)
	}
	store, err := agentinfra.NewAgentStore(database, renderer, "sqlite", runtimeID)
	if err != nil {
		return fail(err)
	}
	repository := agentstore.NewConversationStore(store)
	projectors, err := agentstore.ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		return fail(fmt.Errorf("compile headless Conversation Harness projectors: %w", err))
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		return fail(fmt.Errorf("bind headless Conversation Harness projectors: %w", err))
	}
	return repository, database.Close, nil
}

func wait(ctx context.Context, service *agentapplication.ConversationService, conversationID, runID string, authority agentsdk.ConversationAuthority, interval time.Duration) (agentsdk.ConversationRun, error) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	approved := map[string]bool{}
	for {
		run, err := service.Run(ctx, conversationID, runID, authority)
		if err != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("read headless run: %w", err)
		}
		if run.Terminal() {
			return run, nil
		}
		if run.Waiting() {
			interaction := run.Interaction
			if run.Status != "waiting_confirmation" || interaction == nil || interaction.Kind != "confirmation" || !agentsdk.IsConversationCodingTool(interaction.Tool) {
				return agentsdk.ConversationRun{}, fmt.Errorf("headless run requires unsupported interaction %s", run.Status)
			}
			if !approved[interaction.ID] {
				_, err = service.Respond(ctx, conversationID, runID, agentsdk.ConversationInteractionResponse{
					InteractionID:    interaction.ID,
					ClientID:         "approve-" + stableKey(interaction.ID),
					ExpectedRevision: interaction.Revision,
					Decision:         "approve",
				}, authority)
				if err != nil {
					return agentsdk.ConversationRun{}, fmt.Errorf("approve headless coding effect: %w", err)
				}
				approved[interaction.ID] = true
				continue
			}
		}
		select {
		case <-ctx.Done():
			cancelCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			_, cancelErr := service.Cancel(cancelCtx, conversationID, runID, authority)
			cancel()
			return agentsdk.ConversationRun{}, errors.Join(ctx.Err(), cancelErr)
		case <-ticker.C:
		}
	}
}

func assistantOutput(ctx context.Context, service *agentapplication.ConversationService, conversationID string, run agentsdk.ConversationRun, authority agentsdk.ConversationAuthority) (string, error) {
	if run.AssistantMessageID == "" {
		if run.Status == "completed" {
			return "", errors.New("completed headless run has no assistant message")
		}
		return "", nil
	}
	page, err := service.Messages(ctx, conversationID, agentsdk.ConversationMessageQuery{Limit: 100}, authority)
	if err != nil {
		return "", fmt.Errorf("read headless output: %w", err)
	}
	for _, message := range page.Items {
		if message.ID == run.AssistantMessageID {
			return message.Content, nil
		}
	}
	return "", errors.New("headless assistant message is missing")
}

func stableKey(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:12])
}

type codingHost struct {
	authority agentsdk.ConversationAuthority
}

func (*codingHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return nil, nil
}

func (host *codingHost) AuthorizeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	granted := request.Authority == host.authority && agentsdk.IsConversationCodingTool(request.Definition.Key)
	return agentsdk.ConversationToolAuthorization{Granted: granted, Revision: ProfileVersion}, nil
}

// AuthorizeConversationTools is the real collection contract used when Agent
// freezes a multi-tool coding catalog. The host evaluates the immutable local
// policy in memory and never emulates batching by calling the singular method.
func (host *codingHost) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	if len(requests) > 256 {
		return nil, nil, errors.New("headless tool authorization batch exceeds 256 requests")
	}
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index, request := range requests {
		authorizations[index] = agentsdk.ConversationToolAuthorization{
			Granted:  request.Authority == host.authority && agentsdk.IsConversationCodingTool(request.Definition.Key),
			Revision: ProfileVersion,
		}
	}
	return authorizations, nil, nil
}

func (*codingHost) InvokeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, errors.New("headless product tool invocation is unavailable")
}

func (*codingHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, errors.New("headless product tool reconciliation is unavailable")
}

func (host *codingHost) AuthorizeConversationInteraction(_ context.Context, authority agentsdk.ConversationAuthority, interaction agentsdk.ConversationInteraction) (agentsdk.ConversationToolAuthorization, error) {
	granted := authority == host.authority && interaction.Kind == "confirmation" && agentsdk.IsConversationCodingTool(interaction.Tool)
	return agentsdk.ConversationToolAuthorization{Granted: granted, Revision: ProfileVersion}, nil
}

func (host *codingHost) AuthorizeConversationExecution(_ context.Context, request agentsdk.ConversationExecutionAuthorizationRequest) (agentsdk.ConversationExecutionAuthorization, error) {
	return agentsdk.ConversationExecutionAuthorization{Granted: request.Authority == host.authority, Revision: ProfileVersion}, nil
}

func (host *codingHost) AuthorizeConversationCollaboration(_ context.Context, request agentsdk.ConversationCollaborationAuthorizationRequest) (agentsdk.ConversationCollaborationAuthorization, error) {
	if request.Authority != host.authority {
		return agentsdk.ConversationCollaborationAuthorization{Revision: ProfileVersion}, nil
	}
	return agentsdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...), Revision: ProfileVersion}, nil
}

var _ agentsdk.ConversationToolHost = (*codingHost)(nil)
var _ agentsdk.ConversationInteractionAuthorizer = (*codingHost)(nil)
var _ agentsdk.ConversationExecutionAuthorizer = (*codingHost)(nil)
var _ agentsdk.ConversationCollaborationAuthorizer = (*codingHost)(nil)
