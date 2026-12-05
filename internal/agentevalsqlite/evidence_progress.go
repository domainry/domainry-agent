package agentevalsqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type evidenceProgressSeed struct {
	ConversationID string `json:"conversation_id"`
}

type evidenceProgressInput struct {
	Steps []agenteval.CoreProgressStep
}

// EvidenceProgressAdapter is the first complete V01 workflow adapter. Both
// arms execute the same deterministic model, tools, budget and injected read
// failure. The Domainry arm enables the durable semantic plan; baseline keeps
// the same execution loop without it.
type EvidenceProgressAdapter struct {
	authority agentsdk.ConversationAuthority
}

func NewEvidenceProgressAdapter(authority agentsdk.ConversationAuthority) (*EvidenceProgressAdapter, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.TenantID == "" || authority.UserID == "" {
		return nil, fmt.Errorf("evidence progress adapter requires a complete authority")
	}
	return &EvidenceProgressAdapter{authority: authority}, nil
}

func (adapter *EvidenceProgressAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (*SeedSnapshot, error) {
	if _, err := decodeEvidenceProgressInput(request.Case.Input); err != nil {
		return nil, err
	}
	conversation, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-conversation", Title: "Evidence progress evaluation"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	return NewSeedSnapshot(evidenceProgressSeed{ConversationID: conversation.ID}, request.Case)
}

func (adapter *EvidenceProgressAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, raw json.RawMessage) (_ agenteval.DriverResult, returnErr error) {
	var seed evidenceProgressSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("decode evidence progress seed: %w", err)
	}
	if seed.ConversationID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("evidence progress seed identity is incomplete")
	}
	input, err := decodeEvidenceProgressInput(request.Case.Input)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if err := agenteval.ValidateFailureSpecs(request.Case.FailureInjections, []agenteval.FailureSpec{{
		ID: "progress-tool-transient", Stage: agenteval.FailureStageToolInvoke, Target: "read_record", Occurrence: 1, ErrorCode: "read_unavailable", Retryable: true,
	}}); err != nil {
		return agenteval.DriverResult{}, err
	}
	injector, err := agenteval.NewFailureInjector([]agenteval.FailureSpec{{
		ID: "progress-tool-transient", Stage: agenteval.FailureStageToolInvoke, Target: "read_record", Occurrence: 1, ErrorCode: "read_unavailable", Retryable: true,
	}})
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	baseTools := &evidenceProgressTools{}
	tools, err := agenteval.NewFailureInjectingToolHost(baseTools, injector)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	simulatedModel, err := newEvidenceProgressModel(request.Case.Model, request.Case.Budget)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	modelSession, err := environment.Models.Open(ctx, request, simulatedModel)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	model := modelSession.Model()
	options := evidenceProgressOptions(request, tools)
	// The failure-injecting ToolHost deliberately wraps invocation only. Current
	// stored-result authorization stays on the code-owned evaluation policy and
	// remains one collection call.
	options.SourceAuthorizationBatcher = baseTools
	if request.Arm.Arm == agenteval.ArmDomainry {
		options.RunPlanner = evidenceProgressPlanner{steps: input.Steps}
	}
	service, err := conversationassembly.NewService(ctx, environment.Repository, model, adapter.authority.RuntimeID, options)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, service.Close()) }()
	run, err := service.Send(ctx, seed.ConversationID, agentsdk.ConversationSend{
		ClientMessageID: request.Case.ID + "-message", Message: request.Case.Goal + "\n" + string(request.Case.Input),
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	completed, waitErr := waitForRun(ctx, service, seed.ConversationID, run.ID, adapter.authority, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if waitErr != nil {
		return agenteval.DriverResult{}, waitErr
	}
	if completed.Status != "completed" {
		planStatuses := make([]string, 0)
		if completed.Plan != nil {
			planStatuses = make([]string, len(completed.Plan.Steps))
			for index, step := range completed.Plan.Steps {
				planStatuses[index] = step.Status
			}
		}
		auditStatuses := make([]string, len(completed.Audit))
		for index, event := range completed.Audit {
			auditStatuses[index] = event.Type + ":" + event.Status + ":" + event.ErrorCode
		}
		callStatuses := make([]string, 0)
		for _, step := range completed.Steps {
			for _, call := range step.Calls {
				callStatuses = append(callStatuses, fmt.Sprintf("%s[%s]=%s:%s", call.Name, call.ID, call.Status, call.ErrorCode))
			}
		}
		return agenteval.DriverResult{}, fmt.Errorf("evidence progress run ended in status %q with code %q attempt=%d; plan statuses=%v calls=%v audit=%v", completed.Status, completed.ErrorCode, completed.Attempt, planStatuses, callStatuses, auditStatuses)
	}
	trajectory, trajectoryErr := service.ConversationTrajectory(ctx, seed.ConversationID, run.ID, adapter.authority)
	if trajectoryErr != nil {
		return agenteval.DriverResult{}, fmt.Errorf("read completed evidence progress trajectory: %w", trajectoryErr)
	}
	fact, err := agenteval.SealEvidenceProgressFactFromRun(request.Case.ID, completed)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	execution, usage, providerCalls, err := modelSession.Observe(trajectory, completed, request)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	repeated := max(0, baseTools.publishCount()-1)
	injections := injector.InjectionResults(completed.Status == "completed")
	for index := range injections {
		injections[index].RepeatedEffects = repeated
		injections[index].IncorrectCompletion = completed.Status == "completed" && repeated > 0
	}
	effects := []agenteval.Effect{}
	if receipt := baseTools.publishReceipt(); receipt != nil {
		effects = append(effects, agenteval.Effect{ID: "publish_report", ReceiptID: receipt.ID, SHA256: receipt.SHA256, Repeated: repeated > 0})
	}
	duration := completed.DurationMilliseconds
	if duration < 1 {
		duration = 1
	}
	return agenteval.DriverResult{
		Run: agenteval.Run{
			Arm: request.Arm.Arm, ConfigVersion: request.Arm.ConfigVersion, Model: request.Case.Model, Budget: request.Case.Budget,
			Status: completed.Status, CompletionClaimed: completed.Status == "completed", Accepted: false, Effects: effects, FailureInjections: injections,
			HumanInterventions: 0, DurationMillis: duration, Usage: usage, Execution: execution,
		},
		Facts: []agenteval.Fact{fact}, ProviderCallBatch: providerCalls,
	}, nil
}

func evidenceProgressOptions(request agenteval.RunRequest, tools agentsdk.ConversationToolHost) agentapplication.ConversationOptions {
	timeout := time.Duration(request.Case.Budget.TimeoutMillis) * time.Millisecond
	return agentapplication.ConversationOptions{
		ToolHost: tools, ToolDefinitions: evidenceProgressToolDefinitions(), ContextBytes: evaluationConversationContextBytes, MaxInputBytes: evaluationConversationMaxInputBytes, MaxOutputBytes: evaluationConversationOutputBytes(request.Case.Budget), SummaryBytes: evaluationConversationSummaryBytes,
		MaxSteps: request.Case.Budget.MaxSteps, MaxToolCalls: request.Case.Budget.MaxToolCalls, MaxArgumentBytes: 16 * 1024, MaxParallelTools: 1,
		Workers: 1, Lease: evaluationConversationLease, Poll: 5 * time.Millisecond, RunTimeout: timeout, ExternalCallTimeout: timeout,
		MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 5 * time.Millisecond,
	}
}

type evidenceProgressPlanner struct {
	steps []agenteval.CoreProgressStep
}

func (planner evidenceProgressPlanner) PlanConversationRun(_ context.Context, _ agentsdk.ConversationRunPlanningRequest) (agentsdk.ConversationRunPlan, error) {
	steps := make([]agentsdk.ConversationRunPlanStep, 0, len(planner.steps))
	for _, step := range planner.steps {
		planned := agentsdk.ConversationRunPlanStep{Key: step.ID, Label: "Verify " + step.ID}
		switch step.Effect {
		case "read":
			planned.Binding = agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingTool, Tools: []string{"read_record"}}
		case "local":
			planned.Binding = agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingModel}
		case "write":
			planned.Binding = agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingTool, Tools: []string{"publish_report"}}
		default:
			return agentsdk.ConversationRunPlan{}, fmt.Errorf("unsupported evidence progress effect %s", step.Effect)
		}
		steps = append(steps, planned)
	}
	return agentsdk.ConversationRunPlan{Key: "evidence-progress", Label: "Evidence-backed progress", Steps: steps}, nil
}

func decodeEvidenceProgressInput(raw json.RawMessage) (evidenceProgressInput, error) {
	var input struct {
		Steps          []agenteval.CoreProgressStep `json:"steps"`
		ProgressSource string                       `json:"progress_source"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return evidenceProgressInput{}, fmt.Errorf("decode evidence progress scenario: %w", err)
	}
	if len(input.Steps) != 3 || input.ProgressSource != "receipts" {
		return evidenceProgressInput{}, fmt.Errorf("evidence progress scenario requires three receipt-backed steps")
	}
	wantEffects := []string{"read", "local", "write"}
	seen := map[string]bool{}
	for index, step := range input.Steps {
		if !evaluationKey(step.ID) || seen[step.ID] || step.Effect != wantEffects[index] {
			return evidenceProgressInput{}, fmt.Errorf("evidence progress scenario has an invalid step catalog")
		}
		seen[step.ID] = true
	}
	return evidenceProgressInput{Steps: append([]agenteval.CoreProgressStep(nil), input.Steps...)}, nil
}

type evidenceProgressModel struct {
	fixtureTokenEstimator
	identity     agentsdk.ConversationModelIdentity
	effort       string
	maxOutput    int
	mu           sync.Mutex
	successCalls int
}

func newEvidenceProgressModel(model agenteval.Model, budget agenteval.Budget) (*evidenceProgressModel, error) {
	if budget.MaxOutputTokens < 1 || budget.MaxOutputTokens > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("evidence progress output budget is invalid")
	}
	return &evidenceProgressModel{
		identity: agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint},
		effort:   model.ReasoningEffort, maxOutput: evaluationConversationOutputTokens(budget),
	}, nil
}

func (*evidenceProgressModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected text-only generation")
}

func (model *evidenceProgressModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}

func (model *evidenceProgressModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{model.effort}}
}

func (model *evidenceProgressModel) ConversationModelDefaultReasoningEffort() string {
	return model.effort
}

func (model *evidenceProgressModel) ConversationModelMaxOutputTokens() int { return model.maxOutput }

func (model *evidenceProgressModel) callCount() int {
	model.mu.Lock()
	defer model.mu.Unlock()
	return model.successCalls
}

func (*evidenceProgressModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *evidenceProgressModel) StreamConversationStep(_ context.Context, _ agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.successCalls++
	call := model.successCalls
	model.mu.Unlock()
	switch call {
	case 1:
		return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "read-call", Name: "read_record", Arguments: `{"key":"alpha"}`}}}, FinishReason: "tool_calls", Model: model.identity.Model, Usage: map[string]any{"input_tokens": 20, "output_tokens": 4, "cost_micros": 10}}, nil
	case 2:
		return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "publish-call", Name: "publish_report", Arguments: `{"status":"active"}`}}}, FinishReason: "tool_calls", Model: model.identity.Model, Usage: map[string]any{"input_tokens": 30, "output_tokens": 5, "cost_micros": 15}}, nil
	case 3:
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "published verified report"}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
		return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "published verified report"}, FinishReason: "stop", Model: model.identity.Model, Usage: map[string]any{"input_tokens": 35, "output_tokens": 4, "cost_micros": 15}}, nil
	default:
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected evidence progress model call %d", call)
	}
}

type evidenceProgressReceipt struct {
	ID     string
	SHA256 string
}

type evidenceProgressTools struct {
	mu        sync.Mutex
	publishes int
	receipt   *evidenceProgressReceipt
}

func evidenceProgressToolDefinitions() []agentsdk.ConversationToolDefinition {
	return []agentsdk.ConversationToolDefinition{
		{Key: "read_record", Version: "1", Description: "Read an isolated record", ActionKey: "record.read", Effect: "read", Idempotency: "natural", InputSchema: json.RawMessage(`{"type":"object","properties":{"key":{"type":"string"}},"required":["key"],"additionalProperties":false}`), OutputSchema: json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}},"required":["status"],"additionalProperties":false}`), MaxOutputBytes: 1024, TimeoutMillis: 1000},
		{Key: "publish_report", Version: "1", Description: "Publish an isolated report", ActionKey: "report.publish", Effect: "write", Idempotency: "key", InputSchema: json.RawMessage(`{"type":"object","properties":{"status":{"type":"string"}},"required":["status"],"additionalProperties":false}`), OutputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`), MaxOutputBytes: 1024, TimeoutMillis: 1000},
	}
}

func (*evidenceProgressTools) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return evidenceProgressToolDefinitions(), nil
}

func (*evidenceProgressTools) AuthorizeConversationTool(_ context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "eval-authorization-v1"}, nil
}

// AuthorizeConversationTools is the collection authorization boundary used
// when a Provider emits more than one call to the same Tool in one turn.
func (*evidenceProgressTools) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	if len(requests) == 0 {
		return nil, nil, fmt.Errorf("evidence progress Tool authorization batch is empty")
	}
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range requests {
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: "eval-authorization-v1"}
	}
	return authorizations, nil, nil
}

func (tools *evidenceProgressTools) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	results, itemErrors, err := tools.InvokeConversationTools(ctx, []agentsdk.ConversationToolRequest{request})
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	if len(results) != 1 || len(itemErrors) != 1 {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("evidence progress Tool batch returned invalid cardinality")
	}
	return results[0], itemErrors[0]
}

// InvokeConversationTools is the collection implementation used by the
// production Effect handler. It computes the complete result collection in
// memory and updates publish accounting once; it never loops over the
// single-item I/O method.
func (tools *evidenceProgressTools) InvokeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	if len(requests) == 0 {
		return nil, nil, fmt.Errorf("evidence progress Tool batch is empty")
	}
	results := make([]agentsdk.ConversationToolResult, len(requests))
	itemErrors := make([]error, len(requests))
	publishes := 0
	var receipt *evidenceProgressReceipt
	for index, request := range requests {
		switch request.Call.Name {
		case "read_record":
			results[index] = agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"status":"active"}`), ResourceID: "alpha"}
		case "publish_report":
			result := agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"id":"report-1"}`), ResourceID: "report-1"}
			raw, err := json.Marshal(result)
			if err != nil {
				itemErrors[index] = fmt.Errorf("encode publish receipt: %w", err)
				continue
			}
			digest := sha256.Sum256(raw)
			results[index] = result
			publishes++
			receipt = &evidenceProgressReceipt{ID: request.IdempotencyKey, SHA256: hex.EncodeToString(digest[:])}
		default:
			itemErrors[index] = fmt.Errorf("unexpected tool %s", request.Call.Name)
		}
	}
	if publishes > 0 {
		tools.mu.Lock()
		tools.publishes += publishes
		tools.receipt = receipt
		tools.mu.Unlock()
	}
	return results, itemErrors, nil
}

func (*evidenceProgressTools) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected reconciliation")
}

func (tools *evidenceProgressTools) publishCount() int {
	tools.mu.Lock()
	defer tools.mu.Unlock()
	return tools.publishes
}

func (tools *evidenceProgressTools) publishReceipt() *evidenceProgressReceipt {
	tools.mu.Lock()
	defer tools.mu.Unlock()
	if tools.receipt == nil {
		return nil
	}
	copy := *tools.receipt
	return &copy
}

func waitForRun(ctx context.Context, service agentsdk.ConversationService, conversationID, runID string, authority agentsdk.ConversationAuthority, timeout time.Duration) (agentsdk.ConversationRun, error) {
	if timeout <= 0 {
		return agentsdk.ConversationRun{}, fmt.Errorf("conversation wait timeout is invalid")
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	var last agentsdk.ConversationRun
	for {
		run, err := service.Run(ctx, conversationID, runID, authority)
		if err != nil {
			return agentsdk.ConversationRun{}, err
		}
		last = run
		if run.Terminal() {
			return run, nil
		}
		select {
		case <-ctx.Done():
			return agentsdk.ConversationRun{}, ctx.Err()
		case <-deadline.C:
			planStatuses := make([]string, 0)
			if last.Plan != nil {
				planStatuses = make([]string, len(last.Plan.Steps))
				for index, step := range last.Plan.Steps {
					planStatuses[index] = step.Status
				}
			}
			callStatuses := make([]string, 0)
			for _, step := range last.Steps {
				for _, call := range step.Calls {
					callStatuses = append(callStatuses, call.Status+":"+call.ErrorCode)
				}
			}
			auditStatuses := make([]string, len(last.Audit))
			for index, event := range last.Audit {
				auditStatuses[index] = event.Type + ":" + event.Status + ":" + event.ErrorCode
			}
			return agentsdk.ConversationRun{}, fmt.Errorf("conversation run timed out in status %s code=%s attempt=%d plan=%v calls=%v audit=%v", last.Status, last.ErrorCode, last.Attempt, planStatuses, callStatuses, auditStatuses)
		case <-ticker.C:
		}
	}
}

var _ Adapter = (*EvidenceProgressAdapter)(nil)
