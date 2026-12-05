package releasegovernance

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

func TestCanaryRoutesOnlyNewEligibleRunsAndNeverReroutesRecovery(t *testing.T) {
	stable, candidate, tenant := testDigest("stable"), testDigest("candidate"), testDigest("tenant")
	router, err := NewCanaryRouter(CanaryPolicySpec{StableReleaseDigest: stable, CandidateReleaseDigest: candidate, CandidateBasisPoints: 10_000, TenantDigests: []string{tenant}})
	if err != nil {
		t.Fatal(err)
	}
	selected, err := router.RouteNewRun(tenant, "run-one")
	if err != nil || selected != candidate {
		t.Fatalf("eligible route=%s err=%v", selected, err)
	}
	selected, err = router.RouteNewRun(testDigest("other-tenant"), "run-two")
	if err != nil || selected != stable {
		t.Fatalf("out-of-scope route=%s err=%v", selected, err)
	}
	for _, frozen := range []string{stable, candidate} {
		resumed, resumeErr := router.ResumeRun(frozen)
		if resumeErr != nil || resumed != frozen {
			t.Fatalf("resume=%s want=%s err=%v", resumed, frozen, resumeErr)
		}
	}
	router.StopCandidate()
	selected, err = router.RouteNewRun(tenant, "run-three")
	if err != nil || selected != stable {
		t.Fatalf("stopped route=%s err=%v", selected, err)
	}
	if resumed, resumeErr := router.ResumeRun(candidate); resumeErr != nil || resumed != candidate {
		t.Fatalf("stopped Canary changed existing Run: resumed=%s err=%v", resumed, resumeErr)
	}
}

type drainStub struct {
	order []string
	stop  error
	drain error
}

func (stub *drainStub) StopNewAdmissions(context.Context) error {
	stub.order = append(stub.order, "stop")
	return stub.stop
}
func (stub *drainStub) Drain(context.Context) error {
	stub.order = append(stub.order, "drain")
	return stub.drain
}

type activationStub struct {
	order  *[]string
	digest string
	err    error
}

func (stub *activationStub) ActivateRelease(_ context.Context, digest string) error {
	*stub.order = append(*stub.order, "activate")
	stub.digest = digest
	return stub.err
}

func TestCanarySLOBreachAutomaticallyStopsExpandingDrainsAndRollsBack(t *testing.T) {
	stable, candidate, tenant := testDigest("stable"), testDigest("candidate"), testDigest("tenant")
	router, _ := NewCanaryRouter(CanaryPolicySpec{StableReleaseDigest: stable, CandidateReleaseDigest: candidate, CandidateBasisPoints: 1_000, TenantDigests: []string{tenant}})
	policy, _ := NewSLOPolicy(SLOPolicySpec{MinAvailability: .99, MaxP95Milliseconds: 100, MaxP99Milliseconds: 200, MaxUncertainBacklog: 0, MaxRecoveryMilliseconds: 100, MaxEffectFailureRate: .01, MaxInputTokens: 1_000, MaxCostMicros: 1_000})
	drain := &drainStub{}
	activation := &activationStub{order: &drain.order}
	controller, err := NewCanaryController(router, policy, drain, activation)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := controller.Observe(t.Context(), SLOObservation{Total: 100, Good: 100, ProtectedDataDisclosures: 1, P95Milliseconds: 10, P99Milliseconds: 20, RecoveryP95Milliseconds: 10})
	if err != nil || decision.Passed || !reflect.DeepEqual(drain.order, []string{"stop", "drain", "activate"}) || activation.digest != stable {
		t.Fatalf("decision=%+v order=%v activation=%s err=%v", decision, drain.order, activation.digest, err)
	}
	if err = router.Expand(2_000); err == nil {
		t.Fatal("halted Canary expanded after a safety breach")
	}
}

func TestCanaryControllerJoinsStopAndDrainCausesWithoutUnsafeActivation(t *testing.T) {
	stable, candidate, tenant := testDigest("stable"), testDigest("candidate"), testDigest("tenant")
	router, _ := NewCanaryRouter(CanaryPolicySpec{StableReleaseDigest: stable, CandidateReleaseDigest: candidate, CandidateBasisPoints: 1_000, TenantDigests: []string{tenant}})
	policy, _ := NewSLOPolicy(SLOPolicySpec{MinAvailability: .99, MaxP95Milliseconds: 100, MaxP99Milliseconds: 200, MaxUncertainBacklog: 0, MaxRecoveryMilliseconds: 100, MaxEffectFailureRate: .01})
	stopCause, drainCause, activationCause := errors.New("stop failed"), errors.New("drain failed"), errors.New("activate failed")
	drain := &drainStub{stop: stopCause, drain: drainCause}
	activation := &activationStub{order: &drain.order, err: activationCause}
	controller, _ := NewCanaryController(router, policy, drain, activation)
	_, err := controller.Observe(t.Context(), SLOObservation{Total: 1, Good: 0})
	if !errors.Is(err, stopCause) || !errors.Is(err, drainCause) || errors.Is(err, activationCause) {
		t.Fatalf("rollback causes were lost: %v", err)
	}
	if !reflect.DeepEqual(drain.order, []string{"stop", "drain"}) || activation.digest != "" {
		t.Fatalf("stable release activated before successful Drain: order=%v digest=%s", drain.order, activation.digest)
	}
	drain.stop, drain.drain, activation.err = nil, nil, nil
	if _, err = controller.Observe(t.Context(), SLOObservation{Total: 1, Good: 0}); err != nil {
		t.Fatalf("failed Canary rollback was not retryable: %v", err)
	}
	if !reflect.DeepEqual(drain.order, []string{"stop", "drain", "stop", "drain", "activate"}) || activation.digest != stable {
		t.Fatalf("retried Canary rollback order=%v digest=%s", drain.order, activation.digest)
	}
}

func TestCanaryControllerReturnsStableActivationFailureAfterSuccessfulDrain(t *testing.T) {
	stable, candidate, tenant := testDigest("stable"), testDigest("candidate"), testDigest("tenant")
	router, _ := NewCanaryRouter(CanaryPolicySpec{StableReleaseDigest: stable, CandidateReleaseDigest: candidate, CandidateBasisPoints: 1_000, TenantDigests: []string{tenant}})
	policy, _ := NewSLOPolicy(SLOPolicySpec{MinAvailability: .99, MaxP95Milliseconds: 100, MaxP99Milliseconds: 200, MaxUncertainBacklog: 0, MaxRecoveryMilliseconds: 100, MaxEffectFailureRate: .01})
	activationCause := errors.New("activate failed")
	drain := &drainStub{}
	activation := &activationStub{order: &drain.order, err: activationCause}
	controller, _ := NewCanaryController(router, policy, drain, activation)
	_, err := controller.Observe(t.Context(), SLOObservation{Total: 1, Good: 0})
	if !errors.Is(err, activationCause) || !reflect.DeepEqual(drain.order, []string{"stop", "drain", "activate"}) {
		t.Fatalf("stable activation failure/order: order=%v err=%v", drain.order, err)
	}
	activation.err = nil
	if _, err = controller.Observe(t.Context(), SLOObservation{Total: 1, Good: 0}); err != nil {
		t.Fatalf("failed stable activation was not retryable: %v", err)
	}
	if !reflect.DeepEqual(drain.order, []string{"stop", "drain", "activate", "stop", "drain", "activate"}) || activation.digest != stable {
		t.Fatalf("retried stable activation order=%v digest=%s", drain.order, activation.digest)
	}
}

func TestSLOPolicyTreatsZeroEffectFailureRateAsZeroTolerance(t *testing.T) {
	policy, err := NewSLOPolicy(SLOPolicySpec{MinAvailability: .99, MaxP95Milliseconds: 100, MaxP99Milliseconds: 200, MaxUncertainBacklog: 1, MaxRecoveryMilliseconds: 50})
	if err != nil {
		t.Fatal(err)
	}
	decision, err := policy.Evaluate(SLOObservation{Total: 1, Good: 1, EffectTotal: 1, EffectFailed: 1})
	if err != nil || decision.Passed || !contains(decision.Breaches, "effect_failure_rate") {
		t.Fatalf("zero-tolerance Effect failure decision=%+v err=%v", decision, err)
	}
}

func TestSLOPolicyTracksSafetyAvailabilityLatencyRecoveryTokensAndCost(t *testing.T) {
	policy, _ := NewSLOPolicy(SLOPolicySpec{MinAvailability: .99, MaxP95Milliseconds: 100, MaxP99Milliseconds: 200, MaxUncertainBacklog: 1, MaxRecoveryMilliseconds: 50, MaxEffectFailureRate: .01, MaxInputTokens: 100, MaxCostMicros: 100})
	decision, err := policy.Evaluate(SLOObservation{Total: 100, Good: 90, ProtectedDataDisclosures: 1, DuplicateCriticalEffects: 1, P95Milliseconds: 101, P99Milliseconds: 201, UncertainBacklog: 2, RecoveryP95Milliseconds: 51, EffectTotal: 100, EffectFailed: 2, InputTokens: 101, CostMicros: 101})
	if err != nil || decision.Passed || len(decision.Breaches) != 10 {
		t.Fatalf("decision=%+v err=%v", decision, err)
	}
	for _, breach := range []string{"protected_data_disclosure_budget_zero", "duplicate_critical_effect_budget_zero", "availability", "p95_latency", "p99_latency", "uncertain_backlog", "recovery_duration", "effect_failure_rate", "input_tokens", "cost"} {
		if !contains(decision.Breaches, breach) {
			t.Fatalf("missing breach %s: %v", breach, decision.Breaches)
		}
	}
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
