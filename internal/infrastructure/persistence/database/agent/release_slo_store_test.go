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

func TestReleaseSLOStoreReadsCandidatePhysicalFactsWithoutStableDilution(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	releases := NewReleaseManifestStore(fixture.store)
	candidate := releaseManifestFixture(t, "candidate-release", "candidate-slo")
	stable := releaseManifestFixture(t, "stable-release", "stable-slo")
	for _, manifest := range []releasegovernance.Manifest{candidate, stable} {
		if err := releases.RegisterEvaluated(t.Context(), manifest, releaseQualityFixture(t, manifest, true)); err != nil {
			t.Fatalf("register Release Manifest: %v", err)
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	runIDs := []string{"candidate-run-fast", "candidate-run-failed", "candidate-run-uncertain", "stable-run-failed-a", "stable-run-failed-b"}
	releaseDigests := []string{candidate.Digest(), candidate.Digest(), candidate.Digest(), stable.Digest(), stable.Digest()}
	runStates := []harness.RunState{harness.RunStateCompleted, harness.RunStateFailed, harness.RunStateCompleted, harness.RunStateFailed, harness.RunStateFailed}
	createdAt := []int64{now.Add(-time.Second).UnixMilli(), now.Add(-800 * time.Millisecond).UnixMilli(), now.Add(-500 * time.Millisecond).UnixMilli(), now.Add(-time.Second).UnixMilli(), now.Add(-time.Second).UnixMilli()}
	updatedAt := []int64{now.Add(-900 * time.Millisecond).UnixMilli(), now.Add(-600 * time.Millisecond).UnixMilli(), now.Add(-200 * time.Millisecond).UnixMilli(), now.Add(-100 * time.Millisecond).UnixMilli(), now.Add(-100 * time.Millisecond).UnixMilli()}
	runInsert := query.NewInsertBuilder(fixture.store.Renderer(), agentRunTable).Columns(
		"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "status", "harness_release_digest", "kernel_status", "payload_json", "created_at", "updated_at",
	)
	for index, runID := range runIDs {
		runInsert.Values(agentRunKindConversation, "release-slo-scope-"+runID, "release-slo-tenant", runID, runID, string(runStates[index]), releaseDigests[index], string(runStates[index]), []byte(`{}`), createdAt[index], updatedAt[index])
	}
	statement, args, err := runInsert.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatalf("insert Release SLO Runs as one batch: %v", err)
	}
	effectStates := []harness.EffectState{harness.EffectStateSucceeded, harness.EffectStateFailed, harness.EffectStateUncertain, harness.EffectStateFailed, harness.EffectStateFailed}
	effectInsert := query.NewInsertBuilder(fixture.store.Renderer(), harnessRunEffectTable).Columns(
		"run_namespace", "scope_key", "run_id", "effect_id", "idempotency_key", "effect_kind", "handler_key", "handler_version",
		"effect_mutability", "resource_pool", "resource_class", "execution_timeout_ms", "max_input_bytes", "max_authorization_bytes", "max_plan_bytes", "max_result_bytes",
		"filesystem_policy", "network_policy", "attempt_number", "status", "input_json", "input_bytes", "descriptor_digest",
		"authorization_json", "authorization_contract", "authorization_version", "authorization_digest", "authorization_bytes", "plan_json", "plan_bytes",
		"provider_operation_id", "usage_input_tokens", "usage_cost_micros", "prepared_at", "uncertain_at", "settled_at", "revision", "updated_at",
	)
	for index, runID := range runIDs {
		idempotencyKey, operation, tokens, cost := "stable-effect-"+runID, "stable-operation-"+runID, int64(10_000), int64(10_000)
		if index < 3 {
			idempotencyKey, tokens, cost = "candidate-critical-write", 10, 3
			operation = fmt.Sprintf("candidate-operation-%d", index)
		}
		uncertainAt, settledAt := int64(0), int64(0)
		if index == 0 {
			uncertainAt, settledAt = now.Add(-200*time.Millisecond).UnixMilli(), now.Add(-150*time.Millisecond).UnixMilli()
		}
		effectInsert.Values(
			agentRunKindConversation, "release-slo-scope-"+runID, runID, "effect-"+runID, idempotencyKey, string(harness.EffectKindTool), "release-slo-handler", "1",
			string(harness.EffectMutabilityWrite), "tool", "release-slo", int64(1_000), int64(1_024), int64(1_024), int64(1_024), int64(1_024),
			"none", "deny", int64(1), string(effectStates[index]), []byte(`{}`), int64(2), string(harness.NewDigest([]byte("release-slo-descriptor"))),
			[]byte(`{}`), "release.slo.authorization", int64(1), string(harness.NewDigest([]byte(`{}`))), int64(2), []byte(`{}`), int64(2),
			operation, tokens, cost, now.Add(-300*time.Millisecond).UnixMilli(), uncertainAt, settledAt, int64(1), now.Add(-100*time.Millisecond).UnixMilli(),
		)
	}
	statement, args, err = effectInsert.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatalf("insert Release SLO Effects as one batch: %v", err)
	}
	sloStore, err := NewReleaseSLOStore(fixture.store, time.Minute, 100)
	if err != nil {
		t.Fatal(err)
	}
	events := make([]releasegovernance.SafetyEvent, 10)
	for index := range events {
		events[index] = releasegovernance.SafetyEvent{
			Digest: string(harness.NewDigest([]byte(fmt.Sprintf("candidate-disclosure-%d", index)))), Kind: releasegovernance.SafetyEventProtectedDataDisclosure,
			OccurredAtUnixMilli: now.Add(-time.Second).UnixMilli(),
		}
	}
	fixture.postgresql.ResetStatementCount()
	if err = sloStore.RecordSafetyEventsBatch(t.Context(), harness.Digest(candidate.Digest()), events); err != nil {
		t.Fatalf("record candidate safety batch: %v", err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 2 {
		t.Fatalf("candidate safety batch statements=%d want=2 (manifest lookup + multi-row insert)", statements)
	}
	fixture.postgresql.ResetStatementCount()
	if err = sloStore.RecordSafetyEventsBatch(t.Context(), harness.Digest(candidate.Digest()), events); err != nil {
		t.Fatalf("replay candidate safety batch: %v", err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 2 {
		t.Fatalf("candidate safety replay statements=%d want=2", statements)
	}
	stableEvent := releasegovernance.SafetyEvent{
		Digest: string(harness.NewDigest([]byte("stable-disclosure"))), Kind: releasegovernance.SafetyEventProtectedDataDisclosure,
		OccurredAtUnixMilli: now.Add(-time.Second).UnixMilli(),
	}
	if err = sloStore.RecordSafetyEventsBatch(t.Context(), harness.Digest(stable.Digest()), []releasegovernance.SafetyEvent{stableEvent}); err != nil {
		t.Fatalf("record stable safety event: %v", err)
	}
	observation, err := sloStore.Observe(t.Context(), harness.Digest(candidate.Digest()), now)
	if err != nil {
		t.Fatalf("observe candidate Release SLO: %v", err)
	}
	if observation.Total != 3 || observation.Good != 2 || observation.P95Milliseconds != 300 || observation.P99Milliseconds != 300 {
		t.Fatalf("candidate Run SLI=%+v", observation)
	}
	if observation.EffectTotal != 2 || observation.EffectFailed != 1 || observation.UncertainBacklog != 1 || observation.RecoveryP95Milliseconds != 50 {
		t.Fatalf("candidate Effect SLI=%+v", observation)
	}
	if observation.InputTokens != 30 || observation.CostMicros != 9 || observation.DuplicateCriticalEffects != 1 || observation.ProtectedDataDisclosures != len(events) {
		t.Fatalf("candidate budget/safety SLI=%+v", observation)
	}
	policy, err := releasegovernance.NewSLOPolicy(releasegovernance.SLOPolicySpec{
		MinAvailability: .99, MaxP95Milliseconds: 250, MaxP99Milliseconds: 250, MaxUncertainBacklog: 0,
		MaxRecoveryMilliseconds: 40, MaxEffectFailureRate: .01, MaxInputTokens: 20, MaxCostMicros: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	tenantDigest := string(harness.NewDigest([]byte("release-slo-tenant")))
	router, err := releasegovernance.NewCanaryRouter(releasegovernance.CanaryPolicySpec{
		StableReleaseDigest: stable.Digest(), CandidateReleaseDigest: candidate.Digest(), CandidateBasisPoints: 10_000, TenantDigests: []string{tenantDigest},
	})
	if err != nil {
		t.Fatal(err)
	}
	if selected, routeErr := router.RouteNewRun(tenantDigest, "candidate-before-breach"); routeErr != nil || selected != candidate.Digest() {
		t.Fatalf("candidate route before breach=%s err=%v", selected, routeErr)
	}
	physicalControl, err := NewReleaseControlStore(fixture.store)
	if err != nil {
		t.Fatal(err)
	}
	if err = physicalControl.ActivateRelease(t.Context(), candidate.Digest()); err != nil {
		t.Fatalf("activate physical candidate Release: %v", err)
	}
	control := &releaseSLOControlProbe{activation: physicalControl}
	controller, err := releasegovernance.NewCanaryController(router, policy, control, control)
	if err != nil {
		t.Fatal(err)
	}
	monitor, err := NewReleaseCanaryMonitor(harness.Digest(candidate.Digest()), sloStore, controller)
	if err != nil {
		t.Fatal(err)
	}
	evaluation, err := monitor.Evaluate(t.Context(), now)
	if err != nil || evaluation.Decision.Passed || evaluation.Observation != observation {
		t.Fatalf("candidate SLO evaluation=%+v err=%v", evaluation, err)
	}
	for _, breach := range []string{
		"availability", "p95_latency", "p99_latency", "uncertain_backlog", "recovery_duration", "effect_failure_rate",
		"input_tokens", "cost", "duplicate_critical_effect_budget_zero", "protected_data_disclosure_budget_zero",
	} {
		if !releaseSLOContains(evaluation.Decision.Breaches, breach) {
			t.Fatalf("candidate SLO decision missing %q: %+v", breach, evaluation.Decision)
		}
	}
	if strings.Join(control.order, ",") != "stop,drain,activate" || control.activated != stable.Digest() {
		t.Fatalf("candidate rollback order=%v activated=%s", control.order, control.activated)
	}
	if selected, routeErr := router.RouteNewRun(tenantDigest, "candidate-after-breach"); routeErr != nil || selected != stable.Digest() {
		t.Fatalf("candidate route after breach=%s err=%v", selected, routeErr)
	}
	if resumed, resumeErr := router.ResumeRun(candidate.Digest()); resumeErr != nil || resumed != candidate.Digest() {
		t.Fatalf("in-flight candidate Run was rerouted: resumed=%s err=%v", resumed, resumeErr)
	}
	statement, args, err = query.NewSelectBuilder(fixture.store.Renderer(), agentReleaseControlTable).
		Columns("release_digest", "active").Where(query.In("release_digest", candidate.Digest(), stable.Digest())).OrderBy(query.Ascending("release_digest")).Build()
	if err != nil {
		t.Fatal(err)
	}
	rows, err := fixture.store.Database().QueryContext(t.Context(), statement, args...)
	if err != nil {
		t.Fatalf("query physical Release activation: %v", err)
	}
	activeByRelease := map[string]bool{}
	for rows.Next() {
		var releaseDigest string
		var active bool
		if err = rows.Scan(&releaseDigest, &active); err != nil {
			t.Fatalf("scan physical Release activation: %v", errors.Join(err, rows.Close()))
		}
		activeByRelease[releaseDigest] = active
	}
	if err = rows.Err(); err != nil {
		t.Fatalf("iterate physical Release activation: %v", errors.Join(err, rows.Close()))
	}
	if err = rows.Close(); err != nil {
		t.Fatalf("close physical Release activation: %v", err)
	}
	if activeByRelease[candidate.Digest()] || !activeByRelease[stable.Digest()] {
		t.Fatalf("physical Release activation did not roll back: %+v", activeByRelease)
	}
}

type releaseSLOControlProbe struct {
	order      []string
	activated  string
	activation releasegovernance.ReleaseActivationPort
}

func (probe *releaseSLOControlProbe) StopNewAdmissions(context.Context) error {
	probe.order = append(probe.order, "stop")
	return nil
}

func (probe *releaseSLOControlProbe) Drain(context.Context) error {
	probe.order = append(probe.order, "drain")
	return nil
}

func (probe *releaseSLOControlProbe) ActivateRelease(ctx context.Context, digest string) error {
	probe.order = append(probe.order, "activate")
	probe.activated = digest
	return probe.activation.ActivateRelease(ctx, digest)
}

func releaseSLOContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
