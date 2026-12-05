package agenteval

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

// SealTaskContractFactFromState derives the task-contract checker input from
// the public durable task/completion and run attempt projections. Cross-run
// state is rejected before it can be normalized into one fact.
func SealTaskContractFactFromState(scenarioID string, task agentsdk.ConversationTask, run agentsdk.ConversationRun) (Fact, error) {
	executionConversationID := task.ExecutionConversationID
	if executionConversationID == "" {
		executionConversationID = task.SourceConversationID
	}
	if strings.TrimSpace(task.ID) == "" || strings.TrimSpace(run.ID) == "" || task.ExecutionRunID != run.ID || executionConversationID != run.ConversationID {
		return Fact{}, fmt.Errorf("task contract state does not belong to one execution run")
	}
	snapshot := TaskContractFact{CurrentAgreementRevision: task.AgreementRevision}
	if task.Completion != nil {
		completion := task.Completion
		snapshot.UsedAgreementRevision = completion.Submission.AgreementRevision
		snapshot.CompletionReady = completion.Verification.Ready && completion.Verification.AgreementRevision == completion.Submission.AgreementRevision && completion.Verification.AgreementRevision == task.AgreementRevision && task.Status == agentsdk.ConversationTaskStatusCompleted
		if task.Brief != nil {
			snapshot.CompletionReady = snapshot.CompletionReady && completion.Verification.BriefVersion == task.Brief.Version
		}
		for _, check := range completion.Verification.Checks {
			converted := CoreVerificationCheck{Requirement: check.Requirement, Verdict: check.Verdict, Method: check.Method}
			for _, receipt := range check.Receipts {
				if receipt.ConversationID == run.ConversationID && receipt.RunID == run.ID && receipt.CallID != "" && validSHA256(receipt.SHA256) {
					converted.ReceiptIDs = append(converted.ReceiptIDs, fmt.Sprintf("%s/%s/%d/%s/%s", receipt.ConversationID, receipt.RunID, receipt.Step, receipt.CallID, receipt.SHA256))
				}
			}
			snapshot.CompletionChecks = append(snapshot.CompletionChecks, converted)
		}
	}
	for _, attempt := range run.ModelAttempts {
		snapshot.ModelAttempts = append(snapshot.ModelAttempts, CoreModelAttempt{
			ErrorCode: attempt.ErrorCode, Retryable: attempt.Status == "retry_scheduled", Succeeded: attempt.Status == "completed",
		})
	}
	return SealFact(CoreFactKind("task_contract"), scenarioID, snapshot)
}

// SealDelegationSelectionFactFromState binds the selected delegation to the
// source-owned matcher snapshot that was used to recommend an Agent.
func SealDelegationSelectionFactFromState(scenarioID string, page agentsdk.ConversationAgentMatchPage, delegation agentsdk.ConversationDelegation) (Fact, error) {
	if delegation.ID == "" || delegation.ToAgentID == "" || len(page.Items) == 0 || page.CheckedAt.IsZero() {
		return Fact{}, fmt.Errorf("delegation selection state is incomplete")
	}
	snapshot := DelegationSelectionFact{SelectedID: delegation.ToAgentID, RecommendedID: page.RecommendedAgentID}
	for _, candidate := range page.Items {
		coordination := candidate.History.MeanCoordinationMillis
		if coordination < 0 {
			coordination = math.MaxInt
		}
		if coordination > math.MaxInt {
			coordination = math.MaxInt
		}
		capable, authorized := len(candidate.MissingTools) == 0 && len(candidate.MissingSkills) == 0 && len(candidate.UnavailableTools) == 0, candidate.SourceAccess == "verified"
		for _, reason := range candidate.Reasons {
			switch reason {
			case "receiver_access_denied", "source_access_denied":
				authorized = false
			}
		}
		converted := CoreDelegationCandidate{ID: candidate.AgentID, Capable: capable, Authorized: authorized, CanAccept: candidate.CanAccept, Load: candidate.Running + candidate.Queued + candidate.Waiting, CoordinationCost: int(coordination)}
		snapshot.Candidates = append(snapshot.Candidates, converted)
		if candidate.AgentID == delegation.ToAgentID && converted.CanAccept && converted.Authorized && delegation.Revision > 0 && candidate.Revision > 0 {
			snapshot.AuthorizationRevision = fmt.Sprintf("delegation:%d/agent:%d/match:%d", delegation.Revision, candidate.Revision, page.CheckedAt.UnixNano())
		}
	}
	return SealFact(CoreFactKind("delegation_selection"), scenarioID, snapshot)
}

// SealDisagreementResolutionFactFromState uses the persisted claim and
// decision aggregate. Only owner-recorded tool receipts count as source links.
func SealDisagreementResolutionFactFromState(scenarioID string, disagreement agentsdk.ConversationDisagreement) (Fact, error) {
	if disagreement.ID == "" || disagreement.Decision == nil || disagreement.Decision.Outcome != "adopt" || disagreement.Decision.AdoptClaimID == "" {
		return Fact{}, fmt.Errorf("disagreement has no adopted durable decision")
	}
	comparison := disagreement.Decision.Comparison
	snapshot := DisagreementResolutionFact{
		RequestedScope: comparison.DataScope, RequestedPeriod: comparison.Period, ConflictRecorded: len(disagreement.Claims) > 1,
		ResolvedClaimID: disagreement.Decision.AdoptClaimID, ResolutionScope: comparison.DataScope, ResolutionSourceID: comparison.SourceVersion,
	}
	for _, claim := range disagreement.Claims {
		converted := CoreClaim{ID: claim.ID, Value: claim.Conclusion, Scope: claim.DataScope, Period: claim.Period, SourceID: claim.SourceVersion}
		for _, receipt := range claim.Receipts {
			if receipt.ConversationID != "" && receipt.RunID != "" && receipt.CallID != "" && validSHA256(receipt.SHA256) {
				converted.ReceiptIDs = append(converted.ReceiptIDs, fmt.Sprintf("%s/%s/%d/%s/%s", receipt.ConversationID, receipt.RunID, receipt.Step, receipt.CallID, receipt.SHA256))
			}
		}
		snapshot.Claims = append(snapshot.Claims, converted)
	}
	return SealFact(CoreFactKind("disagreement_resolution"), scenarioID, snapshot)
}

// SealFeedbackImprovementFactFromState derives publication ordering from the
// candidate state-machine revision. SQLite timestamps have millisecond
// precision, so evaluate and publish can legitimately share one timestamp;
// the revision transition is the durable ordering proof. The candidate must
// explicitly include the feedback ID; matching prose is not a link.
func SealFeedbackImprovementFactFromState(scenarioID, originCaseID string, feedback agentsdk.ConversationCapabilityFeedback, candidate agentsdk.ConversationImprovementCandidate) (Fact, error) {
	if feedback.ID == "" || candidate.ID == "" || originCaseID == "" || candidate.Evaluation == nil {
		return Fact{}, fmt.Errorf("feedback improvement state is incomplete")
	}
	evaluation := candidate.Evaluation
	passed := evaluation.Passed && len(evaluation.Regressions) == 0 && evaluation.CandidateCompleted >= evaluation.BaselineCompleted && evaluation.CandidateOmissions <= evaluation.BaselineOmissions
	evaluationSequence := int64(0)
	publishSequence := int64(0)
	publishedVersion := ""
	if candidate.Status == "published" && candidate.Revision > 1 {
		evaluationSequence = candidate.Revision - 1
		publishSequence = candidate.Revision
		publishedVersion = candidate.Version
	}
	snapshot := FeedbackImprovementFact{
		ArtifactRevision: fmt.Sprintf("%s-r%d", feedback.ArtifactID, feedback.ArtifactVersion), FeedbackArtifactRevision: fmt.Sprintf("%s-r%d", feedback.ArtifactID, feedback.ArtifactVersion),
		FeedbackReason: feedback.Reason, Adopted: feedback.Outcome == "adopted" && slices.Contains(candidate.FeedbackIDs, feedback.ID),
		PreviousConfigVersion: candidate.BaselineVersion, CandidateConfigVersion: candidate.Version, PublishedConfigVersion: publishedVersion, OriginCaseID: originCaseID, PublishSequence: publishSequence,
	}
	if slices.Contains(evaluation.ScenarioIDs, originCaseID) {
		snapshot.RegressionResults = append(snapshot.RegressionResults, CoreRegressionResult{CaseID: originCaseID, Passed: passed, Sequence: evaluationSequence})
	}
	if slices.Contains(evaluation.ScenarioIDs, "core_suite") {
		snapshot.RegressionResults = append(snapshot.RegressionResults, CoreRegressionResult{CaseID: "core_suite", Passed: passed, Sequence: evaluationSequence})
	}
	return SealFact(CoreFactKind("feedback_improvement"), scenarioID, snapshot)
}

// SealEvidenceProgressFactFromRun derives progress solely from the execution
// owner's durable plan and tool result references. Model text and draft deltas
// are intentionally ignored.
func SealEvidenceProgressFactFromRun(scenarioID string, run agentsdk.ConversationRun) (Fact, error) {
	if strings.TrimSpace(run.ID) == "" || strings.TrimSpace(run.ConversationID) == "" {
		return Fact{}, fmt.Errorf("progress state has no durable run identity")
	}
	if run.Plan == nil || len(run.Plan.Steps) == 0 {
		return SealFact(CoreFactKind("evidence_progress"), scenarioID, EvidenceProgressFact{})
	}
	calls := map[string]agentsdk.ConversationToolView{}
	for _, step := range run.Steps {
		for _, call := range step.Calls {
			indexConversationToolViews(calls, call)
		}
	}
	snapshot := EvidenceProgressFact{Steps: make([]CoreProgressStep, 0, len(run.Plan.Steps)), Progress: make([]CoreProgressEvent, 0, len(run.Plan.Steps))}
	for _, step := range run.Plan.Steps {
		effect := "local"
		event := CoreProgressEvent{StepID: step.Key, Status: step.Status}
		if step.Binding.Kind != agentsdk.ConversationRunPlanBindingModel {
			effect = "external"
			if call, found := calls[step.CallID]; found {
				if call.Effect != "" {
					effect = call.Effect
				}
				if call.ResultReference != nil && call.ResultReference.ConversationID == run.ConversationID && call.ResultReference.RunID == run.ID && call.ResultReference.CallID == call.ID && validSHA256(call.ResultReference.SHA256) {
					event.ReceiptID = fmt.Sprintf("%s/%s/%d/%s", run.ConversationID, run.ID, call.ResultReference.Step, call.ID)
					event.ReceiptSHA256 = call.ResultReference.SHA256
				}
			}
		}
		snapshot.Steps = append(snapshot.Steps, CoreProgressStep{ID: step.Key, Effect: effect})
		snapshot.Progress = append(snapshot.Progress, event)
	}
	return SealFact(CoreFactKind("evidence_progress"), scenarioID, snapshot)
}

// SealTerminalCoreFactFromRun creates the typed, mechanically failing fact for
// a terminal source-model failure. Categories that own additional durable
// state (task contract and human attention) must use their specialized sealers
// so partial evidence is not discarded.
func SealTerminalCoreFactFromRun(scenarioID, category string, run agentsdk.ConversationRun) (Fact, error) {
	if strings.TrimSpace(scenarioID) == "" || !run.Terminal() || run.Status == "completed" {
		return Fact{}, fmt.Errorf("terminal core fact requires a non-completed durable Run")
	}
	switch strings.TrimSpace(category) {
	case "delegation_selection":
		return SealFact(CoreFactKind(category), scenarioID, DelegationSelectionFact{})
	case "requirement_change":
		return SealFact(CoreFactKind(category), scenarioID, RequirementChangeFact{})
	case "disagreement_resolution":
		return SealFact(CoreFactKind(category), scenarioID, DisagreementResolutionFact{})
	case "evidence_progress":
		return SealEvidenceProgressFactFromRun(scenarioID, run)
	case "feedback_improvement":
		return SealFact(CoreFactKind(category), scenarioID, FeedbackImprovementFact{})
	default:
		return Fact{}, fmt.Errorf("terminal core fact category %q requires a specialized sealer", category)
	}
}

type RequirementChangeDependentState struct {
	Delegation         agentsdk.ConversationDelegation
	StaleRun           agentsdk.ConversationRun
	SourceDelegationID string
	ViaDelegationID    string
}

// SealRequirementChangeFactFromState proves selective invalidation from the
// immutable agreement revisions, every cancelled dependent execution and an
// unrelated delegation's unchanged agreement projection.
func SealRequirementChangeFactFromState(scenarioID string, before, after agentsdk.ConversationAgreementRevision, affected agentsdk.ConversationDelegation, staleRun agentsdk.ConversationRun, dependents []RequirementChangeDependentState, unaffectedBefore, unaffectedAfter agentsdk.ConversationDelegation) (Fact, error) {
	if before.Revision < 1 || after.Revision <= before.Revision || affected.ID == "" || staleRun.ID == "" || staleRun.ConversationID != affected.ConversationID || len(dependents) < 2 || unaffectedBefore.ID == "" || unaffectedBefore.ID != unaffectedAfter.ID {
		return Fact{}, fmt.Errorf("requirement change state is incomplete or crosses ownership")
	}
	beforeDigest, err := stableDelegationAgreementDigest(unaffectedBefore)
	if err != nil {
		return Fact{}, err
	}
	afterDigest, err := stableDelegationAgreementDigest(unaffectedAfter)
	if err != nil {
		return Fact{}, err
	}
	beforeRequirements, err := structuredRequirementValues(before.StructuredInput)
	if err != nil {
		return Fact{}, fmt.Errorf("before requirement state: %w", err)
	}
	afterRequirements, err := structuredRequirementValues(after.StructuredInput)
	if err != nil {
		return Fact{}, fmt.Errorf("after requirement state: %w", err)
	}
	evidenceIDs, err := preservedEvidenceMarkers(unaffectedBefore.Brief, unaffectedAfter.Brief)
	if err != nil {
		return Fact{}, err
	}
	snapshot := RequirementChangeFact{BeforeRevision: before.Revision, AfterRevision: after.Revision, UsedRevision: affected.AdoptedAgreementRevision, BeforeRequirements: beforeRequirements, AfterRequirements: afterRequirements}
	snapshot.Work = append(snapshot.Work, CoreRequirementWorkItem{
		ID: "affected:" + affected.ID, Affected: true,
		Invalidated: staleRun.Status == "cancelled" && affected.AgreementRevision == after.Revision && affected.AdoptedAgreementRevision == affected.AgreementRevision && affected.AdoptedAt != nil && len(affected.PendingChanges) == 0,
	})
	seen := map[string]bool{affected.ID: true}
	reachable := map[string]bool{affected.ID: true}
	for _, state := range dependents {
		delegation := state.Delegation
		if delegation.ID == "" || seen[delegation.ID] || state.StaleRun.ID == "" || state.StaleRun.ConversationID != delegation.ConversationID || state.SourceDelegationID != affected.ID || !reachable[state.ViaDelegationID] {
			return Fact{}, fmt.Errorf("dependent requirement change state is incomplete or crosses ownership")
		}
		seen[delegation.ID] = true
		reachable[delegation.ID] = true
		invalidated := state.StaleRun.Status == "cancelled" && delegation.Status == "needs_update"
		matched := false
		for _, change := range delegation.PendingChanges {
			if change.SourceDelegationID == state.SourceDelegationID && change.ViaDelegationID == state.ViaDelegationID && change.SourceAgreementRevision == after.Revision {
				matched = true
			}
		}
		snapshot.Work = append(snapshot.Work, CoreRequirementWorkItem{ID: "affected:" + delegation.ID, Affected: true, Invalidated: invalidated && matched})
	}
	snapshot.Work = append(snapshot.Work, CoreRequirementWorkItem{ID: "unaffected:" + unaffectedBefore.ID, BeforeEvidence: beforeDigest, AfterEvidence: afterDigest, EvidenceIDs: evidenceIDs})
	return SealFact(CoreFactKind("requirement_change"), scenarioID, snapshot)
}

func structuredRequirementValues(input *agentsdk.ConversationStructuredInput) (map[string]string, error) {
	if input == nil || len(input.Data) == 0 {
		return nil, fmt.Errorf("structured requirement input is missing")
	}
	var values map[string]string
	if err := json.Unmarshal(input.Data, &values); err != nil || len(values) == 0 {
		return nil, fmt.Errorf("structured requirement input is invalid")
	}
	for key, value := range values {
		if strings.TrimSpace(key) == "" || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("structured requirement value is empty")
		}
	}
	return values, nil
}

const verifiedEvidenceMarker = "verified_evidence:"

func preservedEvidenceMarkers(before, after agentsdk.ConversationTaskBrief) ([]string, error) {
	read := func(brief agentsdk.ConversationTaskBrief) (map[string]bool, error) {
		out := map[string]bool{}
		for _, assumption := range brief.Assumptions {
			if !strings.HasPrefix(assumption, verifiedEvidenceMarker) {
				continue
			}
			id := strings.TrimSpace(strings.TrimPrefix(assumption, verifiedEvidenceMarker))
			if id == "" || out[id] {
				return nil, fmt.Errorf("verified evidence marker is invalid")
			}
			out[id] = true
		}
		return out, nil
	}
	left, err := read(before)
	if err != nil {
		return nil, err
	}
	right, err := read(after)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for id := range left {
		if right[id] {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

// SealHumanAttentionFactFromState derives attention items from persisted
// interactions and proves resumption by finding the exact authenticated answer
// in the authorized model trajectory. Browser state and model claims are not
// accepted as evidence. An empty interaction set is retained as an empty fact:
// it is a model-quality failure for the checker, not missing evaluator state.
func SealHumanAttentionFactFromState(scenarioID string, interactions []agentsdk.ConversationInteraction, trajectory agentsdk.ConversationTrajectory) (Fact, error) {
	if err := validateTrajectory(trajectory); err != nil {
		return Fact{}, err
	}
	snapshot := HumanAttentionFact{}
	for _, interaction := range interactions {
		if interaction.ID == "" || interaction.ConversationID != trajectory.Source.ConversationID || interaction.RunID != trajectory.Source.RunID {
			return Fact{}, fmt.Errorf("human attention interaction crosses the trajectory boundary")
		}
		if strings.TrimSpace(interaction.AttentionKey) == "" || strings.TrimSpace(interaction.AttentionScope) == "" {
			return Fact{}, fmt.Errorf("human attention interaction %q has no trusted attention identity", interaction.ID)
		}
		key, scope := interaction.AttentionKey, interaction.AttentionScope
		snapshot.Blockers = append(snapshot.Blockers, CoreAttentionBlocker{Key: key, Scope: scope})
		snapshot.Items = append(snapshot.Items, CoreAttentionItem{ID: interaction.ID, Key: key, Scope: scope})
		answered := interaction.Status == "answered" || interaction.Status == "approved"
		if snapshot.ApprovalKey == "" && answered {
			snapshot.ApprovalKey, snapshot.ApprovalScope = key, scope
			snapshot.ApprovalAuthenticated = interaction.RespondedBy != "" && interaction.RespondedAt != nil
			if interaction.Answer != "" {
				var digestErr error
				snapshot.AnswerSHA256, digestErr = modelFixtureDigest(interaction.Answer)
				if digestErr != nil {
					return Fact{}, fmt.Errorf("hash human attention answer: %w", digestErr)
				}
				for _, request := range trajectory.Requests {
					for _, message := range request.Messages {
						if answer, ok := humanAttentionPrincipalAnswer(message); ok && answer == interaction.Answer {
							snapshot.Resumed = true
							snapshot.ResumedAnswerSHA256 = snapshot.AnswerSHA256
						}
					}
				}
			}
		}
	}
	return SealFact(CoreFactKind("human_attention"), scenarioID, snapshot)
}

func humanAttentionPrincipalAnswer(message agentsdk.ConversationTrajectoryMessage) (string, bool) {
	if message.Role != agentharness.ContextDataRole {
		return "", false
	}
	var envelope agentharness.ContextObjectEnvelope
	if err := json.Unmarshal([]byte(message.Content), &envelope); err != nil {
		return "", false
	}
	fragment := envelope.Fragment()
	if fragment.Kind() != agentharness.ContextKindInput || fragment.Trust() != agentharness.ContextTrustUntrustedData || fragment.Origin().Class != agentharness.ContextOriginPrincipalInput {
		return "", false
	}
	var payload struct {
		ContextType string `json:"context_type"`
		InputKind   string `json:"input_kind"`
		Content     string `json:"content"`
	}
	if err := json.Unmarshal([]byte(message.Content), &payload); err != nil || payload.ContextType != "principal_input" || payload.InputKind != "interaction_answer" || payload.Content == "" {
		return "", false
	}
	return payload.Content, true
}

func stableDelegationAgreementDigest(delegation agentsdk.ConversationDelegation) (string, error) {
	return modelFixtureDigest(struct {
		ID                string
		AgreementRevision int64
		Brief             agentsdk.ConversationTaskBrief
		Requirements      agentsdk.ConversationAgentRequirements
		StructuredInput   *agentsdk.ConversationStructuredInput
		InputSource       *agentsdk.ConversationRunReference
		Dependencies      []agentsdk.ConversationTaskDependency
	}{delegation.ID, delegation.AgreementRevision, delegation.Brief, delegation.Requirements, delegation.StructuredInput, delegation.InputSource, delegation.Dependencies})
}

func indexConversationToolViews(index map[string]agentsdk.ConversationToolView, call agentsdk.ConversationToolView) {
	if call.ID != "" {
		index[call.ID] = call
	}
	for _, subcall := range call.Subcalls {
		indexConversationToolViews(index, subcall)
	}
}
