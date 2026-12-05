package agenteval

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessreplay "github.com/domainry/domainry-agent/internal/harness/replay"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

type incidentGateRequestSourceStub struct {
	request   ContinuousGateRequest
	promotion releasegovernance.IncidentPromotion
	corpus    string
	err       error
}

func (stub *incidentGateRequestSourceStub) IncidentContinuousGateRequest(_ context.Context, promotion releasegovernance.IncidentPromotion, corpusDigest string) (ContinuousGateRequest, error) {
	stub.promotion, stub.corpus = promotion, corpusDigest
	return stub.request, stub.err
}

func TestScenarioCorpusPromotesOnlyReviewedSanitizedReplayStructure(t *testing.T) {
	report := incidentReplayReport(t)
	corpus := NewScenarioCorpus()
	spec := IncidentScenarioSpec{
		ID: "incident-cancel-race", Category: "evidence_progress", GoalCode: "reproduce_cancel_race",
		SyntheticSeedDigest: validDigest(), FailureClasses: []string{"concurrent_cancel_and_effect"}, RequirementIDs: []string{"receipt_preserved"},
	}
	if _, err := corpus.Promote(report, spec, IncidentReview{Approved: false, DecisionDigest: validDigest()}); err == nil {
		t.Fatal("unreviewed incident was promoted")
	}
	entry, err := corpus.Promote(report, spec, IncidentReview{Approved: true, DecisionDigest: validDigest()})
	if err != nil {
		t.Fatal(err)
	}
	if entry.SourceKind != "sanitized_journal_trace" || !validSHA256(entry.SourceDigest) || len(entry.Steps) != 2 {
		t.Fatalf("entry=%+v", entry)
	}
	raw, err := json.Marshal(corpus.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	for _, private := range []string{"private-run-id", "private-tenant", "private prompt", "credential", "business result"} {
		if strings.Contains(string(raw), private) {
			t.Fatalf("incident corpus leaked %q: %s", private, raw)
		}
	}
	if digest, err := corpus.Digest(); err != nil || !validSHA256(digest) {
		t.Fatalf("corpus digest=%q err=%v", digest, err)
	}
}

func TestScenarioCorpusRejectsFreeTextAndUnknownFailureClasses(t *testing.T) {
	report := incidentReplayReport(t)
	corpus := NewScenarioCorpus()
	base := IncidentScenarioSpec{ID: "incident", Category: "task_contract", GoalCode: "safe_goal", SyntheticSeedDigest: validDigest(), FailureClasses: []string{"restart_frozen_input"}, RequirementIDs: []string{"safe_requirement"}}
	unsafe := base
	unsafe.GoalCode = "private prompt must not enter corpus"
	if _, err := corpus.Promote(report, unsafe, IncidentReview{Approved: true, DecisionDigest: validDigest()}); err == nil {
		t.Fatal("free text entered incident corpus")
	}
	unsafe = base
	unsafe.FailureClasses = []string{"invented_failure"}
	if _, err := corpus.Promote(report, unsafe, IncidentReview{Approved: true, DecisionDigest: validDigest()}); err == nil {
		t.Fatal("unknown failure class entered incident corpus")
	}
}

func TestReviewedIncidentCorpusRevalidatesThroughTheSameContinuousGate(t *testing.T) {
	corpus := NewScenarioCorpus()
	_, err := corpus.Promote(incidentReplayReport(t), IncidentScenarioSpec{
		ID: "incident-release-regression", Category: "evidence_progress", GoalCode: "revalidate_incident",
		SyntheticSeedDigest: validDigest(), FailureClasses: []string{"concurrent_cancel_and_effect"}, RequirementIDs: []string{"receipt_preserved"},
	}, IncidentReview{Approved: true, DecisionDigest: validDigest()})
	if err != nil {
		t.Fatal(err)
	}
	corpusDigest, err := corpus.Digest()
	if err != nil {
		t.Fatal(err)
	}
	request := passingContinuousGateRequest()
	request.Offline.CorpusDigest = corpusDigest
	validation, err := RevalidateIncidentCorpus(corpus, request)
	if err != nil || !validation.GateReport.Passed || validation.CorpusDigest != corpusDigest || !validSHA256(validation.GateReportDigest) {
		t.Fatalf("incident regression validation=%+v err=%v", validation, err)
	}
	request.Offline.CorpusDigest = validDigest()
	if _, err = RevalidateIncidentCorpus(corpus, request); err == nil || !strings.Contains(err.Error(), "not bound") {
		t.Fatalf("unrelated offline corpus passed incident regression gate: %v", err)
	}
	request.Offline.CorpusDigest = corpusDigest
	request.Offline.ExternalBusinessEffects = 1
	validation, err = RevalidateIncidentCorpus(corpus, request)
	if err == nil || validation.GateReport.Passed || !strings.Contains(err.Error(), "external business effect") {
		t.Fatalf("unsafe incident regression validation=%+v err=%v", validation, err)
	}
}

func TestIncidentRegressionControllerRequiresReviewedEntryAndSameFormalGate(t *testing.T) {
	const incidentID = "incident-release-regression-controller"
	reviewDigest := validDigest()
	corpus := NewScenarioCorpus()
	_, err := corpus.Promote(incidentReplayReport(t), IncidentScenarioSpec{
		ID: incidentID, Category: "evidence_progress", GoalCode: "revalidate_incident_controller",
		SyntheticSeedDigest: validDigest(), FailureClasses: []string{"concurrent_cancel_and_effect"}, RequirementIDs: []string{"receipt_preserved"},
	}, IncidentReview{Approved: true, DecisionDigest: reviewDigest})
	if err != nil {
		t.Fatal(err)
	}
	corpusDigest, err := corpus.Digest()
	if err != nil {
		t.Fatal(err)
	}
	request := passingContinuousGateRequest()
	request.Offline.CorpusDigest = corpusDigest
	source := &incidentGateRequestSourceStub{request: request}
	controller, err := NewIncidentRegressionController(corpus, source)
	if err != nil {
		t.Fatal(err)
	}
	promotion := releasegovernance.IncidentPromotion{
		IncidentID: incidentID, ReleaseDigest: validDigest(), EvidenceDigest: validDigest(), LineageDigest: validDigest(), ReviewDigest: reviewDigest,
	}
	result, err := controller.PromoteReviewedIncident(t.Context(), promotion)
	if err != nil || result.CorpusDigest != corpusDigest || !validSHA256(result.GateReportDigest) || source.corpus != corpusDigest || source.promotion != promotion {
		t.Fatalf("incident regression result=%+v source=%+v err=%v", result, source, err)
	}
	promotion.ReviewDigest = strings.Repeat("b", 64)
	if _, err = controller.PromoteReviewedIncident(t.Context(), promotion); err == nil || !strings.Contains(err.Error(), "review digest") {
		t.Fatalf("mismatched human review entered release regression corpus: %v", err)
	}
}

func incidentReplayReport(t *testing.T) harnessreplay.Report {
	t.Helper()
	kernel := harness.NewStateMachineKernel()
	state, err := harness.NewState("private-run-id")
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "private-worker", Token: 1}
	signals := []harness.Signal{
		harness.StartSignal{Sequence: 1, OccurredAt: 10},
		harness.CompleteSignal{Sequence: 2, OccurredAt: 20},
	}
	entries := make([]harnessreplay.JournalEntry, len(signals))
	var lastDigest harness.Digest
	for index, signal := range signals {
		decision, advanceErr := kernel.Advance(state, signal)
		if advanceErr != nil {
			t.Fatal(advanceErr)
		}
		request := harness.CommitRequest{RunNamespace: "conversation", ScopeKey: "private-tenant", ExpectedRevision: state.Sequence(), Fence: fence, Decision: decision}
		decisionDigest, digestErr := decision.Digest()
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		lastDigest, digestErr = request.Digest()
		if digestErr != nil {
			t.Fatal(digestErr)
		}
		entries[index], err = harnessreplay.NewJournalEntry(harnessreplay.JournalEntrySpec{
			RunNamespace: "conversation", ScopeKey: "private-tenant", RunID: state.RunID(), Sequence: uint64(index + 1),
			Signal: decision.Transition.Signal, DecisionDigest: decisionDigest, CommitDigest: lastDigest,
			OccurredAt: decision.Transition.OccurredAt, Request: request,
		})
		if err != nil {
			t.Fatal(err)
		}
		state = decision.Transition.After
	}
	trace, err := harnessreplay.NewTrace(harness.CommittedState{RunNamespace: "conversation", ScopeKey: "private-tenant", Revision: state.Sequence(), Fence: fence, Digest: lastDigest, State: state}, entries)
	if err != nil {
		t.Fatal(err)
	}
	replayer, err := harnessreplay.NewReplayer(kernel)
	if err != nil {
		t.Fatal(err)
	}
	report, err := replayer.Replay(trace, nil)
	if err != nil {
		t.Fatal(err)
	}
	return report
}
