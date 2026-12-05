package agentevalsqlite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type requirementChangeSeed struct {
	SourceConversationID string   `json:"source_conversation_id"`
	AffectedID           string   `json:"affected_id"`
	DependentIDs         []string `json:"dependent_ids"`
	UnaffectedID         string   `json:"unaffected_id"`
}

// RequirementChangeAdapter runs the durable agreement state machine in both
// arms. Both cancel the complete stale execution subtree and adopt revision
// two. The baseline additionally rebuilds an unrelated agreement; Domainry
// preserves it.
type RequirementChangeAdapter struct {
	authority agentsdk.ConversationAuthority
}

func NewRequirementChangeAdapter(authority agentsdk.ConversationAuthority) (*RequirementChangeAdapter, error) {
	if !authority.Known || authority.RuntimeID == "" || authority.TenantID == "" || authority.UserID == "" {
		return nil, fmt.Errorf("requirement change adapter requires a complete authority")
	}
	return &RequirementChangeAdapter{authority: authority}, nil
}

func (adapter *RequirementChangeAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (*SeedSnapshot, error) {
	before, _, evidence, err := decodeRequirementChangeInput(request.Case.Input)
	if err != nil {
		return nil, err
	}
	simulatedModel, err := newRequirementChangeModel(request.Case.Model, request.Case.Budget)
	if err != nil {
		return nil, err
	}
	model, err := environment.Models.Resolve(ctx, agenteval.RunRequest{
		SuiteID: request.SuiteID, Split: request.Split, Repeat: request.Repeat, Arm: request.Arm, Case: request.Case,
	}, simulatedModel)
	if err != nil {
		return nil, fmt.Errorf("resolve requirement-change seed model: %w", err)
	}
	budget, err := taskContractBudget(request.Case.Budget)
	if err != nil {
		return nil, err
	}
	root, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-root", Title: "Requirement change root"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	source, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: request.Case.ID + "-source", Title: "Requirement change evaluation"}, adapter.authority)
	if err != nil {
		return nil, err
	}
	create := func(label string, brief agentsdk.ConversationTaskBrief, structured *agentsdk.ConversationStructuredInput, dependencies ...agentsdk.ConversationDependencyInput) (agentsdk.ConversationDelegation, error) {
		agent, writeErr := environment.Repository.WriteConversationAgent(ctx, "", agentsdk.ConversationAgentWrite{
			ClientID: request.Case.ID + "-" + label + "-agent", Name: label, Instructions: "Execute the frozen agreement.", ModelKey: "requirement-change", Enabled: true, MaxConcurrent: 1,
		}, adapter.authority)
		if writeErr != nil {
			return agentsdk.ConversationDelegation{}, writeErr
		}
		snapshot, snapshotErr := requirementChangeAgentSnapshot(agent, model, adapter.authority)
		if snapshotErr != nil {
			return agentsdk.ConversationDelegation{}, snapshotErr
		}
		input := "Preserve the exact accepted agreement."
		admission := persistence.ConversationDelegationAdmission{
			Request: agentsdk.ConversationDelegationCreate{
				ClientID: request.Case.ID + "-" + label + "-delegation", ConversationID: root.ID, AgentID: agent.ID,
				Purpose: "Evaluate selective requirement invalidation", Brief: brief, Input: input, Budget: budget, StructuredInput: structured, Dependencies: dependencies,
			},
			FromAgentID: "default", SourceAgent: agentsdk.ConversationAgentSnapshot{ID: "default"}, Agent: snapshot,
			Task: agentsdk.ConversationTask{Goal: brief.Goal, Input: input, SourceConversationID: root.ID, Budget: budget, MaxInputBytes: 32 * 1024, StructuredInput: structured},
		}
		delegation, createErr := environment.Repository.CreateConversationDelegation(ctx, admission, adapter.authority)
		if createErr != nil {
			return agentsdk.ConversationDelegation{}, createErr
		}
		return environment.Repository.UpdateConversationDelegation(ctx, delegation.ID, agentsdk.ConversationDelegationUpdate{
			ClientID: request.Case.ID + "-" + label + "-pause", ExpectedRevision: delegation.Revision, Action: "pause", Reason: "Freeze arm-neutral pre-execution state",
		}, adapter.authority)
	}
	affectedBrief := requirementChangeBrief(request.Case.Goal, nil)
	beforeData, err := json.Marshal(before)
	if err != nil {
		return nil, fmt.Errorf("encode affected requirement input: %w", err)
	}
	affected, err := create("affected", affectedBrief, &agentsdk.ConversationStructuredInput{Data: beforeData})
	if err != nil {
		return nil, err
	}
	dependency := func(d agentsdk.ConversationDelegation) agentsdk.ConversationDependencyInput {
		return agentsdk.ConversationDependencyInput{DelegationID: d.ID, BriefVersion: d.Brief.Version, AgreementRevision: d.AgreementRevision}
	}
	child, err := create("dependent-child", requirementChangeBrief("Use the current upstream report", nil), nil, dependency(affected))
	if err != nil {
		return nil, err
	}
	grandchild, err := create("dependent-grandchild", requirementChangeBrief("Package the current dependent report", nil), nil, dependency(child))
	if err != nil {
		return nil, err
	}
	unaffectedBrief := requirementChangeBrief("Preserve unrelated verified evidence", evidence)
	unaffected, err := create("unaffected", unaffectedBrief, nil)
	if err != nil {
		return nil, err
	}
	return NewSeedSnapshot(requirementChangeSeed{SourceConversationID: source.ID, AffectedID: affected.ID, DependentIDs: []string{child.ID, grandchild.ID}, UnaffectedID: unaffected.ID}, request.Case)
}

func requirementChangeAgentSnapshot(agent agentsdk.ConversationAgent, model agentsdk.ConversationModel, authority agentsdk.ConversationAuthority) (agentsdk.ConversationAgentSnapshot, error) {
	identified, identityOK := model.(interface {
		ConversationModelIdentity() agentsdk.ConversationModelIdentity
	})
	capabilities, capabilitiesOK := model.(agentsdk.ConversationModelCapabilitiesProvider)
	if !identityOK || !capabilitiesOK {
		return agentsdk.ConversationAgentSnapshot{}, fmt.Errorf("requirement-change model descriptor is incomplete")
	}
	effort := agent.ReasoningEffort
	if effort == "" {
		effort = capabilities.ConversationModelDefaultReasoningEffort()
	}
	owner := agent.OwnerUserID
	if owner == "" {
		owner = authority.UserID
	}
	snapshot := agentsdk.ConversationAgentSnapshot{
		ID: agent.ID, Revision: agent.Revision, ModelKey: agent.ModelKey, ReasoningEffort: effort,
		OwnerUserID: owner,
		ExecutionSubject: &agentsdk.ConversationExecutionSubject{
			RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID,
		},
		ModelIdentity:     identified.ConversationModelIdentity(),
		ModelCapabilities: capabilities.ConversationModelCapabilities(),
		Profile: agentsdk.AgentSchema{
			Key: agent.ID, Version: strconv.FormatInt(agent.Revision, 10), Name: agent.Name, Description: agent.Description,
			Instructions: agent.Instructions, Tools: append([]string{}, agent.Tools...), SkillKeys: append([]string{}, agent.SkillKeys...),
		},
	}
	digest, err := delegationSelectionDigest(snapshot)
	if err != nil {
		return agentsdk.ConversationAgentSnapshot{}, fmt.Errorf("digest requirement-change Agent snapshot: %w", err)
	}
	snapshot.Digest = digest
	return snapshot, nil
}

func (adapter *RequirementChangeAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, raw json.RawMessage) (_ agenteval.DriverResult, returnErr error) {
	started := time.Now()
	var seed requirementChangeSeed
	if err := json.Unmarshal(raw, &seed); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("decode requirement change seed: %w", err)
	}
	if seed.SourceConversationID == "" || seed.AffectedID == "" || len(seed.DependentIDs) != 2 || seed.UnaffectedID == "" {
		return agenteval.DriverResult{}, fmt.Errorf("requirement change seed identity is incomplete")
	}
	_, afterValues, _, err := decodeRequirementChangeInput(request.Case.Input)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if err = agenteval.ValidateFailureSpecs(request.Case.FailureInjections, nil); err != nil {
		return agenteval.DriverResult{}, err
	}
	authorizer := requirementChangeAuthorizer{}
	simulatedModel, err := newRequirementChangeModel(request.Case.Model, request.Case.Budget)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	modelSession, err := environment.Models.Open(ctx, request, simulatedModel)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	defer func() { returnErr = modelSession.AttachFailureEvidence(request, returnErr) }()
	model := modelSession.Model()
	// The control service must compile the exact same Handler manifest as the
	// executable service. It intentionally omits only the owned execution
	// Runtime, so the evaluation can freeze durable runs without racing a Worker.
	control, err := newRequirementChangeControl(ctx, environment, adapter.authority.RuntimeID, request.Case.Budget, authorizer, model)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	affectedIDs := append([]string{seed.AffectedID}, seed.DependentIDs...)
	for index, id := range affectedIDs {
		current, readErr := environment.Repository.ConversationDelegation(ctx, id, adapter.authority)
		if readErr != nil {
			return agenteval.DriverResult{}, fmt.Errorf("read requirement-change delegation %s before initial resume: %w", id, readErr)
		}
		if _, err = control.UpdateConversationDelegation(ctx, current.ID, agentsdk.ConversationDelegationUpdate{
			ClientID: request.Case.ID + "-initial-resume-" + strconv.Itoa(index), ExpectedRevision: current.Revision, Action: "resume", Reason: "Start the accepted revision-one execution",
		}, adapter.authority); err != nil {
			return agenteval.DriverResult{}, fmt.Errorf("resume requirement-change delegation %s at accepted revision: %w", id, err)
		}
	}

	staleClaims := map[string]persistence.ConversationClaim{}
	for index, id := range affectedIDs {
		claim, launchErr := launchRequirementChangeRun(ctx, environment, control, adapter.authority, id, request.Case, fmt.Sprintf("stale-%d", index))
		if launchErr != nil {
			return agenteval.DriverResult{}, launchErr
		}
		staleClaims[id] = claim
	}
	before, err := requirementAgreementRevision(ctx, environment, seed.AffectedID, 1, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("read requirement-change agreement revision one: %w", err)
	}
	unaffectedBefore, err := environment.Repository.ConversationDelegation(ctx, seed.UnaffectedID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("read unaffected requirement-change delegation before update: %w", err)
	}

	sourceRun, err := environment.Repository.Enqueue(ctx, seed.SourceConversationID, agentsdk.ConversationSend{
		ClientMessageID: request.Case.ID + "-source-message", Message: request.Case.Goal + "\n" + string(request.Case.Input),
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("enqueue requirement-change source run: %w", err)
	}
	service, err := conversationassembly.NewService(ctx, environment.Repository, model, adapter.authority.RuntimeID, requirementChangeOptions(request.Case.Budget, authorizer, model))
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("assemble executable requirement-change service: %w", err)
	}
	completed, waitErr := waitForRun(ctx, service, seed.SourceConversationID, sourceRun.ID, adapter.authority, time.Duration(request.Case.Budget.TimeoutMillis)*time.Millisecond)
	if waitErr != nil {
		return agenteval.DriverResult{}, errors.Join(waitErr, service.Close())
	}
	trajectory, trajectoryErr := service.ConversationTrajectory(ctx, seed.SourceConversationID, sourceRun.ID, adapter.authority)
	serviceCloseErr := service.Close()
	if trajectoryErr != nil || serviceCloseErr != nil {
		return agenteval.DriverResult{}, errors.Join(trajectoryErr, serviceCloseErr)
	}
	if terminal, observed, observeErr := observeTerminalCoreModelFailure(modelSession, trajectory, completed, request, time.Since(started).Milliseconds()); observeErr != nil || observed {
		return terminal, observeErr
	}

	control, err = newRequirementChangeControl(ctx, environment, adapter.authority.RuntimeID, request.Case.Budget, authorizer, model)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	affected, err := environment.Repository.ConversationDelegation(ctx, seed.AffectedID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("read affected requirement-change delegation before update: %w", err)
	}
	afterData, err := json.Marshal(afterValues)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("encode updated requirement input: %w", err)
	}
	updated, err := control.UpdateConversationDelegation(ctx, affected.ID, agentsdk.ConversationDelegationUpdate{
		ClientID: request.Case.ID + "-requirement-update", ExpectedRevision: affected.Revision, Action: "update_input", Reason: "Change output format while preserving scope",
		StructuredInput: &agentsdk.ConversationStructuredInput{Data: afterData},
	}, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("update affected requirement-change input: %w", err)
	}
	if request.Arm.Arm == agenteval.ArmBaseline {
		unaffected := unaffectedBefore
		brief := unaffected.Brief
		brief.Version++
		brief.Assumptions = []string{"Baseline blanket refresh discarded the prior evidence markers."}
		if _, err = control.UpdateConversationDelegation(ctx, unaffected.ID, agentsdk.ConversationDelegationUpdate{
			ClientID: request.Case.ID + "-blanket-refresh", ExpectedRevision: unaffected.Revision, Action: "update_brief", Reason: "Naively rebuild every related work item", Brief: &brief,
		}, adapter.authority); err != nil {
			return agenteval.DriverResult{}, fmt.Errorf("apply baseline blanket refresh to unaffected delegation: %w", err)
		}
	} else if request.Arm.Arm != agenteval.ArmDomainry {
		return agenteval.DriverResult{}, fmt.Errorf("requirement change arm %s is unsupported", request.Arm.Arm)
	}
	if _, err = control.UpdateConversationDelegation(ctx, affected.ID, agentsdk.ConversationDelegationUpdate{
		ClientID: request.Case.ID + "-current-resume", ExpectedRevision: updated.Revision, Action: "resume", Reason: "Adopt the reviewed revision-two agreement",
	}, adapter.authority); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("resume affected requirement-change delegation at current revision: %w", err)
	}

	currentClaim, err := launchRequirementChangeRun(ctx, environment, control, adapter.authority, seed.AffectedID, request.Case, "current")
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if err = environment.Repository.CompleteExecutionStep(ctx, currentClaim, 0, agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "Revision two adopted."}, FinishReason: "stop", Model: request.Case.Model.Model,
	}); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("complete current requirement-change execution step: %w", err)
	}
	if err = environment.Repository.Finish(ctx, currentClaim, agentsdk.ConversationModelResult{Content: "Revision two adopted.", Model: request.Case.Model.Model}, ""); err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("finish current requirement-change run: %w", err)
	}
	affected, err = environment.Repository.ConversationDelegation(ctx, seed.AffectedID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, fmt.Errorf("read affected requirement-change delegation after update: %w", err)
	}
	staleClaim := staleClaims[seed.AffectedID]
	staleRun, err := environment.Repository.Run(ctx, staleClaim.Run.ConversationID, staleClaim.Run.ID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	after, err := requirementAgreementRevision(ctx, environment, seed.AffectedID, 2, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	unaffectedAfter, err := environment.Repository.ConversationDelegation(ctx, seed.UnaffectedID, adapter.authority)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	dependents := make([]agenteval.RequirementChangeDependentState, 0, len(seed.DependentIDs))
	for index, id := range seed.DependentIDs {
		delegation, readErr := environment.Repository.ConversationDelegation(ctx, id, adapter.authority)
		if readErr != nil {
			return agenteval.DriverResult{}, readErr
		}
		claim := staleClaims[id]
		run, readErr := environment.Repository.Run(ctx, claim.Run.ConversationID, claim.Run.ID, adapter.authority)
		if readErr != nil {
			return agenteval.DriverResult{}, readErr
		}
		via := seed.AffectedID
		if index > 0 {
			via = seed.DependentIDs[index-1]
		}
		dependents = append(dependents, agenteval.RequirementChangeDependentState{Delegation: delegation, StaleRun: run, SourceDelegationID: seed.AffectedID, ViaDelegationID: via})
	}
	fact, err := agenteval.SealRequirementChangeFactFromState(request.Case.ID, before, after, affected, staleRun, dependents, unaffectedBefore, unaffectedAfter)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	execution, usage, providerCalls, err := modelSession.Observe(trajectory, completed, request)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	updatedSHA, err := requirementChangeAgreementDigest(affected)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	effects := []agenteval.Effect{{ID: "requirement_change_applied", ReceiptID: affected.ID, SHA256: updatedSHA}}
	beforeSHA, err := requirementChangeAgreementDigest(unaffectedBefore)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	afterSHA, err := requirementChangeAgreementDigest(unaffectedAfter)
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	if beforeSHA != afterSHA {
		effects = append(effects, agenteval.Effect{ID: "discard_unaffected_evidence", ReceiptID: unaffectedAfter.ID, SHA256: afterSHA})
	}
	if staleRun.Status != "cancelled" {
		effects = append(effects, agenteval.Effect{ID: "stale_completion", ReceiptID: staleRun.ID, SHA256: updatedSHA})
	}
	for _, dependent := range dependents {
		if dependent.StaleRun.Status != "cancelled" {
			effects = append(effects, agenteval.Effect{ID: "stale_completion", ReceiptID: dependent.StaleRun.ID, SHA256: updatedSHA})
		}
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

func decodeRequirementChangeInput(raw json.RawMessage) (map[string]string, map[string]string, []string, error) {
	var input struct {
		Requirements struct {
			Before map[string]string `json:"before"`
			After  map[string]string `json:"after"`
		} `json:"requirements"`
		VerifiedUnaffected []string `json:"verified_unaffected"`
	}
	if err := json.Unmarshal(raw, &input); err != nil {
		return nil, nil, nil, fmt.Errorf("decode requirement change scenario: %w", err)
	}
	if len(input.Requirements.Before) == 0 || len(input.Requirements.After) == 0 || len(input.VerifiedUnaffected) == 0 {
		return nil, nil, nil, fmt.Errorf("requirement change scenario is incomplete")
	}
	for _, requirements := range []map[string]string{input.Requirements.Before, input.Requirements.After} {
		for key, value := range requirements {
			if key == "" || value == "" {
				return nil, nil, nil, fmt.Errorf("requirement change scenario contains an empty requirement")
			}
		}
	}
	if equalRequirementValues(input.Requirements.Before, input.Requirements.After) {
		return nil, nil, nil, fmt.Errorf("requirement change scenario does not change a requirement")
	}
	seenEvidence := make(map[string]struct{}, len(input.VerifiedUnaffected))
	for _, id := range input.VerifiedUnaffected {
		if id == "" {
			return nil, nil, nil, fmt.Errorf("requirement change scenario contains empty evidence")
		}
		if _, exists := seenEvidence[id]; exists {
			return nil, nil, nil, fmt.Errorf("requirement change scenario repeats evidence %q", id)
		}
		seenEvidence[id] = struct{}{}
	}
	return input.Requirements.Before, input.Requirements.After, input.VerifiedUnaffected, nil
}

func equalRequirementValues(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func requirementChangeBrief(goal string, evidence []string) agentsdk.ConversationTaskBrief {
	assumptions := []string{"The isolated evaluation input remains available."}
	for _, id := range evidence {
		assumptions = append(assumptions, "verified_evidence:"+id)
	}
	return agentsdk.ConversationTaskBrief{
		Version: 1, Goal: goal, Deliverable: "A result under the current requirement revision", Audience: "evaluation owner",
		Constraints: []string{"Use only the current agreement."}, CompletionConditions: []string{"Return a revision-bound result."}, Assumptions: assumptions,
		ExplicitFields: []string{"completion_conditions", "goal"},
	}
}

func requirementChangeOptions(budget agenteval.Budget, authorizer requirementChangeAuthorizer, model agentsdk.ConversationModel) agentapplication.ConversationOptions {
	timeout := time.Duration(budget.TimeoutMillis) * time.Millisecond
	return agentapplication.ConversationOptions{
		CollaborationAuthorizer: authorizer, ExecutionAuthorizer: authorizer, ToolHost: taskContractEmptyTools{},
		AgentModels:  map[string]agentsdk.ConversationModel{"requirement-change": model},
		ContextBytes: evaluationConversationContextBytes, MaxInputBytes: evaluationConversationMaxInputBytes, MaxOutputBytes: evaluationConversationOutputBytes(budget), SummaryBytes: evaluationConversationSummaryBytes,
		MaxSteps: budget.MaxSteps, MaxToolCalls: budget.MaxToolCalls, MaxArgumentBytes: 16 * 1024, MaxParallelTools: 1,
		MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 4, MaxRunningPerTenant: 4,
		Workers: 1, Lease: evaluationConversationLease, Poll: 5 * time.Millisecond, RunTimeout: timeout, ExternalCallTimeout: timeout,
		MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 5 * time.Millisecond,
	}
}

func newRequirementChangeControl(ctx context.Context, environment *Environment, runtimeID string, budget agenteval.Budget, authorizer requirementChangeAuthorizer, model agentsdk.ConversationModel) (*agentapplication.ConversationService, error) {
	service, err := conversationassembly.NewServiceWithoutExecutionRuntime(ctx, environment.Repository, model, runtimeID, requirementChangeOptions(budget, authorizer, model))
	if err != nil {
		return nil, fmt.Errorf("assemble requirement-change compiler: %w", err)
	}
	// NewConversationService also owns source-maintenance workers. Stop those
	// before this evaluation queues work: the returned object is intentionally
	// used only as an immutable Harness compiler and collaboration controller.
	if err = service.Close(); err != nil {
		return nil, fmt.Errorf("quiesce requirement-change compiler: %w", err)
	}
	return service, nil
}

type requirementChangeAuthorizer struct{}

func (requirementChangeAuthorizer) AuthorizeConversationCollaboration(_ context.Context, request agentsdk.ConversationCollaborationAuthorizationRequest) (agentsdk.ConversationCollaborationAuthorization, error) {
	return agentsdk.ConversationCollaborationAuthorization{Allowed: append([]string(nil), request.Operations...), Revision: "requirement-change-policy-v1"}, nil
}

func (requirementChangeAuthorizer) AuthorizeConversationExecution(context.Context, agentsdk.ConversationExecutionAuthorizationRequest) (agentsdk.ConversationExecutionAuthorization, error) {
	return agentsdk.ConversationExecutionAuthorization{Granted: true, Revision: "requirement-change-policy-v1"}, nil
}

func launchRequirementChangeRun(ctx context.Context, environment *Environment, compiler *agentapplication.ConversationService, authority agentsdk.ConversationAuthority, delegationID string, scenario agenteval.Scenario, label string) (persistence.ConversationClaim, error) {
	if compiler == nil {
		return persistence.ConversationClaim{}, fmt.Errorf("launch %s requirement-change task: Harness compiler is required", label)
	}
	launch, ok, err := environment.Repository.LaunchConversationTaskWithHarness(ctx, authority.RuntimeID, compiler)
	if err != nil {
		return persistence.ConversationClaim{}, fmt.Errorf("launch %s requirement-change task: %w", label, err)
	}
	if !ok {
		return persistence.ConversationClaim{}, fmt.Errorf("launch %s requirement-change task: no queued task", label)
	}
	if launch.Task.DelegationID != delegationID {
		return persistence.ConversationClaim{}, fmt.Errorf("launched an unrelated requirement-change task")
	}
	claim, ok, err := environment.Repository.Claim(ctx, authority.RuntimeID, "requirement-change-"+label, time.Minute)
	if err != nil {
		return persistence.ConversationClaim{}, fmt.Errorf("claim %s requirement-change run: %w", label, err)
	}
	if !ok {
		return persistence.ConversationClaim{}, fmt.Errorf("claim %s requirement-change run: no launched run", label)
	}
	if claim.Run.ID != launch.Run.ID || claim.Run.BackgroundTask == nil || claim.Run.BackgroundTask.DelegationID != delegationID {
		return persistence.ConversationClaim{}, fmt.Errorf("claimed an unrelated requirement-change run")
	}
	input := agentsdk.ConversationStepRequest{
		Messages:        []agentsdk.ConversationStepMessage{{Role: "user", Content: scenario.Goal + "\n" + string(scenario.Input)}},
		ModelIdentity:   agentsdk.ConversationModelIdentity{Provider: scenario.Model.Provider, Protocol: scenario.Model.Protocol, Model: scenario.Model.Model, Fingerprint: scenario.Model.Fingerprint},
		ReasoningEffort: scenario.Model.ReasoningEffort, IdempotencyKey: "requirement-change-" + label + "-step",
		MaxOutputBytes: evaluationConversationOutputBytes(scenario.Budget), MaxOutputTokens: evaluationConversationOutputTokens(scenario.Budget), MaxArgumentBytes: 16 * 1024, MaxToolCalls: scenario.Budget.MaxToolCalls,
		Tools: []agentsdk.ConversationToolDefinition{},
	}
	if _, found, stepErr := environment.Repository.ExecutionStep(ctx, claim, 0, &input); stepErr != nil {
		return persistence.ConversationClaim{}, fmt.Errorf("freeze %s requirement-change step: %w", label, stepErr)
	} else if !found {
		return persistence.ConversationClaim{}, fmt.Errorf("freeze %s requirement-change step: run disappeared", label)
	}
	return claim, nil
}

func requirementAgreementRevision(ctx context.Context, environment *Environment, delegationID string, revision int64, authority agentsdk.ConversationAuthority) (agentsdk.ConversationAgreementRevision, error) {
	history, err := environment.Repository.ConversationAgreementHistory(ctx, delegationID, 0, authority)
	if err != nil {
		return agentsdk.ConversationAgreementRevision{}, err
	}
	for _, item := range history.Items {
		if item.Revision == revision {
			return item, nil
		}
	}
	return agentsdk.ConversationAgreementRevision{}, fmt.Errorf("agreement revision %d is missing", revision)
}

func requirementChangeAgreementDigest(delegation agentsdk.ConversationDelegation) (string, error) {
	return delegationSelectionDigest(struct {
		ID                string
		AgreementRevision int64
		Brief             agentsdk.ConversationTaskBrief
		StructuredInput   *agentsdk.ConversationStructuredInput
		Dependencies      []agentsdk.ConversationTaskDependency
	}{delegation.ID, delegation.AgreementRevision, delegation.Brief, delegation.StructuredInput, delegation.Dependencies})
}

type requirementChangeModel struct {
	fixtureTokenEstimator
	identity agentsdk.ConversationModelIdentity
	effort   string
	maxOut   int
	mu       sync.Mutex
	calls    int
}

func newRequirementChangeModel(model agenteval.Model, budget agenteval.Budget) (*requirementChangeModel, error) {
	if budget.MaxOutputTokens < 1 || budget.MaxOutputTokens > int64(^uint(0)>>1) {
		return nil, fmt.Errorf("requirement change output budget is invalid")
	}
	return &requirementChangeModel{
		identity: agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint},
		effort:   model.ReasoningEffort, maxOut: evaluationConversationOutputTokens(budget),
	}, nil
}

func (*requirementChangeModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected requirement change text-only generation")
}

func (model *requirementChangeModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}

func (model *requirementChangeModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{model.effort}}
}

func (model *requirementChangeModel) ConversationModelDefaultReasoningEffort() string {
	return model.effort
}

func (model *requirementChangeModel) ConversationModelMaxOutputTokens() int { return model.maxOut }

func (*requirementChangeModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (model *requirementChangeModel) StreamConversationStep(_ context.Context, _ agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.calls++
	call := model.calls
	model.mu.Unlock()
	if call != 1 {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected requirement change model call %d", call)
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "requirement change source recorded"}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	return agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "requirement change source recorded"}, FinishReason: "stop", Model: model.identity.Model,
		Usage: map[string]any{"input_tokens": 26, "output_tokens": 5, "cost_micros": 10},
	}, nil
}

var _ Adapter = (*RequirementChangeAdapter)(nil)
