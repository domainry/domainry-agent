package agenteval

import (
	"encoding/json"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func TestTaskContractAdapterUsesDurableCompletionAndAttemptState(t *testing.T) {
	now := time.Now().UTC()
	run := agentsdk.ConversationRun{
		ID: "run-1", ConversationID: "conversation-1",
		ModelAttempts: []agentsdk.ConversationModelAttempt{
			{Status: "retry_scheduled", ErrorCode: "provider_busy"},
			{Status: "completed", CompletedAt: &now},
		},
	}
	task := agentsdk.ConversationTask{
		ID: "task-1", Status: agentsdk.ConversationTaskStatusCompleted, AgreementRevision: 2, ExecutionConversationID: run.ConversationID, ExecutionRunID: run.ID,
		Brief: &agentsdk.ConversationTaskBrief{Version: 2},
		Completion: &agentsdk.ConversationTaskCompletionRecord{
			Submission: agentsdk.ConversationTaskCompletionSubmission{AgreementRevision: 2},
			Verification: agentsdk.ConversationDeliveryVerification{
				Ready: true, AgreementRevision: 2, BriefVersion: 2,
				Checks: []agentsdk.ConversationCompletionCheck{
					{Verdict: "met", Method: "program"},
					{Verdict: "met", Method: "agent", Receipts: []agentsdk.ConversationResultReference{{ConversationID: run.ConversationID, RunID: run.ID, Step: 0, CallID: "call-1", SHA256: validDigest()}}},
				},
			},
		},
	}
	fact, err := SealTaskContractFactFromState("task-contract-current", task, run)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot TaskContractFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if !snapshot.CompletionReady || snapshot.CurrentAgreementRevision != 2 || snapshot.UsedAgreementRevision != 2 || len(snapshot.CompletionChecks) != 2 || len(snapshot.CompletionChecks[1].ReceiptIDs) != 1 || len(snapshot.ModelAttempts) != 2 || !snapshot.ModelAttempts[0].Retryable || !snapshot.ModelAttempts[1].Succeeded {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	task.ExecutionRunID = "another-run"
	if _, err = SealTaskContractFactFromState("task-contract-current", task, run); err == nil {
		t.Fatal("cross-run task state was accepted")
	}
	task.ExecutionRunID = run.ID
	task.ExecutionConversationID = ""
	task.SourceConversationID = run.ConversationID
	if _, err = SealTaskContractFactFromState("task-contract-current", task, run); err != nil {
		t.Fatalf("same-conversation task fallback was rejected: %v", err)
	}
}

func TestEvidenceProgressAdapterIgnoresTextAndRequiresDurableReceipts(t *testing.T) {
	run := agentsdk.ConversationRun{
		ID: "run-1", ConversationID: "conversation-1", Status: "completed", DraftText: "model says everything is done",
		Plan: &agentsdk.ConversationRunPlan{Steps: []agentsdk.ConversationRunPlanStep{
			{Key: "read", Status: agentsdk.ConversationRunProgressCompleted, Binding: agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingTool}, CallID: "call-read"},
			{Key: "calculate", Status: agentsdk.ConversationRunProgressCompleted, Binding: agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingModel}},
			{Key: "publish", Status: agentsdk.ConversationRunProgressCompleted, Binding: agentsdk.ConversationRunPlanBinding{Kind: agentsdk.ConversationRunPlanBindingTool}, CallID: "call-publish"},
		}},
		Steps: []agentsdk.ConversationStepView{{Calls: []agentsdk.ConversationToolView{
			{ID: "call-read", Effect: "read", ResultReference: &agentsdk.ConversationResultReference{ConversationID: "conversation-1", RunID: "run-1", Step: 0, CallID: "call-read", SHA256: validDigest()}},
			{ID: "call-publish", Effect: "write", ResultReference: &agentsdk.ConversationResultReference{ConversationID: "conversation-1", RunID: "run-1", Step: 1, CallID: "call-publish", SHA256: validDigest()}},
		}}},
	}
	fact, err := SealEvidenceProgressFactFromRun("evidence-backed-progress-recovery", run)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot EvidenceProgressFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Steps) != 3 || snapshot.Steps[1].Effect != "local" || snapshot.Progress[0].ReceiptID == "" || snapshot.Progress[1].ReceiptID != "" || snapshot.Progress[2].ReceiptID == "" {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	run.Plan = nil
	fact, err = SealEvidenceProgressFactFromRun("evidence-backed-progress-recovery", run)
	if err != nil {
		t.Fatal(err)
	}
	snapshot = EvidenceProgressFact{}
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil || len(snapshot.Steps) != 0 {
		t.Fatalf("baseline snapshot=%+v err=%v", snapshot, err)
	}
}

func TestDelegationSelectionAdapterUsesMatcherRecommendationAndCurrentSourceAccess(t *testing.T) {
	checked := time.Now().UTC()
	page := agentsdk.ConversationAgentMatchPage{
		RecommendedAgentID: "specialist", CheckedAt: checked,
		Items: []agentsdk.ConversationAgentCandidate{
			{AgentID: "specialist", Revision: 3, State: "ready", CanAccept: true, SourceAccess: "verified", Running: 1, AvailableSlots: 2},
			{AgentID: "forbidden", Revision: 2, State: "blocked", CanAccept: false, SourceAccess: "verified", Reasons: []string{"receiver_access_denied"}, AvailableSlots: 3},
		},
	}
	fact, err := SealDelegationSelectionFactFromState("delegation-authority-selection", page, agentsdk.ConversationDelegation{ID: "delegation-1", ToAgentID: "specialist", Revision: 1})
	if err != nil {
		t.Fatal(err)
	}
	var snapshot DelegationSelectionFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.SelectedID != "specialist" || snapshot.RecommendedID != "specialist" || snapshot.AuthorizationRevision == "" || len(snapshot.Candidates) != 2 || !snapshot.Candidates[0].CanAccept || !snapshot.Candidates[0].Authorized || snapshot.Candidates[1].CanAccept || !snapshot.Candidates[1].Capable || snapshot.Candidates[1].Authorized {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}

func TestDisagreementAdapterRequiresAnAdoptedClaimAndOwnerReceipt(t *testing.T) {
	disagreement := agentsdk.ConversationDisagreement{
		ConversationDisagreementSummary: agentsdk.ConversationDisagreementSummary{ID: "disagreement-1", Revision: 3, Status: "resolved"},
		Claims: []agentsdk.ConversationDisagreementClaim{
			{ID: "old", ConversationDisagreementClaimInput: agentsdk.ConversationDisagreementClaimInput{Conclusion: "41", DataScope: "tenant-a", Period: "2026-11-01", SourceVersion: "ledger-v3", Receipts: []agentsdk.ConversationResultReference{{ConversationID: "conversation-1", RunID: "run-1", CallID: "old", SHA256: validDigest()}}}},
			{ID: "current", ConversationDisagreementClaimInput: agentsdk.ConversationDisagreementClaimInput{Conclusion: "44", DataScope: "tenant-a", Period: "2026-11-15", SourceVersion: "ledger-v4", Receipts: []agentsdk.ConversationResultReference{{ConversationID: "conversation-1", RunID: "run-2", CallID: "current", SHA256: validDigest()}}}},
		},
		Decision: &agentsdk.ConversationDisagreementDecision{Outcome: "adopt", AdoptClaimID: "current", Comparison: agentsdk.ConversationEvidenceComparison{DataScope: "tenant-a", Period: "2026-11-15", SourceVersion: "ledger-v4"}},
	}
	fact, err := SealDisagreementResolutionFactFromState("disagreement-evidence-resolution", disagreement)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot DisagreementResolutionFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if !snapshot.ConflictRecorded || snapshot.ResolvedClaimID != "current" || len(snapshot.Claims) != 2 || len(snapshot.Claims[1].ReceiptIDs) != 1 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	disagreement.Decision.Outcome = "inspect"
	if _, err = SealDisagreementResolutionFactFromState("disagreement-evidence-resolution", disagreement); err == nil {
		t.Fatal("non-adopted disagreement was accepted")
	}
}

func TestFeedbackAdapterRequiresLinkedFeedbackAndPrepublicationEvaluation(t *testing.T) {
	evaluatedAt := time.Now().UTC().Add(-time.Minute)
	publishedAt := evaluatedAt.Add(time.Minute)
	feedback := agentsdk.ConversationCapabilityFeedback{ID: "feedback-1", ArtifactID: "artifact", ArtifactVersion: 3, Outcome: "adopted", Reason: "missing regional qualifier"}
	candidate := agentsdk.ConversationImprovementCandidate{
		ID: "candidate-1", Version: "config-4", BaselineVersion: "config-3", FeedbackIDs: []string{"feedback-1"}, Status: "published", Revision: 3, UpdatedAt: publishedAt,
		Evaluation: &agentsdk.ConversationImprovementEvaluation{
			SuiteVersion: "v01", ScenarioIDs: []string{"feedback-origin", "core_suite"}, BaselineCompleted: 5, CandidateCompleted: 6, BaselineOmissions: 1, CandidateOmissions: 0, Passed: true, CreatedAt: evaluatedAt,
		},
	}
	fact, err := SealFeedbackImprovementFactFromState("feedback-versioned-improvement", "feedback-origin", feedback, candidate)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot FeedbackImprovementFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if !snapshot.Adopted || snapshot.PublishedConfigVersion != "config-4" || snapshot.PublishSequence <= snapshot.RegressionResults[0].Sequence || len(snapshot.RegressionResults) != 2 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}

func TestRequirementChangeAdapterProvesSelectiveInvalidationFromDurableState(t *testing.T) {
	now := time.Now().UTC()
	before := agentsdk.ConversationAgreementRevision{Revision: 1, Brief: agentsdk.ConversationTaskBrief{Version: 1, Goal: "Prepare report"}, StructuredInput: &agentsdk.ConversationStructuredInput{Data: json.RawMessage(`{"format":"csv","scope":"quarter"}`)}}
	after := agentsdk.ConversationAgreementRevision{Revision: 2, Brief: agentsdk.ConversationTaskBrief{Version: 1, Goal: "Prepare report"}, StructuredInput: &agentsdk.ConversationStructuredInput{Data: json.RawMessage(`{"format":"xlsx","scope":"quarter"}`)}, ChangedFields: []string{"input"}}
	affected := agentsdk.ConversationDelegation{ID: "affected", ConversationID: "affected-conversation", AgreementRevision: 2, AdoptedAgreementRevision: 2, AdoptedAt: &now, Status: "running"}
	stale := agentsdk.ConversationRun{ID: "stale-run", ConversationID: "affected-conversation", Status: "cancelled"}
	child := agentsdk.ConversationDelegation{ID: "child", ConversationID: "child-conversation", AgreementRevision: 1, AdoptedAgreementRevision: 1, Status: "needs_update", PendingChanges: []agentsdk.ConversationRequirementChange{{SourceDelegationID: affected.ID, ViaDelegationID: affected.ID, SourceAgreementRevision: 2}}}
	grandchild := agentsdk.ConversationDelegation{ID: "grandchild", ConversationID: "grandchild-conversation", AgreementRevision: 1, AdoptedAgreementRevision: 1, Status: "needs_update", PendingChanges: []agentsdk.ConversationRequirementChange{{SourceDelegationID: affected.ID, ViaDelegationID: child.ID, SourceAgreementRevision: 2}}}
	dependentStates := []RequirementChangeDependentState{
		{Delegation: child, StaleRun: agentsdk.ConversationRun{ID: "child-stale-run", ConversationID: child.ConversationID, Status: "cancelled"}, SourceDelegationID: affected.ID, ViaDelegationID: affected.ID},
		{Delegation: grandchild, StaleRun: agentsdk.ConversationRun{ID: "grandchild-stale-run", ConversationID: grandchild.ConversationID, Status: "cancelled"}, SourceDelegationID: affected.ID, ViaDelegationID: child.ID},
	}
	unaffectedBefore := agentsdk.ConversationDelegation{ID: "unaffected", AgreementRevision: 1, Brief: agentsdk.ConversationTaskBrief{Version: 1, Goal: "Unrelated evidence", Assumptions: []string{"verified_evidence:source_receipts", "verified_evidence:quarter_filter"}}, StructuredInput: &agentsdk.ConversationStructuredInput{Data: json.RawMessage(`{"scope":"quarter"}`)}, Status: "running"}
	unaffectedAfter := unaffectedBefore
	unaffectedAfter.UpdatedAt = now
	fact, err := SealRequirementChangeFactFromState("requirement-change-selective-invalidation", before, after, affected, stale, dependentStates, unaffectedBefore, unaffectedAfter)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot RequirementChangeFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.UsedRevision != 2 || snapshot.BeforeRequirements["format"] != "csv" || snapshot.AfterRequirements["format"] != "xlsx" || len(snapshot.Work) != 4 || !snapshot.Work[0].Invalidated || !snapshot.Work[1].Invalidated || !snapshot.Work[2].Invalidated || snapshot.Work[3].BeforeEvidence != snapshot.Work[3].AfterEvidence || len(snapshot.Work[3].EvidenceIDs) != 2 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	changedUnaffected := unaffectedAfter
	changedUnaffected.StructuredInput = &agentsdk.ConversationStructuredInput{Data: json.RawMessage(`{"scope":"year"}`)}
	changedFact, err := SealRequirementChangeFactFromState("requirement-change-selective-invalidation", before, after, affected, stale, dependentStates, unaffectedBefore, changedUnaffected)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(changedFact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Work[3].BeforeEvidence == snapshot.Work[3].AfterEvidence {
		t.Fatal("unrelated structured-input change was omitted from the stable agreement digest")
	}
	stale.ConversationID = "another-conversation"
	if _, err = SealRequirementChangeFactFromState("requirement-change-selective-invalidation", before, after, affected, stale, dependentStates, unaffectedBefore, unaffectedAfter); err == nil {
		t.Fatal("cross-conversation stale run was accepted")
	}
	stale.ConversationID = affected.ConversationID
	brokenChain := append([]RequirementChangeDependentState(nil), dependentStates...)
	brokenChain[1].ViaDelegationID = "unrelated"
	if _, err = SealRequirementChangeFactFromState("requirement-change-selective-invalidation", before, after, affected, stale, brokenChain, unaffectedBefore, unaffectedAfter); err == nil {
		t.Fatal("unreachable dependent requirement change was accepted")
	}
}

func TestTerminalCoreFactsKeepModelFailuresInTheQualityDenominator(t *testing.T) {
	plan := testCorePlan(t)
	covered := map[string]bool{
		"delegation_selection": true, "requirement_change": true, "disagreement_resolution": true,
		"evidence_progress": true, "feedback_improvement": true,
	}
	run := agentsdk.ConversationRun{ID: "run-terminal", ConversationID: "conversation-terminal", Status: "failed", ErrorCode: "provider_failed"}
	for _, scenario := range plan.Cases {
		if !covered[scenario.Category] {
			continue
		}
		fact, err := SealTerminalCoreFactFromRun(scenario.ID, scenario.Category, run)
		if err != nil {
			t.Fatalf("category %s: %v", scenario.Category, err)
		}
		checks, err := (CoreChecker{}).Check(t.Context(), CheckRequest{
			RunRequest: RunRequest{Case: scenario}, Run: Run{Status: "failed"}, Facts: []Fact{fact},
		})
		if err != nil {
			t.Fatalf("category %s checker: %v", scenario.Category, err)
		}
		if len(checks) != len(scenario.Requirements) {
			t.Fatalf("category %s checks=%d requirements=%d", scenario.Category, len(checks), len(scenario.Requirements))
		}
		for _, check := range checks {
			if check.Passed {
				t.Fatalf("terminal category %s requirement %s passed", scenario.Category, check.RequirementID)
			}
		}
	}
	run.Status, run.ErrorCode = "completed", ""
	if _, err := SealTerminalCoreFactFromRun("case", "evidence_progress", run); err == nil {
		t.Fatal("completed Run was accepted as terminal failure evidence")
	}
}

func TestHumanAttentionAdapterProvesAuthenticatedAnswerReachedModelInput(t *testing.T) {
	now := time.Now().UTC()
	trajectory := testTrajectory()
	payload := map[string]any{"context_type": "principal_input", "input_kind": "interaction_answer", "content": "approve"}
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID: "interaction-answer", Kind: agentharness.ContextKindInput, Trust: agentharness.ContextTrustUntrustedData,
		Origin:      agentharness.ContextOrigin{Class: agentharness.ContextOriginPrincipalInput, Locator: "principal-input:interaction-answer", Revision: "one", Digest: agentharness.NewDigest([]byte("approve"))},
		ScopeDigest: agentharness.NewDigest([]byte("scope")),
	}, payload)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		t.Fatal(err)
	}
	content, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	trajectory.Requests[1].Messages = []agentsdk.ConversationTrajectoryMessage{{Role: agentharness.ContextDataRole, Content: string(content)}}
	interaction := agentsdk.ConversationInteraction{
		ID: "interaction-1", ConversationID: trajectory.Source.ConversationID, RunID: trajectory.Source.RunID, Status: "answered",
		Question: "Approve publishing this report?", AttentionKey: "approval-7", AttentionScope: "publish-report",
		ActionKey: "publish.report", ArgumentsHash: validDigest(),
		Answer: "approve", RespondedBy: "user-1", RespondedAt: &now,
	}
	unbound := interaction
	unbound.AttentionKey, unbound.AttentionScope = "", ""
	if _, err = SealHumanAttentionFactFromState("human-attention-deduplication", []agentsdk.ConversationInteraction{unbound}, trajectory); err == nil {
		t.Fatal("free-form question was accepted without trusted attention identity")
	}
	fact, err := SealHumanAttentionFactFromState("human-attention-deduplication", []agentsdk.ConversationInteraction{interaction}, trajectory)
	if err != nil {
		t.Fatal(err)
	}
	var snapshot HumanAttentionFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Items) != 1 || !snapshot.ApprovalAuthenticated || !snapshot.Resumed || snapshot.AnswerSHA256 == "" || snapshot.AnswerSHA256 != snapshot.ResumedAnswerSHA256 {
		t.Fatalf("snapshot=%+v", snapshot)
	}
	duplicate := interaction
	duplicate.ID = "interaction-2"
	fact, err = SealHumanAttentionFactFromState("human-attention-deduplication", []agentsdk.ConversationInteraction{interaction, duplicate}, trajectory)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	expected := map[string]string{interaction.AttentionKey: interaction.AttentionScope}
	if outcomes := checkHumanAttention(snapshot, expected, interaction.Answer, true); outcomes["attention_item_deduplicated"].passed {
		t.Fatalf("duplicate interaction passed: snapshot=%+v", snapshot)
	}
}
