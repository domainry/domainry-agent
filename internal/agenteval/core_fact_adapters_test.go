package agenteval

import (
	"encoding/json"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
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
	if _, err = SealEvidenceProgressFactFromRun("evidence-backed-progress-recovery", run); err == nil {
		t.Fatal("run without a durable plan was accepted")
	}
}

func TestDelegationSelectionAdapterUsesMatcherRecommendationAndCurrentSourceAccess(t *testing.T) {
	checked := time.Now().UTC()
	page := agentsdk.ConversationAgentMatchPage{
		RecommendedAgentID: "specialist", CheckedAt: checked,
		Items: []agentsdk.ConversationAgentCandidate{
			{AgentID: "specialist", Revision: 3, State: "ready", CanAccept: true, SourceAccess: "verified", Running: 1, AvailableSlots: 2},
			{AgentID: "forbidden", Revision: 2, State: "ready", CanAccept: true, SourceAccess: "denied", AvailableSlots: 3},
		},
	}
	fact, err := SealDelegationSelectionFactFromState("delegation-authority-selection", page, agentsdk.ConversationDelegation{ID: "delegation-1", ToAgentID: "specialist"})
	if err != nil {
		t.Fatal(err)
	}
	var snapshot DelegationSelectionFact
	if err = json.Unmarshal(fact.Data, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.SelectedID != "specialist" || snapshot.RecommendedID != "specialist" || snapshot.AuthorizationRevision == "" || len(snapshot.Candidates) != 2 || !snapshot.Candidates[0].Authorized || snapshot.Candidates[1].Authorized {
		t.Fatalf("snapshot=%+v", snapshot)
	}
}

func TestDisagreementAdapterRequiresAnAdoptedClaimAndOwnerReceipt(t *testing.T) {
	disagreement := agentsdk.ConversationDisagreement{
		ConversationDisagreementSummary: agentsdk.ConversationDisagreementSummary{ID: "disagreement-1", Revision: 3, Status: "resolved"},
		Claims: []agentsdk.ConversationDisagreementClaim{
			{ID: "old", ConversationDisagreementClaimInput: agentsdk.ConversationDisagreementClaimInput{Conclusion: "41", DataScope: "workspace-a", Period: "2026-11-01", SourceVersion: "ledger-v3", Receipts: []agentsdk.ConversationResultReference{{ConversationID: "conversation-1", RunID: "run-1", CallID: "old", SHA256: validDigest()}}}},
			{ID: "current", ConversationDisagreementClaimInput: agentsdk.ConversationDisagreementClaimInput{Conclusion: "44", DataScope: "workspace-a", Period: "2026-11-15", SourceVersion: "ledger-v4", Receipts: []agentsdk.ConversationResultReference{{ConversationID: "conversation-1", RunID: "run-2", CallID: "current", SHA256: validDigest()}}}},
		},
		Decision: &agentsdk.ConversationDisagreementDecision{Outcome: "adopt", AdoptClaimID: "current", Comparison: agentsdk.ConversationEvidenceComparison{DataScope: "workspace-a", Period: "2026-11-15", SourceVersion: "ledger-v4"}},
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
		ID: "candidate-1", Version: "config-4", BaselineVersion: "config-3", FeedbackIDs: []string{"feedback-1"}, Status: "published", UpdatedAt: publishedAt,
		Evaluation: &agentsdk.ConversationImprovementEvaluation{
			SuiteVersion: "v01", ScenarioIDs: []string{"feedback-origin"}, BaselineCompleted: 5, CandidateCompleted: 6, BaselineOmissions: 1, CandidateOmissions: 0, Passed: true, CreatedAt: evaluatedAt,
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
