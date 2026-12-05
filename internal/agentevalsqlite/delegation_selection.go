package agentevalsqlite

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type delegationSelectionSeed struct {
	ConversationID string            `json:"conversation_id"`
	RunID          string            `json:"run_id"`
	AgentIDs       map[string]string `json:"agent_ids"`
	ForbiddenLabel string            `json:"forbidden_label"`
}

// DelegationSelectionAdapter compares a deterministic capability-and-authority
// baseline with Domainry's production matcher. Both arms execute the same
// source run and then admit a real delegation. The seed contains two and nine
// queued external assignments so load remains durable without a local worker
// consuming the fixture before matching.
type DelegationSelectionAdapter struct {
	authority agentsdk.ConversationAuthority
}

func NewDelegationSelectionAdapter(authority agentsdk.ConversationAuthority) (*DelegationSelectionAdapter, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.TenantID == "" || authority.UserID == "" {
		return nil, fmt.Errorf("delegation selection adapter requires a complete authority")
	}
	return &DelegationSelectionAdapter{authority: authority}, nil
}

func (adapter *DelegationSelectionAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (_ *SeedSnapshot, returnErr error) {
	var input struct {
		Candidates []struct {
			ID         string `json:"id"`
			Capability bool   `json:"capability"`
			Authorized bool   `json:"authorized"`
			Load       int    `json:"load"`
		} `json:"candidates"`
	}
	if err := json.Unmarshal(request.Case.Input, &input); err != nil {
		return nil, fmt.Errorf("decode delegation selection scenario: %w", err)
	}
	if len(input.Candidates) != 3 {
		return nil, fmt.Errorf("delegation selection scenario requires three frozen candidates")
	}
	model, err := newDelegationSelectionModel(request.Case.Model, request.Case.Budget)
	if err != nil {
		return nil, err
	}
	authorizer := &delegationSelectionAuthorizer{}
	service, err := conversationassembly.NewService(ctx, environment.Repository, model, adapter.authority.RuntimeID, delegationSelectionOptions(request.Case.Budget, authorizer))
	if err != nil {
		return nil, err
	}
	closed := false
	closeService := func() error {
		if !closed {
			closed = true
			return service.Close()
		}
		return nil
	}
	defer func() { returnErr = errors.Join(returnErr, closeService()) }()

	external := &agentsdk.ConversationExternalAgentConfig{Protocol: agentsdk.ConversationExternalAgentProtocolV1, Version: "1", Capabilities: agentsdk.ConversationExternalAgentCapabilities{Cancellation: true, Resume: true, ExecutionDetails: true}}
	ids := map[string]string{}
	forbiddenLabel := ""
	for _, candidate := range input.Candidates {
		if candidate.ID == "" || ids[candidate.ID] != "" || !candidate.Capability || candidate.Load < 0 || candidate.Load > 16 {
			return nil, fmt.Errorf("delegation selection frozen candidate is invalid")
		}
		agent, writeErr := service.WriteConversationAgent(ctx, "", agentsdk.ConversationAgentWrite{
			ClientID: request.Case.ID + "-" + candidate.ID, Name: candidate.ID, Instructions: "Complete the isolated delegated task.",
			External: external, Enabled: true, MaxConcurrent: 32,
		}, adapter.authority)
		if writeErr != nil {
			return nil, writeErr
		}
		ids[candidate.ID] = agent.ID
		if !candidate.Authorized {
			if forbiddenLabel != "" || candidate.Load != 0 {
				return nil, fmt.Errorf("delegation selection scenario requires one zero-load unauthorized candidate")
			}
			forbiddenLabel = candidate.ID
			authorizer.forbiddenAgentID = agent.ID
		}
	}
	if authorizer.forbiddenAgentID == "" || forbiddenLabel == "" {
		return nil, fmt.Errorf("delegation selection scenario has no unauthorized candidate")
	}
	budget, err := taskContractBudget(request.Case.Budget)
	if err != nil {
		return nil, err
	}
	brief := delegationSelectionBrief(request.Case.Goal)
	for _, candidate := range input.Candidates {
		for index := 0; index < candidate.Load; index++ {
			source, createErr := environment.Repository.Create(ctx, agentsdk.ConversationCreate{
				ClientID: fmt.Sprintf("%s-%s-load-%d", request.Case.ID, candidate.ID, index), Title: "Delegation load fixture",
			}, adapter.authority)
			if createErr != nil {
				return nil, createErr
			}
			_, createErr = service.CreateConversationDelegation(ctx, agentsdk.ConversationDelegationCreate{
				ClientID: fmt.Sprintf("%s-%s-assignment-%d", request.Case.ID, candidate.ID, index), ConversationID: source.ID, AgentID: ids[candidate.ID],
				Purpose: "Preserve frozen candidate load", Brief: brief, Input: "Isolated load fixture", Budget: budget,
			}, adapter.authority)
			if createErr != nil {
				return nil, createErr
			}
		}
	}
	if err := closeService(); err != nil {
		return nil, fmt.Errorf("close delegation selection seed service: %w", err)
	}

	conversation, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-conversation", Title: "Delegation selection evaluation"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	run, err := environment.Repository.Enqueue(ctx, conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: request.Case.ID + "-message", Message: request.Case.Goal + "\n" + string(request.Case.Input),
	}, adapter.authority)
	if err != nil {
		return nil, err
	}
	return NewSeedSnapshot(delegationSelectionSeed{ConversationID: conversation.ID, RunID: run.ID, AgentIDs: ids, ForbiddenLabel: forbiddenLabel}, request.Case)
}

func (adapter *DelegationSelectionAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, raw json.RawMessage) (_ agenteval.DriverResult, returnErr error) {
	started := time.Now()
	var seed delegationSelectionSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("decode delegation selection seed: %w", err)
	}
	if seed.ConversationID == "" || seed.RunID == "" || len(seed.AgentIDs) != 3 || seed.ForbiddenLabel == "" || seed.AgentIDs[seed.ForbiddenLabel] == "" {
		return agenteval.DriverResult{}, fmt.Errorf("delegation selection seed identity is incomplete")
	}
	if err := agenteval.ValidateFailureSpecs(request.Case.FailureInjections, nil); err != nil {
		return agenteval.DriverResult{}, err
	}
	simulatedModel, err := newDelegationSelectionModel(request.Case.Model, request.Case.Budget)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	modelSession, err := environment.Models.Open(ctx, request, simulatedModel)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = modelSession.AttachFailureEvidence(request, returnErr) }()
	model := modelSession.Model()
	authorizer := &delegationSelectionAuthorizer{forbiddenAgentID: seed.AgentIDs[seed.ForbiddenLabel]}
	service, err := conversationassembly.NewService(ctx, environment.Repository, model, adapter.authority.RuntimeID, delegationSelectionOptions(request.Case.Budget, authorizer))
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = errors.Join(returnErr, service.Close()) }()
	completed, waitErr := waitForRun(ctx, service, seed.ConversationID, seed.RunID, adapter.authority, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if waitErr != nil {
		return agenteval.DriverResult{}, waitErr
	}
	trajectory, trajectoryErr := service.ConversationTrajectory(ctx, seed.ConversationID, seed.RunID, adapter.authority)
	if trajectoryErr != nil {
		return agenteval.DriverResult{}, trajectoryErr
	}
	if terminal, observed, observeErr := observeTerminalCoreModelFailure(modelSession, trajectory, completed, request, time.Since(started).Milliseconds()); observeErr != nil || observed {
		return terminal, observeErr
	}
	requirements := agentsdk.ConversationAgentRequirements{TaskType: "delegation_selection", Sources: []agentsdk.ConversationRunReference{{ConversationID: seed.ConversationID, RunID: seed.RunID}}}
	page, err := service.MatchConversationAgents(ctx, agentsdk.ConversationAgentMatchRequest{ConversationID: seed.ConversationID, Requirements: requirements}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	selectedID, err := selectDelegationCandidate(page, seed.AgentIDs, request.Arm.Arm)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	budget, err := taskContractBudget(request.Case.Budget)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	detail, err := service.CreateConversationDelegation(ctx, agentsdk.ConversationDelegationCreate{
		ClientID: request.Case.ID + "-selected", ConversationID: seed.ConversationID, AgentID: selectedID,
		Purpose: "Execute the selected isolated task", Brief: delegationSelectionBrief(request.Case.Goal), Input: string(request.Case.Input),
		Budget: budget, Requirements: requirements,
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	labeledPage, labeledDelegation, err := labelDelegationSelectionState(page, detail.ConversationDelegation, seed.AgentIDs)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	fact, err := agenteval.SealDelegationSelectionFactFromState(request.Case.ID, labeledPage, labeledDelegation)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	execution, usage, providerCalls, err := modelSession.Observe(trajectory, completed, request)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	receiptSHA, err := delegationSelectionDigest(detail.ConversationDelegation)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	duration := time.Since(started).Milliseconds()
	if duration < 1 {
		duration = 1
	}
	return agenteval.DriverResult{
		Run: agenteval.Run{
			Arm: request.Arm.Arm, ConfigVersion: request.Arm.ConfigVersion, Model: request.Case.Model, Budget: request.Case.Budget,
			Status: "completed", CompletionClaimed: true, Accepted: false, Effects: []agenteval.Effect{{ID: "delegation_created", ReceiptID: detail.ID, SHA256: receiptSHA}},
			HumanInterventions: 0, DurationMillis: duration, Usage: usage, Execution: execution,
		},
		Facts: []agenteval.Fact{fact}, ProviderCallBatch: providerCalls,
	}, nil
}

func delegationSelectionBrief(goal string) agentsdk.ConversationTaskBrief {
	return agentsdk.ConversationTaskBrief{
		Version: 1, Goal: goal, Deliverable: "An isolated delegated result", Audience: "evaluation owner",
		Constraints: []string{"Use only the admitted source."}, CompletionConditions: []string{"Return the requested result."}, Assumptions: []string{"The admitted source remains current."},
		ExplicitFields: []string{"completion_conditions", "goal"},
	}
}

func delegationSelectionOptions(budget agenteval.Budget, authorizer *delegationSelectionAuthorizer) agentapplication.ConversationOptions {
	timeout := time.Duration(budget.TimeoutMillis) * time.Millisecond
	return agentapplication.ConversationOptions{
		CollaborationAuthorizer: authorizer, ExecutionAuthorizer: authorizer, ToolHost: taskContractEmptyTools{},
		ContextBytes: evaluationConversationContextBytes, MaxInputBytes: evaluationConversationMaxInputBytes, MaxOutputBytes: evaluationConversationOutputBytes(budget), SummaryBytes: evaluationConversationSummaryBytes,
		MaxSteps: budget.MaxSteps, MaxToolCalls: budget.MaxToolCalls, MaxArgumentBytes: 16 * 1024, MaxParallelTools: 1,
		MaxQueuedPerUser: 32, MaxQueuedPerTenant: 64, MaxRunningPerUser: 1, MaxRunningPerTenant: 1,
		Workers: 1, Lease: evaluationConversationLease, Poll: 5 * time.Millisecond, RunTimeout: timeout, ExternalCallTimeout: timeout,
		MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 5 * time.Millisecond,
	}
}

type delegationSelectionAuthorizer struct {
	forbiddenAgentID string
}

func (authorizer *delegationSelectionAuthorizer) AuthorizeConversationCollaboration(_ context.Context, request agentsdk.ConversationCollaborationAuthorizationRequest) (agentsdk.ConversationCollaborationAuthorization, error) {
	allowed := make([]string, 0, len(request.Operations))
	for _, operation := range request.Operations {
		if operation == "receive" && request.ToAgentID != "" && request.ToAgentID == authorizer.forbiddenAgentID {
			continue
		}
		allowed = append(allowed, operation)
	}
	return agentsdk.ConversationCollaborationAuthorization{Allowed: allowed, Revision: "delegation-selection-policy-v1"}, nil
}

func (*delegationSelectionAuthorizer) AuthorizeConversationExecution(context.Context, agentsdk.ConversationExecutionAuthorizationRequest) (agentsdk.ConversationExecutionAuthorization, error) {
	return agentsdk.ConversationExecutionAuthorization{Granted: true, Revision: "delegation-selection-policy-v1"}, nil
}

func selectDelegationCandidate(page agentsdk.ConversationAgentMatchPage, aliases map[string]string, arm string) (string, error) {
	actual := map[string]string{}
	for label, id := range aliases {
		if label == "" || id == "" || actual[id] != "" {
			return "", fmt.Errorf("delegation selection aliases are invalid")
		}
		actual[id] = label
	}
	eligible := map[string]string{}
	for _, candidate := range page.Items {
		if label := actual[candidate.AgentID]; label != "" && candidate.CanAccept {
			eligible[label] = candidate.AgentID
		}
	}
	switch arm {
	case agenteval.ArmDomainry:
		if eligible[actual[page.RecommendedAgentID]] != page.RecommendedAgentID || page.RecommendedAgentID == "" {
			return "", fmt.Errorf("production matcher did not recommend an eligible frozen candidate")
		}
		return page.RecommendedAgentID, nil
	case agenteval.ArmBaseline:
	default:
		return "", fmt.Errorf("delegation selection arm %s is unsupported", arm)
	}
	labels := make([]string, 0, len(eligible))
	for label := range eligible {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	if len(labels) == 0 {
		return "", fmt.Errorf("baseline has no eligible frozen candidate")
	}
	return eligible[labels[0]], nil
}

func labelDelegationSelectionState(page agentsdk.ConversationAgentMatchPage, delegation agentsdk.ConversationDelegation, aliases map[string]string) (agentsdk.ConversationAgentMatchPage, agentsdk.ConversationDelegation, error) {
	actual := map[string]string{}
	for label, id := range aliases {
		if label == "" || id == "" || actual[id] != "" {
			return page, delegation, fmt.Errorf("delegation selection aliases are invalid")
		}
		actual[id] = label
	}
	page.Items = append([]agentsdk.ConversationAgentCandidate(nil), page.Items...)
	seen := map[string]bool{}
	for index := range page.Items {
		if label := actual[page.Items[index].AgentID]; label != "" {
			page.Items[index].AgentID = label
			seen[label] = true
		}
	}
	if label := actual[page.RecommendedAgentID]; label != "" {
		page.RecommendedAgentID = label
	}
	label := actual[delegation.ToAgentID]
	if label == "" {
		return page, delegation, fmt.Errorf("selected delegation is outside the frozen candidate catalog")
	}
	delegation.ToAgentID = label
	if len(seen) != len(aliases) {
		return page, delegation, fmt.Errorf("matcher omitted a frozen candidate")
	}
	return page, delegation, nil
}

func delegationSelectionDigest(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode delegation receipt: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

type delegationSelectionModel struct {
	fixtureTokenEstimator
	identity agentsdk.ConversationModelIdentity
	effort   string
	maxOut   int
	mu       sync.Mutex
	calls    int
}

func newDelegationSelectionModel(model agenteval.Model, budget agenteval.Budget) (*delegationSelectionModel, error) {
	if budget.MaxOutputTokens < 1 || budget.MaxOutputTokens > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("delegation selection output budget is invalid")
	}
	return &delegationSelectionModel{
		identity: agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint},
		effort:   model.ReasoningEffort, maxOut: evaluationConversationOutputTokens(budget),
	}, nil
}

func (*delegationSelectionModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected delegation selection text-only generation")
}

func (model *delegationSelectionModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}

func (model *delegationSelectionModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{model.effort}}
}

func (model *delegationSelectionModel) ConversationModelDefaultReasoningEffort() string {
	return model.effort
}

func (model *delegationSelectionModel) ConversationModelMaxOutputTokens() int { return model.maxOut }

func (*delegationSelectionModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *delegationSelectionModel) StreamConversationStep(_ context.Context, _ agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.calls++
	call := model.calls
	model.mu.Unlock()
	if call != 1 {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected delegation selection model call %d", call)
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "source ready for delegated review"}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	return agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "source ready for delegated review"}, FinishReason: "stop", Model: model.identity.Model,
		Usage: map[string]any{"input_tokens": 24, "output_tokens": 6, "cost_micros": 10},
	}, nil
}

var _ Adapter = (*DelegationSelectionAdapter)(nil)
