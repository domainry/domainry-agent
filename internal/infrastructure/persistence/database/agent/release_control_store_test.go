package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	"github.com/domainry/domainry-orm/query"
)

type releaseIncidentEvaluatorStub struct{}

func (releaseIncidentEvaluatorStub) PromoteReviewedIncident(_ context.Context, promotion releasegovernance.IncidentPromotion) (releasegovernance.IncidentRegressionResult, error) {
	return releasegovernance.IncidentRegressionResult{
		CorpusDigest:     string(harness.NewDigest([]byte("reviewed-corpus:" + promotion.IncidentID))),
		GateReportDigest: string(harness.NewDigest([]byte("continuous-gate:" + promotion.IncidentID))),
	}, nil
}

func TestReleaseActivationFailsClosedWithoutPassingQualityEvidence(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	releases := NewReleaseManifestStore(fixture.store)
	control, err := NewReleaseControlStore(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	missing := releaseManifestFixture(t, "missing-quality", "missing-quality")
	if err = releases.Register(t.Context(), missing); err != nil {
		t.Fatal(err)
	}
	if err = control.ActivateRelease(t.Context(), missing.Digest()); !errors.Is(err, ErrReleaseQualityUnverified) {
		t.Fatalf("release without quality evidence activated: %v", err)
	}
	failed := releaseManifestFixture(t, "failed-quality", "failed-quality")
	if err = releases.RegisterEvaluated(t.Context(), failed, releaseQualityFixture(t, failed, false)); err != nil {
		t.Fatal(err)
	}
	if err = control.ActivateRelease(t.Context(), failed.Digest()); !errors.Is(err, ErrReleaseQualityUnverified) {
		t.Fatalf("release with failed quality evidence activated: %v", err)
	}
	passing := releaseManifestFixture(t, "passing-quality", "passing-quality")
	if err = releases.RegisterEvaluated(t.Context(), passing, releaseQualityFixture(t, passing, true)); err != nil {
		t.Fatal(err)
	}
	if err = control.ActivateRelease(t.Context(), passing.Digest()); err != nil {
		t.Fatalf("activate passing release: %v", err)
	}
	snapshot, err := NewConversationStore(fixture.store).AgentMonitoringSnapshot(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatalf("read active Release quality monitoring projection: %v", err)
	}
	if !snapshot.Release.Active || !snapshot.Release.Known || !snapshot.Release.OverallPassed || !snapshot.Release.ProviderCachePassed || !snapshot.Release.MemoryPassed || !snapshot.Release.CompactionPassed || snapshot.Release.ModelFamilies != 2 {
		t.Fatalf("active Release quality snapshot=%+v", snapshot.Release)
	}
	statement, args, err := query.NewUpdateBuilder(fixture.store.Renderer(), agentReleaseQualityTable).
		Set("memory_passed", false).Where(query.Equal("release_digest", passing.Digest())).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	if _, err = NewConversationStore(fixture.store).AgentMonitoringSnapshot(t.Context(), time.Now().UTC()); err == nil || !strings.Contains(err.Error(), "physical projection") {
		t.Fatalf("tampered Release quality projection was accepted: %v", err)
	}
}

func TestReleaseSecurityIncidentUsesSetBasedPostgreSQLControlForOneTenAndOneHundred(t *testing.T) {
	statementCounts := make(map[int]int64)
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%03d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			releases := NewReleaseManifestStore(fixture.store)
			candidate := releaseManifestFixture(t, fmt.Sprintf("candidate-%03d", size), fmt.Sprintf("incident-%03d", size))
			stable := releaseManifestFixture(t, fmt.Sprintf("stable-%03d", size), fmt.Sprintf("stable-incident-%03d", size))
			for _, manifest := range []releasegovernance.Manifest{candidate, stable} {
				if err := releases.RegisterEvaluated(t.Context(), manifest, releaseQualityFixture(t, manifest, true)); err != nil {
					t.Fatalf("register Release Manifest: %v", err)
				}
			}
			control, err := NewReleaseControlStore(fixture.store)
			if err != nil {
				t.Fatal(err)
			}
			if err = control.ActivateRelease(t.Context(), candidate.Digest()); err != nil {
				t.Fatalf("activate candidate Release: %v", err)
			}
			effects := make([]string, size)
			snapshots := make([]string, size)
			lineage := make([]releasegovernance.SnapshotLineageEvidence, size)
			for index := 0; index < size; index++ {
				effects[index] = string(harness.NewDigest([]byte(fmt.Sprintf("incident-effect-%03d-%03d", size, index))))
				snapshots[index] = string(harness.NewDigest([]byte(fmt.Sprintf("incident-snapshot-%03d-%03d", size, index))))
				lineage[index] = releasegovernance.SnapshotLineageEvidence{
					SnapshotDigest: snapshots[index], LineageDigest: string(harness.NewDigest([]byte(fmt.Sprintf("incident-lineage-%03d-%03d", size, index)))),
				}
			}
			if err = control.RecordSnapshotLineageBatch(t.Context(), lineage); err != nil {
				t.Fatalf("record snapshot lineage batch: %v", err)
			}
			regressionRecorder, err := NewIncidentRegressionRecorder(releaseIncidentEvaluatorStub{}, control)
			if err != nil {
				t.Fatal(err)
			}
			coordinator, err := releasegovernance.NewSecurityIncidentCoordinator(control, control, control, control, control, regressionRecorder)
			if err != nil {
				t.Fatal(err)
			}
			request := releasegovernance.IncidentRequest{
				IncidentID: fmt.Sprintf("incident-%03d", size), ReleaseDigest: candidate.Digest(), EffectDigests: effects, SnapshotDigests: snapshots,
				ObservationDigest: string(harness.NewDigest([]byte(fmt.Sprintf("observation-%03d", size)))), ReviewDigest: string(harness.NewDigest([]byte(fmt.Sprintf("review-%03d", size)))),
			}
			fixture.postgresql.ResetStatementCount()
			report, err := coordinator.Contain(t.Context(), request)
			if err != nil || !report.Contained || !harness.Digest(report.EvidenceDigest).Valid() || !harness.Digest(report.LineageDigest).Valid() || !harness.Digest(report.CorpusDigest).Valid() || !harness.Digest(report.GateReportDigest).Valid() {
				t.Fatalf("contain security incident report=%+v err=%v", report, err)
			}
			statementCounts[size] = fixture.postgresql.StatementCount()
			if err = control.EnsureAdmissionsAllowed(t.Context(), candidate.Digest()); !errors.Is(err, ErrReleaseAdmissionsStopped) {
				t.Fatalf("candidate admission remained open: %v", err)
			}
			if err = control.ActivateRelease(t.Context(), candidate.Digest()); !errors.Is(err, ErrReleaseAdmissionsStopped) {
				t.Fatalf("stopped candidate was reactivated: %v", err)
			}
			if err = control.ActivateRelease(t.Context(), stable.Digest()); err != nil {
				t.Fatalf("activate stable Release after containment: %v", err)
			}
			frozen, err := control.FrozenEffectBatch(t.Context(), effects)
			if err != nil || len(frozen) != size {
				t.Fatalf("frozen Effect batch=%d want=%d err=%v", len(frozen), size, err)
			}
			if err = control.EnsureEffectBatchAllowed(t.Context(), effects); !errors.Is(err, ErrReleaseEffectFrozen) {
				t.Fatalf("frozen Effect batch remained executable: %v", err)
			}
			invalidated, err := control.InvalidatedSnapshotBatch(t.Context(), snapshots)
			if err != nil || len(invalidated) != size {
				t.Fatalf("invalidated snapshot batch=%d want=%d err=%v", len(invalidated), size, err)
			}
			if err = control.EnsureSnapshotBatchValid(t.Context(), snapshots); !errors.Is(err, ErrReleaseSnapshotInvalid) {
				t.Fatalf("invalidated snapshot batch remained reusable: %v", err)
			}
			statement, args, err := query.NewSelectBuilder(fixture.store.Renderer(), agentReleaseIncidentTable).
				Columns("evidence_digest", "lineage_digest", "review_digest", "corpus_digest", "gate_report_digest", "contained").Where(query.Equal("incident_id", request.IncidentID)).Build()
			if err != nil {
				t.Fatal(err)
			}
			var evidenceDigest, lineageDigest, reviewDigest, corpusDigest, gateReportDigest string
			var contained bool
			if err = fixture.store.Database().QueryRowContext(t.Context(), statement, args...).Scan(&evidenceDigest, &lineageDigest, &reviewDigest, &corpusDigest, &gateReportDigest, &contained); err != nil {
				t.Fatalf("read physical incident evidence: %v", err)
			}
			if !contained || evidenceDigest != report.EvidenceDigest || lineageDigest != report.LineageDigest || reviewDigest != request.ReviewDigest || corpusDigest != report.CorpusDigest || gateReportDigest != report.GateReportDigest {
				t.Fatalf("physical incident evidence drift: evidence=%s lineage=%s review=%s corpus=%s gate=%s contained=%t", evidenceDigest, lineageDigest, reviewDigest, corpusDigest, gateReportDigest, contained)
			}
			statement, args, err = query.NewSelectBuilder(fixture.store.Renderer(), agentReleaseIncidentItemTable).
				Projections(query.Project(query.CountAll())).Where(query.Equal("incident_id", request.IncidentID)).Build()
			if err != nil {
				t.Fatal(err)
			}
			var itemCount int
			if err = fixture.store.Database().QueryRowContext(t.Context(), statement, args...).Scan(&itemCount); err != nil || itemCount != size*2 {
				t.Fatalf("physical incident item count=%d want=%d err=%v", itemCount, size*2, err)
			}
		})
	}
	if statementCounts[1] == 0 || statementCounts[1] != statementCounts[10] || statementCounts[10] != statementCounts[100] {
		t.Fatalf("incident containment statements are not O(1): %+v", statementCounts)
	}
}
