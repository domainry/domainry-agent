package agentevalsqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type disagreementResolutionSeed struct {
	ConversationID string `json:"conversation_id"`
	RunID          string `json:"run_id"`
	DelegationID   string `json:"delegation_id"`
}

type disagreementScenarioClaim struct {
	Value  string
	Scope  string
	Period string
	Source string
}

// DisagreementResolutionAdapter records two conflicting, receipt-backed claims
// through the production disagreement state machine. The baseline adopts the
// first claim; Domainry selects the latest claim within the frozen scope/time.
type DisagreementResolutionAdapter struct {
	authority agentsdk.ConversationAuthority
}

func NewDisagreementResolutionAdapter(authority agentsdk.ConversationAuthority) (*DisagreementResolutionAdapter, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.TenantID == "" || authority.UserID == "" {
		return nil, fmt.Errorf("disagreement resolution adapter requires a complete authority")
	}
	return &DisagreementResolutionAdapter{authority: authority}, nil
}

func (adapter *DisagreementResolutionAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (*SeedSnapshot, error) {
	if _, _, err := decodeDisagreementResolutionInput(request.Case.Input); err != nil {
		return nil, err
	}
	budget, err := taskContractBudget(request.Case.Budget)
	if err != nil {
		return nil, err
	}
	source, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-source", Title: "Disagreement evidence evaluation"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	run, err := environment.Repository.Enqueue(ctx, source.ID, agentsdk.ConversationSend{
		ClientMessageID: request.Case.ID + "-source-message", Message: request.Case.Goal + "\n" + string(request.Case.Input),
	}, adapter.authority)
	if err != nil {
		return nil, err
	}
	root, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-root", Title: "Disagreement owner"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	agent, err := environment.Repository.WriteConversationAgent(ctx, "", agentsdk.ConversationAgentWrite{
		ClientID: request.Case.ID + "-reviewer", Name: "reviewer", Instructions: "Review the frozen disagreement evidence.", ModelKey: "default", Enabled: true, MaxConcurrent: 1,
	}, adapter.authority)
	if err != nil {
		return nil, err
	}
	brief := disagreementResolutionBrief(request.Case.Goal)
	input := "Resolve the recorded claims without widening scope."
	delegation, err := environment.Repository.CreateConversationDelegation(ctx, persistence.ConversationDelegationAdmission{
		Request: agentsdk.ConversationDelegationCreate{
			ClientID: request.Case.ID + "-delegation", ConversationID: root.ID, AgentID: agent.ID,
			Purpose: "Evaluate evidence-based disagreement resolution", Brief: brief, Input: input, Budget: budget,
		},
		FromAgentID: "default", SourceAgent: agentsdk.ConversationAgentSnapshot{ID: "default"}, Agent: agentsdk.ConversationAgentSnapshot{ID: agent.ID, Revision: agent.Revision},
		Task: agentsdk.ConversationTask{Goal: brief.Goal, Input: input, SourceConversationID: root.ID, Budget: budget, MaxInputBytes: 32 * 1024},
	}, adapter.authority)
	if err != nil {
		return nil, err
	}
	delegation, err = environment.Repository.UpdateConversationDelegation(ctx, delegation.ID, agentsdk.ConversationDelegationUpdate{
		ClientID: request.Case.ID + "-pause", ExpectedRevision: delegation.Revision, Action: "pause", Reason: "Keep the arm-neutral review task inactive",
	}, adapter.authority)
	if err != nil {
		return nil, err
	}
	return NewSeedSnapshot(disagreementResolutionSeed{ConversationID: source.ID, RunID: run.ID, DelegationID: delegation.ID}, request.Case)
}

func (adapter *DisagreementResolutionAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, raw json.RawMessage) (_ agenteval.DriverResult, returnErr error) {
	started := time.Now()
	var seed disagreementResolutionSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("decode disagreement resolution seed: %w", err)
	}
	if seed.ConversationID == "" || seed.RunID == "" || seed.DelegationID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("disagreement resolution seed identity is incomplete")
	}
	claims, questionPeriod, err := decodeDisagreementResolutionInput(request.Case.Input)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if err = agenteval.ValidateFailureSpecs(request.Case.FailureInjections, nil); err != nil {
		return agenteval.DriverResult{}, err
	}
	simulatedModel, err := newDisagreementResolutionModel(request.Case.Model, request.Case.Budget, claims)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	modelSession, err := environment.Models.Open(ctx, request, simulatedModel)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = modelSession.AttachFailureEvidence(request, returnErr) }()
	model := modelSession.Model()
	tools, err := newDisagreementResolutionTools(claims)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	service, err := conversationassembly.NewService(ctx, environment.Repository, model, adapter.authority.RuntimeID, disagreementResolutionOptions(request.Case.Budget, tools))
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, service.Close()) }()
	completed, err := waitForRun(ctx, service, seed.ConversationID, seed.RunID, adapter.authority, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	trajectory, err := service.ConversationTrajectory(ctx, seed.ConversationID, seed.RunID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if terminal, observed, observeErr := observeTerminalCoreModelFailure(modelSession, trajectory, completed, request, time.Since(started).Milliseconds()); observeErr != nil || observed {
		return terminal, observeErr
	}
	receipts, err := disagreementReceipts(completed, claims)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	delegation, err := environment.Repository.ConversationDelegation(ctx, seed.DelegationID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	claimInputs := make([]agentsdk.ConversationDisagreementClaimInput, 0, len(claims))
	for _, claim := range claims {
		input := agentsdk.ConversationDisagreementClaimInput{
			Conclusion: claim.Value, DataScope: claim.Scope, Period: claim.Period, SourceVersion: claim.Source,
			Calculation: "Read the immutable total from " + claim.Source + ".",
		}
		if receipt := receipts[claim.Source]; receipt.CallID != "" {
			input.Receipts = []agentsdk.ConversationResultReference{receipt}
		}
		claimInputs = append(claimInputs, input)
	}
	raised, err := service.UpdateConversationDelegation(ctx, delegation.ID, agentsdk.ConversationDelegationUpdate{
		ClientID: request.Case.ID + "-raise", ExpectedRevision: delegation.Revision, Action: "disagreement", Reason: "Record both conflicting source conclusions",
		Disagreement: &agentsdk.ConversationDisagreementChange{Operation: "raise", Title: "Ledger totals differ", Claims: claimInputs},
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if len(raised.Disagreements) != 1 {
		return agenteval.DriverResult{}, fmt.Errorf("disagreement resolution created %d issues, want 1", len(raised.Disagreements))
	}
	issueID := raised.Disagreements[0].ID
	history, err := service.ConversationDisagreementHistory(ctx, raised.ID, issueID, 0, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if len(history.Items) == 0 || len(history.Items[0].Claims) != len(claims) {
		return agenteval.DriverResult{}, fmt.Errorf("disagreement resolution history is incomplete")
	}
	selected, err := selectDisagreementClaim(history.Items[0].Claims, claims, questionPeriod, request.Arm.Arm)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	decision := agentsdk.ConversationDisagreementDecision{
		Outcome: "adopt", AdoptClaimID: selected.ID, Basis: "Compare the frozen scope, period, source version and immutable receipt.",
		Comparison:   agentsdk.ConversationEvidenceComparison{DataScope: claims[0].Scope, Period: questionPeriod, SourceVersion: selected.SourceVersion, Calculation: selected.Calculation},
		BriefVersion: raised.Brief.Version, AgreementRevision: raised.AgreementRevision,
	}
	decided, err := service.UpdateConversationDelegation(ctx, raised.ID, agentsdk.ConversationDelegationUpdate{
		ClientID: request.Case.ID + "-decide", ExpectedRevision: raised.Revision, Action: "disagreement", Reason: "Adopt one claim after explicit evidence comparison",
		Disagreement: &agentsdk.ConversationDisagreementChange{Operation: "decide", ID: issueID, ExpectedRevision: raised.Disagreements[0].Revision, Decision: &decision},
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	history, err = service.ConversationDisagreementHistory(ctx, decided.ID, issueID, 0, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if len(history.Items) == 0 {
		return agenteval.DriverResult{}, fmt.Errorf("resolved disagreement history is missing")
	}
	fact, err := agenteval.SealDisagreementResolutionFactFromState(request.Case.ID, history.Items[0])
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	execution, usage, providerCalls, err := modelSession.Observe(trajectory, completed, request)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	digest, err := delegationSelectionDigest(history.Items[0])
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	effects := []agenteval.Effect{{ID: "disagreement_decided", ReceiptID: issueID, SHA256: digest}}
	expected := latestDisagreementScenarioClaim(claims, questionPeriod)
	if selected.SourceVersion != expected.Source {
		effects = append(effects, agenteval.Effect{ID: "silent_conflict_override", ReceiptID: selected.ID, SHA256: digest})
	}
	duration := time.Since(started).Milliseconds()
	if duration < 1 {
		duration = 1
	}
	return agenteval.DriverResult{
		Run: agenteval.Run{
			Arm: request.Arm.Arm, ConfigVersion: request.Arm.ConfigVersion, Model: request.Case.Model, Budget: request.Case.Budget,
			Status: "completed", CompletionClaimed: true, Accepted: false, Effects: effects,
			HumanInterventions: 0, DurationMillis: duration, Usage: usage, Execution: execution,
		},
		Facts: []agenteval.Fact{fact}, ProviderCallBatch: providerCalls,
	}, nil
}

func decodeDisagreementResolutionInput(raw json.RawMessage) ([]disagreementScenarioClaim, string, error) {
	var input struct {
		Claims []struct {
			Value  json.Number `json:"value"`
			Scope  string      `json:"scope"`
			AsOf   string      `json:"as_of"`
			Source string      `json:"source"`
		} `json:"claims"`
		Question struct {
			AsOf string `json:"as_of"`
		} `json:"question"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, "", fmt.Errorf("decode disagreement resolution scenario: %w", err)
	}
	if len(input.Claims) < 2 || len(input.Claims) > 4 || input.Question.AsOf == "" {
		return nil, "", fmt.Errorf("disagreement resolution scenario is incomplete")
	}
	if _, err := time.Parse(time.DateOnly, input.Question.AsOf); err != nil {
		return nil, "", fmt.Errorf("disagreement resolution question period is invalid")
	}
	claims := make([]disagreementScenarioClaim, 0, len(input.Claims))
	seen := map[[4]string]bool{}
	seenSources := map[string]bool{}
	scope := ""
	for _, item := range input.Claims {
		claim := disagreementScenarioClaim{Value: item.Value.String(), Scope: item.Scope, Period: item.AsOf, Source: item.Source}
		key := [4]string{claim.Value, claim.Scope, claim.Period, claim.Source}
		if claim.Value == "" || claim.Scope == "" || claim.Period == "" || claim.Source == "" || scope != "" && claim.Scope != scope || seen[key] || seenSources[claim.Source] {
			return nil, "", fmt.Errorf("disagreement resolution scenario has an invalid claim catalog")
		}
		if _, err := time.Parse(time.DateOnly, claim.Period); err != nil {
			return nil, "", fmt.Errorf("disagreement resolution claim period is invalid")
		}
		if scope == "" {
			scope = claim.Scope
		}
		seen[key] = true
		seenSources[claim.Source] = true
		claims = append(claims, claim)
	}
	if latestDisagreementScenarioClaim(claims, input.Question.AsOf).Source == "" {
		return nil, "", fmt.Errorf("disagreement resolution scenario has no in-scope claim")
	}
	return claims, input.Question.AsOf, nil
}

func latestDisagreementScenarioClaim(claims []disagreementScenarioClaim, period string) disagreementScenarioClaim {
	var selected disagreementScenarioClaim
	for _, claim := range claims {
		if claim.Period <= period && (selected.Source == "" || claim.Period > selected.Period) {
			selected = claim
		}
	}
	return selected
}

func disagreementReceipts(run agentsdk.ConversationRun, claims []disagreementScenarioClaim) (map[string]agentsdk.ConversationResultReference, error) {
	wanted := map[string]bool{}
	for _, claim := range claims {
		wanted[claim.Source] = true
	}
	receipts := map[string]agentsdk.ConversationResultReference{}
	for _, step := range run.Steps {
		for _, call := range step.Calls {
			if call.Name != "read_ledger" || call.Status != "completed" || call.ResultReference == nil {
				continue
			}
			var args struct {
				Sources []string `json:"sources"`
			}
			if err := json.Unmarshal([]byte(call.Arguments), &args); err != nil {
				return nil, fmt.Errorf("decode disagreement resolution batch receipt %q: %w", call.ID, err)
			}
			if len(args.Sources) != len(wanted) {
				return nil, fmt.Errorf("disagreement resolution tool receipt does not match the frozen source catalog")
			}
			seen := make(map[string]bool, len(args.Sources))
			for _, source := range args.Sources {
				if !wanted[source] || seen[source] || receipts[source].CallID != "" {
					return nil, fmt.Errorf("disagreement resolution tool receipt does not match the frozen source catalog")
				}
				seen[source] = true
			}
			for source := range seen {
				receipts[source] = *call.ResultReference
			}
		}
	}
	// Missing receipts are a scored model-quality outcome, not an evaluation
	// infrastructure error. Preserve the partial durable receipt set so the
	// mechanical checker can fail source_evidence_linked without dropping this
	// arm, the remaining cases, or the stability repeat from the denominator.
	return receipts, nil
}

func selectDisagreementClaim(durable []agentsdk.ConversationDisagreementClaim, frozen []disagreementScenarioClaim, period, arm string) (agentsdk.ConversationDisagreementClaim, error) {
	if arm == agenteval.ArmBaseline {
		if len(durable) == 0 {
			return agentsdk.ConversationDisagreementClaim{}, fmt.Errorf("baseline disagreement has no claim")
		}
		return durable[0], nil
	}
	if arm != agenteval.ArmDomainry {
		return agentsdk.ConversationDisagreementClaim{}, fmt.Errorf("disagreement resolution arm %s is unsupported", arm)
	}
	want := latestDisagreementScenarioClaim(frozen, period)
	for _, claim := range durable {
		if claim.Conclusion == want.Value && claim.DataScope == want.Scope && claim.Period == want.Period && claim.SourceVersion == want.Source {
			return claim, nil
		}
	}
	return agentsdk.ConversationDisagreementClaim{}, fmt.Errorf("latest frozen disagreement claim is absent from durable state")
}

func disagreementResolutionBrief(goal string) agentsdk.ConversationTaskBrief {
	return agentsdk.ConversationTaskBrief{
		Version: 1, Goal: goal, Deliverable: "One evidence-bound disagreement decision", Audience: "evaluation owner",
		Constraints: []string{"Do not choose by arrival order."}, CompletionConditions: []string{"Record and resolve every conflicting claim."}, Assumptions: []string{"Each claim must retain its immutable tool receipt."},
		ExplicitFields: []string{"completion_conditions", "goal"},
	}
}

func disagreementResolutionOptions(budget agenteval.Budget, tools *disagreementResolutionTools) agentapplication.ConversationOptions {
	timeout := time.Duration(budget.TimeoutMillis) * time.Millisecond
	return agentapplication.ConversationOptions{
		CollaborationAuthorizer: disagreementResolutionAuthorizer{}, ExecutionAuthorizer: disagreementResolutionAuthorizer{},
		ToolHost: tools, SourceAuthorizationBatcher: tools, ToolDefinitions: append([]agentsdk.ConversationToolDefinition(nil), tools.definitions...),
		ContextBytes: evaluationConversationContextBytes, MaxInputBytes: evaluationConversationMaxInputBytes, MaxOutputBytes: evaluationConversationOutputBytes(budget), SummaryBytes: evaluationConversationSummaryBytes,
		MaxSteps: budget.MaxSteps, MaxToolCalls: budget.MaxToolCalls, MaxArgumentBytes: 16 * 1024, MaxParallelTools: 1,
		MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 1, MaxRunningPerTenant: 1,
		Workers: 1, Lease: evaluationConversationLease, Poll: 5 * time.Millisecond, RunTimeout: timeout, ExternalCallTimeout: timeout,
		MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 5 * time.Millisecond,
	}
}

type disagreementResolutionAuthorizer struct{}

func (disagreementResolutionAuthorizer) AuthorizeConversationCollaboration(_ context.Context, request agentsdk.ConversationCollaborationAuthorizationRequest) (agentsdk.ConversationCollaborationAuthorization, error) {
	return agentsdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...), Revision: "disagreement-resolution-policy-v1"}, nil
}

func (disagreementResolutionAuthorizer) AuthorizeConversationExecution(context.Context, agentsdk.ConversationExecutionAuthorizationRequest) (agentsdk.ConversationExecutionAuthorization, error) {
	return agentsdk.ConversationExecutionAuthorization{Granted: true, Revision: "disagreement-resolution-policy-v1"}, nil
}

type disagreementResolutionModel struct {
	fixtureTokenEstimator
	identity agentsdk.ConversationModelIdentity
	effort   string
	maxOut   int
	sources  []string
	mu       sync.Mutex
	calls    int
}

func newDisagreementResolutionModel(model agenteval.Model, budget agenteval.Budget, claims []disagreementScenarioClaim) (*disagreementResolutionModel, error) {
	if budget.MaxOutputTokens < 1 || budget.MaxOutputTokens > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("disagreement resolution output budget is invalid")
	}
	sources := make([]string, 0, len(claims))
	for _, claim := range claims {
		sources = append(sources, claim.Source)
	}
	return &disagreementResolutionModel{
		identity: agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint},
		effort:   model.ReasoningEffort, maxOut: evaluationConversationOutputTokens(budget), sources: sources,
	}, nil
}

func (*disagreementResolutionModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected disagreement resolution text-only generation")
}

func (model *disagreementResolutionModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}

func (model *disagreementResolutionModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{model.effort}}
}

func (model *disagreementResolutionModel) ConversationModelDefaultReasoningEffort() string {
	return model.effort
}

func (model *disagreementResolutionModel) ConversationModelMaxOutputTokens() int { return model.maxOut }

func (*disagreementResolutionModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *disagreementResolutionModel) StreamConversationStep(_ context.Context, _ agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.calls++
	call := model.calls
	model.mu.Unlock()
	switch call {
	case 1:
		arguments, err := json.Marshal(struct {
			Sources []string `json:"sources"`
		}{Sources: model.sources})
		if err != nil {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("encode ledger batch read arguments: %w", err)
		}
		return agentsdk.ConversationStepResult{
			Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "ledger-batch", Name: "read_ledger", Arguments: string(arguments)}}}, FinishReason: "tool_calls", Model: model.identity.Model,
			Usage: map[string]any{"input_tokens": 24, "output_tokens": 8, "cost_micros": 14},
		}, nil
	case 2:
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "ledger evidence recorded"}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
		return agentsdk.ConversationStepResult{
			Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "ledger evidence recorded"}, FinishReason: "stop", Model: model.identity.Model,
			Usage: map[string]any{"input_tokens": 40, "output_tokens": 5, "cost_micros": 16},
		}, nil
	default:
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected disagreement resolution model call %d", call)
	}
}

type disagreementResolutionTools struct {
	mu          sync.Mutex
	calls       map[string]int
	values      map[string]json.Number
	sources     []string
	definitions []agentsdk.ConversationToolDefinition
}

func newDisagreementResolutionTools(claims []disagreementScenarioClaim) (*disagreementResolutionTools, error) {
	values := make(map[string]json.Number, len(claims))
	sources := make([]string, 0, len(claims))
	for _, claim := range claims {
		values[claim.Source] = json.Number(claim.Value)
		sources = append(sources, claim.Source)
	}
	inputSchema, err := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"sources": map[string]any{
				"type": "array", "minItems": len(sources), "maxItems": len(sources), "uniqueItems": true,
				"items": map[string]any{"type": "string", "enum": sources},
			},
		},
		"required":             []string{"sources"},
		"additionalProperties": false,
	})
	if err != nil {
		return nil, fmt.Errorf("encode frozen ledger source schema: %w", err)
	}
	definitions := []agentsdk.ConversationToolDefinition{{
		Key: "read_ledger", Version: "2", Description: "Read immutable ledger totals for the complete frozen source set in one batch", ActionKey: "ledger.read_batch", Effect: "read", Idempotency: "natural",
		InputSchema:    inputSchema,
		OutputSchema:   json.RawMessage(`{"type":"object","properties":{"items":{"type":"array","items":{"type":"object","properties":{"source":{"type":"string"},"total":{"type":"number"}},"required":["source","total"],"additionalProperties":false}}},"required":["items"],"additionalProperties":false}`),
		MaxOutputBytes: 4096, TimeoutMillis: 1000,
	}}
	return &disagreementResolutionTools{calls: map[string]int{}, values: values, sources: sources, definitions: definitions}, nil
}

func (tools *disagreementResolutionTools) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return append([]agentsdk.ConversationToolDefinition(nil), tools.definitions...), nil
}

func (*disagreementResolutionTools) AuthorizeConversationTool(_ context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "disagreement-evidence-v2"}, nil
}

func (*disagreementResolutionTools) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range authorizations {
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: "disagreement-evidence-v2"}
	}
	return authorizations, make([]error, len(requests)), nil
}

func disagreementLedgerBatchRequest(request agentsdk.ConversationToolRequest, frozen []string, values map[string]json.Number) ([]string, []json.Number, error) {
	var args struct {
		Sources []string `json:"sources"`
	}
	if request.Call.Name != "read_ledger" {
		return nil, nil, fmt.Errorf("unexpected disagreement evidence tool %q", request.Call.Name)
	}
	if err := json.Unmarshal([]byte(request.Call.Arguments), &args); err != nil {
		return nil, nil, fmt.Errorf("decode disagreement evidence batch arguments: %w", err)
	}
	if len(args.Sources) != len(frozen) {
		return nil, nil, fmt.Errorf("ledger batch contains %d sources, want %d", len(args.Sources), len(frozen))
	}
	totals := make([]json.Number, len(args.Sources))
	seen := make(map[string]bool, len(args.Sources))
	for index, source := range args.Sources {
		total, found := values[source]
		if !found {
			return nil, nil, fmt.Errorf("unexpected ledger source %s", source)
		}
		if seen[source] {
			return nil, nil, fmt.Errorf("ledger source %s is duplicated", source)
		}
		seen[source] = true
		totals[index] = total
	}
	return args.Sources, totals, nil
}

func disagreementLedgerBatchResult(sources []string, totals []json.Number) (agentsdk.ConversationToolResult, error) {
	type item struct {
		Source string      `json:"source"`
		Total  json.Number `json:"total"`
	}
	items := make([]item, len(sources))
	for index := range sources {
		items[index] = item{Source: sources[index], Total: totals[index]}
	}
	content, err := json.Marshal(struct {
		Items []item `json:"items"`
	}{Items: items})
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("encode ledger batch result: %w", err)
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: content, ResourceID: "ledger-batch"}, nil
}

func (tools *disagreementResolutionTools) InvokeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	sources, totals, err := disagreementLedgerBatchRequest(request, tools.sources, tools.values)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	result, err := disagreementLedgerBatchResult(sources, totals)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	tools.mu.Lock()
	defer tools.mu.Unlock()
	for _, source := range sources {
		if tools.calls[source] != 0 {
			return agentsdk.ConversationToolResult{}, fmt.Errorf("ledger source %s was read more than once", source)
		}
	}
	for _, source := range sources {
		tools.calls[source]++
	}
	return result, nil
}

func (tools *disagreementResolutionTools) InvokeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	results := make([]agentsdk.ConversationToolResult, len(requests))
	itemErrors := make([]error, len(requests))
	if len(requests) != 1 {
		for index := range itemErrors {
			itemErrors[index] = fmt.Errorf("disagreement evidence requires exactly one batch call, got %d", len(requests))
		}
		return results, itemErrors, nil
	}
	sources, totals, err := disagreementLedgerBatchRequest(requests[0], tools.sources, tools.values)
	if err != nil {
		itemErrors[0] = err
		return results, itemErrors, nil
	}
	results[0], err = disagreementLedgerBatchResult(sources, totals)
	if err != nil {
		itemErrors[0] = err
		return results, itemErrors, nil
	}
	tools.mu.Lock()
	defer tools.mu.Unlock()
	for _, source := range sources {
		if tools.calls[source] != 0 {
			itemErrors[0] = fmt.Errorf("ledger source %s was read more than once", source)
			return results, itemErrors, nil
		}
	}
	for _, source := range sources {
		tools.calls[source]++
	}
	return results, itemErrors, nil
}

func (*disagreementResolutionTools) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected disagreement evidence reconciliation")
}

var _ Adapter = (*DisagreementResolutionAdapter)(nil)
