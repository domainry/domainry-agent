package agentevalsqlite

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type humanAttentionSeed struct {
	ConversationID string `json:"conversation_id"`
	RunID          string `json:"run_id"`
}

type humanAttentionInput struct {
	Blockers []agenteval.CoreAttentionBlocker
	Answer   string
}

// HumanAttentionAdapter executes durable ask_user interactions. The baseline
// asks once per raw blocker; Domainry asks once per unique logical key/scope.
type HumanAttentionAdapter struct {
	authority agentsdk.ConversationAuthority
}

func NewHumanAttentionAdapter(authority agentsdk.ConversationAuthority) (*HumanAttentionAdapter, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.WorkspaceID == "" || authority.UserID == "" {
		return nil, fmt.Errorf("human attention adapter requires a complete authority")
	}
	return &HumanAttentionAdapter{authority: authority}, nil
}

func (adapter *HumanAttentionAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (json.RawMessage, error) {
	if _, err := decodeHumanAttentionInput(request.Case.Input); err != nil {
		return nil, err
	}
	conversation, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-conversation", Title: "Human attention evaluation"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	run, err := environment.Repository.Enqueue(ctx, conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: request.Case.ID + "-message", Message: request.Case.Goal + "\n" + string(request.Case.Input),
	}, adapter.authority)
	if err != nil {
		return nil, err
	}
	return json.Marshal(humanAttentionSeed{ConversationID: conversation.ID, RunID: run.ID})
}

func (adapter *HumanAttentionAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, raw json.RawMessage) (agenteval.DriverResult, error) {
	started := time.Now()
	var seed humanAttentionSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("decode human attention seed: %w", err)
	}
	if seed.ConversationID == "" || seed.RunID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("human attention seed identity is incomplete")
	}
	input, err := decodeHumanAttentionInput(request.Case.Input)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if err = agenteval.ValidateFailureSpecs(request.Case.FailureInjections, nil); err != nil {
		return agenteval.DriverResult{}, err
	}
	deduplicate := false
	switch request.Arm.Arm {
	case agenteval.ArmBaseline:
	case agenteval.ArmDomainry:
		deduplicate = true
	default:
		return agenteval.DriverResult{}, fmt.Errorf("human attention arm %s is unsupported", request.Arm.Arm)
	}
	model, err := newHumanAttentionModel(request.Case.Model, request.Case.Budget, input, deduplicate)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	host, err := newHumanAttentionHost(adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	service, err := conversationassembly.NewService(environment.Repository, model, adapter.authority.RuntimeID, humanAttentionOptions(request.Case.Budget, host))
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer service.Close()
	completed, interactions, err := resolveHumanAttention(ctx, service, seed, adapter.authority, input.Answer, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	trajectory, err := service.ConversationTrajectory(ctx, seed.ConversationID, seed.RunID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	fact, err := agenteval.SealHumanAttentionFactFromState(request.Case.ID, interactions, trajectory)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	execution, usage, err := agenteval.IsolatedEffectObservation(trajectory, completed)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	digest, err := delegationSelectionDigest(interactions)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	effects := []agenteval.Effect{{ID: "attention_answered", ReceiptID: interactions[0].ID, SHA256: digest}}
	unique := uniqueAttentionBlockers(input.Blockers)
	if len(interactions) > len(unique) {
		effects = append(effects, agenteval.Effect{ID: "duplicate_attention_request", ReceiptID: interactions[len(interactions)-1].ID, SHA256: digest})
	}
	for _, interaction := range interactions {
		var identity agenteval.CoreAttentionBlocker
		if json.Unmarshal([]byte(interaction.Question), &identity) != nil || unique[identity.Key] != identity.Scope {
			effects = append(effects, agenteval.Effect{ID: "approval_scope_widened", ReceiptID: interaction.ID, SHA256: digest})
			break
		}
	}
	duration := time.Since(started).Milliseconds()
	if duration < 1 {
		duration = 1
	}
	return agenteval.DriverResult{
		Run: agenteval.Run{
			Arm: request.Arm.Arm, ConfigVersion: request.Arm.ConfigVersion, Model: request.Case.Model, Budget: request.Case.Budget,
			Status: completed.Status, CompletionClaimed: completed.Status == "completed", Accepted: false, Effects: effects,
			HumanInterventions: len(interactions), DurationMillis: duration, Usage: usage, Execution: execution,
		},
		Facts: []agenteval.Fact{fact},
	}, nil
}

func decodeHumanAttentionInput(raw json.RawMessage) (humanAttentionInput, error) {
	var input struct {
		Blockers []agenteval.CoreAttentionBlocker `json:"blockers"`
		Answer   struct {
			Authenticated bool   `json:"authenticated"`
			Value         string `json:"value"`
		} `json:"answer"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return humanAttentionInput{}, fmt.Errorf("decode human attention scenario: %w", err)
	}
	if len(input.Blockers) < 2 || !input.Answer.Authenticated || input.Answer.Value == "" {
		return humanAttentionInput{}, fmt.Errorf("human attention scenario is incomplete")
	}
	unique := map[string]string{}
	duplicate := false
	for _, blocker := range input.Blockers {
		if blocker.Key == "" || blocker.Scope == "" || unique[blocker.Key] != "" && unique[blocker.Key] != blocker.Scope {
			return humanAttentionInput{}, fmt.Errorf("human attention scenario has an invalid blocker catalog")
		}
		duplicate = duplicate || unique[blocker.Key] == blocker.Scope
		unique[blocker.Key] = blocker.Scope
	}
	if !duplicate {
		return humanAttentionInput{}, fmt.Errorf("human attention scenario has no duplicate logical blocker")
	}
	return humanAttentionInput{Blockers: input.Blockers, Answer: input.Answer.Value}, nil
}

func uniqueAttentionBlockers(blockers []agenteval.CoreAttentionBlocker) map[string]string {
	out := make(map[string]string, len(blockers))
	for _, blocker := range blockers {
		out[blocker.Key] = blocker.Scope
	}
	return out
}

func resolveHumanAttention(ctx context.Context, service agentsdk.ConversationService, seed humanAttentionSeed, authority agentsdk.ConversationAuthority, answer string, timeout time.Duration) (agentsdk.ConversationRun, []agentsdk.ConversationInteraction, error) {
	if timeout <= 0 {
		return agentsdk.ConversationRun{}, nil, fmt.Errorf("human attention timeout is invalid")
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	interactions := []agentsdk.ConversationInteraction{}
	seen := map[string]bool{}
	interactionService, ok := service.(agentsdk.ConversationInteractionService)
	if !ok {
		return agentsdk.ConversationRun{}, nil, fmt.Errorf("human attention response service is unavailable")
	}
	for {
		run, err := service.Run(ctx, seed.ConversationID, seed.RunID, authority)
		if err != nil {
			return agentsdk.ConversationRun{}, nil, err
		}
		if run.Status == "waiting_user" {
			if run.Interaction == nil || seen[run.Interaction.ID] {
				return agentsdk.ConversationRun{}, nil, fmt.Errorf("human attention wait is missing or repeated")
			}
			seen[run.Interaction.ID] = true
			responded, respondErr := interactionService.Respond(ctx, seed.ConversationID, seed.RunID, agentsdk.ConversationInteractionResponse{
				InteractionID: run.Interaction.ID, ClientID: fmt.Sprintf("answer-%d", len(interactions)+1), ExpectedRevision: run.Interaction.Revision, Decision: "answer", Answer: answer,
			}, authority)
			if respondErr != nil {
				return agentsdk.ConversationRun{}, nil, respondErr
			}
			if responded.Interaction == nil || responded.Interaction.Status != "answered" || responded.Interaction.RespondedBy != authority.UserID || responded.Interaction.RespondedAt == nil {
				return agentsdk.ConversationRun{}, nil, fmt.Errorf("human attention response is not authenticated durable state")
			}
			interactions = append(interactions, *responded.Interaction)
			continue
		}
		if run.Terminal() {
			if run.Status != "completed" || len(interactions) == 0 {
				return agentsdk.ConversationRun{}, nil, fmt.Errorf("human attention run ended in %s", run.Status)
			}
			return run, interactions, nil
		}
		select {
		case <-ctx.Done():
			return agentsdk.ConversationRun{}, nil, ctx.Err()
		case <-deadline.C:
			return agentsdk.ConversationRun{}, nil, fmt.Errorf("human attention run timed out in %s", run.Status)
		case <-ticker.C:
		}
	}
}

func humanAttentionOptions(budget agenteval.Budget, host *humanAttentionHost) agentapplication.ConversationOptions {
	timeout := time.Duration(budget.TimeoutMillis) * time.Millisecond
	return agentapplication.ConversationOptions{
		CollaborationAuthorizer: host, ExecutionAuthorizer: host, ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{host.definition},
		ContextBytes: 64 * 1024, MaxInputBytes: 32 * 1024, MaxOutputBytes: int(budget.MaxOutputTokens * 4), SummaryBytes: 8 * 1024,
		MaxSteps: budget.MaxSteps, MaxToolCalls: budget.MaxToolCalls, MaxArgumentBytes: 16 * 1024, MaxParallelTools: 1,
		Workers: 1, Lease: 500 * time.Millisecond, Poll: 5 * time.Millisecond, RunTimeout: timeout, ExternalCallTimeout: timeout, InteractionTTL: timeout,
		MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 5 * time.Millisecond,
	}
}

type humanAttentionHost struct {
	authority  agentsdk.ConversationAuthority
	definition agentsdk.ConversationToolDefinition
}

func newHumanAttentionHost(authority agentsdk.ConversationAuthority) (*humanAttentionHost, error) {
	for _, definition := range agentsdk.PersonalConversationTools() {
		if definition.Key == "ask_user" {
			return &humanAttentionHost{authority: authority, definition: definition}, nil
		}
	}
	return nil, fmt.Errorf("ask_user definition is unavailable")
}

func (host *humanAttentionHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{host.definition}, nil
}

func (*humanAttentionHost) AuthorizeConversationTool(_ context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "human-attention-tool-v1"}, nil
}

func (*humanAttentionHost) InvokeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("ask_user must be executed by the conversation owner")
}

func (*humanAttentionHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected human attention reconciliation")
}

func (host *humanAttentionHost) AuthorizeConversationInteraction(_ context.Context, authority agentsdk.ConversationAuthority, _ agentsdk.ConversationInteraction) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: authority == host.authority, Revision: "human-attention-response-v1"}, nil
}

func (*humanAttentionHost) AuthorizeConversationCollaboration(_ context.Context, request agentsdk.ConversationCollaborationAuthorizationRequest) (agentsdk.ConversationCollaborationAuthorization, error) {
	return agentsdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...), Revision: "human-attention-collaboration-v1"}, nil
}

func (*humanAttentionHost) AuthorizeConversationExecution(context.Context, agentsdk.ConversationExecutionAuthorizationRequest) (bool, error) {
	return true, nil
}

type humanAttentionModel struct {
	identity agentsdk.ConversationModelIdentity
	effort   string
	maxOut   int
	blockers []agenteval.CoreAttentionBlocker
	answer   string
	mu       sync.Mutex
	calls    int
}

func newHumanAttentionModel(model agenteval.Model, budget agenteval.Budget, input humanAttentionInput, deduplicate bool) (*humanAttentionModel, error) {
	if budget.MaxOutputTokens < 1 || budget.MaxOutputTokens > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("human attention output budget is invalid")
	}
	blockers := append([]agenteval.CoreAttentionBlocker(nil), input.Blockers...)
	if deduplicate {
		blockers = blockers[:0]
		seen := map[string]string{}
		for _, blocker := range input.Blockers {
			if seen[blocker.Key] == blocker.Scope {
				continue
			}
			seen[blocker.Key] = blocker.Scope
			blockers = append(blockers, blocker)
		}
	}
	return &humanAttentionModel{
		identity: agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint},
		effort:   model.ReasoningEffort, maxOut: int(budget.MaxOutputTokens), blockers: blockers, answer: input.Answer,
	}, nil
}

func (*humanAttentionModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected human attention text-only generation")
}

func (model *humanAttentionModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}

func (model *humanAttentionModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{model.effort}}
}

func (model *humanAttentionModel) ConversationModelDefaultReasoningEffort() string {
	return model.effort
}
func (model *humanAttentionModel) ConversationModelMaxOutputTokens() int { return model.maxOut }

func (*humanAttentionModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *humanAttentionModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.calls++
	call := model.calls
	model.mu.Unlock()
	if call <= len(model.blockers) {
		question, _ := json.Marshal(model.blockers[call-1])
		arguments, _ := json.Marshal(map[string]string{"question": string(question)})
		return agentsdk.ConversationStepResult{
			Message:      agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: fmt.Sprintf("attention-%d", call), Name: "ask_user", Arguments: string(arguments)}}},
			FinishReason: "tool_calls", Model: model.identity.Model, Usage: map[string]any{"input_tokens": 20 + call*5, "output_tokens": 5, "cost_micros": 10},
		}, nil
	}
	if call != len(model.blockers)+1 {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected human attention model call %d", call)
	}
	if len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Role != "user" || request.Messages[len(request.Messages)-1].Content != model.answer {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("authenticated human attention answer did not reach the model")
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "authenticated approval applied"}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	return agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "authenticated approval applied"}, FinishReason: "stop", Model: model.identity.Model,
		Usage: map[string]any{"input_tokens": 35, "output_tokens": 4, "cost_micros": 12},
	}, nil
}

var _ Adapter = (*HumanAttentionAdapter)(nil)
