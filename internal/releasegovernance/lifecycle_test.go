package releasegovernance

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

type activeSnapshotGateStub struct {
	errors []error
	calls  int
}

func (stub *activeSnapshotGateStub) ValidateTargetRelease(context.Context, Manifest) error {
	stub.calls++
	if len(stub.errors) == 0 {
		return nil
	}
	err := stub.errors[0]
	stub.errors = stub.errors[1:]
	return err
}

func TestRollbackDrainsIncompatibleActiveSnapshotsBeforeActivation(t *testing.T) {
	target, err := NewManifest(testManifestSpec("stable", "rollback"))
	if err != nil {
		t.Fatal(err)
	}
	gate := &activeSnapshotGateStub{errors: []error{ErrActiveSnapshotIncompatible, nil}}
	drain := &drainStub{}
	activation := &activationStub{order: &drain.order}
	coordinator, err := NewRollbackCoordinator(gate, drain, activation)
	if err != nil {
		t.Fatal(err)
	}
	report, err := coordinator.Rollback(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Drained || !report.Activated || report.TargetReleaseDigest != target.Digest() {
		t.Fatalf("report=%+v", report)
	}
	if gate.calls != 2 || !reflect.DeepEqual(drain.order, []string{"stop", "drain", "activate"}) {
		t.Fatalf("gate calls=%d order=%v", gate.calls, drain.order)
	}
}

func TestRollbackReturnsUnexpectedGateErrorWithoutDrain(t *testing.T) {
	target, _ := NewManifest(testManifestSpec("stable", "gate-error"))
	cause := errors.New("schema lookup failed")
	gate := &activeSnapshotGateStub{errors: []error{cause}}
	drain := &drainStub{}
	activation := &activationStub{order: &drain.order}
	coordinator, _ := NewRollbackCoordinator(gate, drain, activation)
	report, err := coordinator.Rollback(t.Context(), target)
	if !errors.Is(err, cause) || report.Activated || len(drain.order) != 0 {
		t.Fatalf("report=%+v order=%v err=%v", report, drain.order, err)
	}
}

type incidentPortStub struct {
	admissionCalls int
	effectCalls    int
	effectBatch    []string
	evidenceCalls  int
	cacheCalls     int
	cacheBatch     []string
	lineageCalls   int
	lineageBatch   []string
	corpusCalls    int
	stopErr        error
	freezeErr      error
	cacheErr       error
	evidenceErr    error
	lineageErr     error
	corpusErr      error
}

func (stub *incidentPortStub) StopIncidentAdmissions(context.Context, string) error {
	stub.admissionCalls++
	return stub.stopErr
}

func (stub *incidentPortStub) FreezeEffectBatch(_ context.Context, digests []string) error {
	stub.effectCalls++
	stub.effectBatch = append([]string(nil), digests...)
	return stub.freezeErr
}

func (stub *incidentPortStub) PreserveSanitizedEvidence(context.Context, IncidentEvidence) (string, error) {
	stub.evidenceCalls++
	return testDigest("incident-evidence"), stub.evidenceErr
}

func (stub *incidentPortStub) InvalidateSnapshotBatch(_ context.Context, digests []string) error {
	stub.cacheCalls++
	stub.cacheBatch = append([]string(nil), digests...)
	return stub.cacheErr
}

func (stub *incidentPortStub) LocateLineageBatch(_ context.Context, digests []string) (string, error) {
	stub.lineageCalls++
	stub.lineageBatch = append([]string(nil), digests...)
	return testDigest("incident-lineage"), stub.lineageErr
}

func (stub *incidentPortStub) PromoteReviewedIncident(context.Context, IncidentPromotion) (IncidentRegressionResult, error) {
	stub.corpusCalls++
	return IncidentRegressionResult{CorpusDigest: testDigest("incident-corpus"), GateReportDigest: testDigest("incident-gate")}, stub.corpusErr
}

func newIncidentCoordinator(t *testing.T, stub *incidentPortStub) *SecurityIncidentCoordinator {
	t.Helper()
	coordinator, err := NewSecurityIncidentCoordinator(stub, stub, stub, stub, stub, stub)
	if err != nil {
		t.Fatal(err)
	}
	return coordinator
}

func incidentRequest(size int) IncidentRequest {
	effects := make([]string, size)
	snapshots := make([]string, size)
	for index := range size {
		effects[index] = testDigest(fmt.Sprintf("effect-%03d", index))
		snapshots[index] = testDigest(fmt.Sprintf("snapshot-%03d", index))
	}
	return IncidentRequest{
		IncidentID: "incident-1", ReleaseDigest: testDigest("release"), EffectDigests: effects,
		SnapshotDigests: snapshots, ObservationDigest: testDigest("observation"), ReviewDigest: testDigest("review"),
	}
}

func TestSecurityIncidentContainmentUsesOneBatchCallForOneTenAndOneHundred(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			stub := &incidentPortStub{}
			report, err := newIncidentCoordinator(t, stub).Contain(t.Context(), incidentRequest(size))
			if err != nil || !report.Contained {
				t.Fatalf("report=%+v err=%v", report, err)
			}
			if !validDigest(report.GateReportDigest) {
				t.Fatalf("size=%d incident gate evidence is missing: %+v", size, report)
			}
			if stub.admissionCalls != 1 || stub.effectCalls != 1 || stub.cacheCalls != 1 || stub.evidenceCalls != 1 || stub.lineageCalls != 1 || stub.corpusCalls != 1 {
				t.Fatalf("size=%d calls=%+v", size, stub)
			}
			if len(stub.effectBatch) != size || len(stub.cacheBatch) != size || len(stub.lineageBatch) != size {
				t.Fatalf("size=%d effect=%d cache=%d lineage=%d", size, len(stub.effectBatch), len(stub.cacheBatch), len(stub.lineageBatch))
			}
		})
	}
}

func TestSecurityIncidentContainmentJoinsIndependentFailures(t *testing.T) {
	stopCause := errors.New("stop failed")
	freezeCause := errors.New("freeze failed")
	cacheCause := errors.New("cache failed")
	stub := &incidentPortStub{stopErr: stopCause, freezeErr: freezeCause, cacheErr: cacheCause}
	report, err := newIncidentCoordinator(t, stub).Contain(t.Context(), incidentRequest(10))
	if report.Contained || !errors.Is(err, stopCause) || !errors.Is(err, freezeCause) || !errors.Is(err, cacheCause) {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	if stub.effectCalls != 1 || stub.cacheCalls != 1 || stub.evidenceCalls != 1 || stub.lineageCalls != 1 || stub.corpusCalls != 1 {
		t.Fatalf("independent containment actions were skipped: %+v", stub)
	}
}

func TestReleaseConclusionCannotSkipRequiredStages(t *testing.T) {
	stages := []struct {
		conclusion ReleaseConclusion
		want       string
	}{
		{ReleaseConclusion{}, "not_qualified"},
		{ReleaseConclusion{DevelopmentPassed: true}, "development_passed"},
		{ReleaseConclusion{DevelopmentPassed: true, HoldoutPassed: true}, "holdout_passed"},
		{ReleaseConclusion{DevelopmentPassed: true, HoldoutPassed: true, CanaryPassed: true}, "canary_passed"},
		{ReleaseConclusion{DevelopmentPassed: true, HoldoutPassed: true, CanaryPassed: true, ProductionSLOMet: true}, "production_slo_met"},
	}
	for _, testCase := range stages {
		stage, err := testCase.conclusion.Stage()
		if err != nil || stage != testCase.want {
			t.Fatalf("conclusion=%+v stage=%s err=%v", testCase.conclusion, stage, err)
		}
	}
	for _, invalid := range []ReleaseConclusion{
		{HoldoutPassed: true},
		{DevelopmentPassed: true, CanaryPassed: true},
		{DevelopmentPassed: true, HoldoutPassed: true, ProductionSLOMet: true},
	} {
		if _, err := invalid.Stage(); err == nil {
			t.Fatalf("stage skip accepted: %+v", invalid)
		}
	}
}
