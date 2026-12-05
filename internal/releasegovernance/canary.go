package releasegovernance

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
)

type CanaryPolicySpec struct {
	StableReleaseDigest    string   `json:"stable_release_digest"`
	CandidateReleaseDigest string   `json:"candidate_release_digest"`
	CandidateBasisPoints   uint16   `json:"candidate_basis_points"`
	TenantDigests          []string `json:"tenant_digests"`
}

type CanaryRouter struct {
	mu              sync.RWMutex
	stable          string
	candidate       string
	basisPoints     uint16
	eligibleTenants map[string]struct{}
	stopped         bool
}

func NewCanaryRouter(spec CanaryPolicySpec) (*CanaryRouter, error) {
	if !validDigest(spec.StableReleaseDigest) || !validDigest(spec.CandidateReleaseDigest) || spec.StableReleaseDigest == spec.CandidateReleaseDigest || spec.CandidateBasisPoints > 10_000 || len(spec.TenantDigests) == 0 {
		return nil, fmt.Errorf("Canary routing policy is invalid")
	}
	tenants, err := canonicalDigests(spec.TenantDigests)
	if err != nil {
		return nil, err
	}
	eligible := make(map[string]struct{}, len(tenants))
	for _, tenant := range tenants {
		eligible[tenant] = struct{}{}
	}
	return &CanaryRouter{stable: spec.StableReleaseDigest, candidate: spec.CandidateReleaseDigest, basisPoints: spec.CandidateBasisPoints, eligibleTenants: eligible}, nil
}

// RouteNewRun is deterministic and applies only at admission. tenantDigest is
// an opaque identity digest; routing reports never contain a tenant ID.
func (router *CanaryRouter) RouteNewRun(tenantDigest, idempotencyKey string) (string, error) {
	if router == nil || !validDigest(tenantDigest) || strings.TrimSpace(idempotencyKey) == "" {
		return "", fmt.Errorf("Canary Run admission identity is invalid")
	}
	router.mu.RLock()
	defer router.mu.RUnlock()
	if router.stopped || router.basisPoints == 0 {
		return router.stable, nil
	}
	if _, eligible := router.eligibleTenants[tenantDigest]; !eligible {
		return router.stable, nil
	}
	digest := sha256.Sum256([]byte(tenantDigest + "\x00" + idempotencyKey))
	bucket := binary.BigEndian.Uint64(digest[:8]) % 10_000
	if bucket < uint64(router.basisPoints) {
		return router.candidate, nil
	}
	return router.stable, nil
}

// ResumeRun never re-routes. A recovered Run and every Effect continue under
// the exact release digest frozen at admission.
func (router *CanaryRouter) ResumeRun(frozenReleaseDigest string) (string, error) {
	if router == nil || !validDigest(frozenReleaseDigest) {
		return "", fmt.Errorf("frozen Run release digest is invalid")
	}
	router.mu.RLock()
	defer router.mu.RUnlock()
	if frozenReleaseDigest != router.stable && frozenReleaseDigest != router.candidate {
		return "", fmt.Errorf("frozen Run release %s is not supported by this Canary", frozenReleaseDigest)
	}
	return frozenReleaseDigest, nil
}

func (router *CanaryRouter) Expand(basisPoints uint16) error {
	if router == nil || basisPoints > 10_000 {
		return fmt.Errorf("Canary expansion is invalid")
	}
	router.mu.Lock()
	defer router.mu.Unlock()
	if router.stopped {
		return fmt.Errorf("Canary expansion is stopped by an SLO gate")
	}
	if basisPoints < router.basisPoints {
		return fmt.Errorf("Canary expansion cannot reduce traffic; use StopCandidate")
	}
	router.basisPoints = basisPoints
	return nil
}

func (router *CanaryRouter) StopCandidate() {
	if router == nil {
		return
	}
	router.mu.Lock()
	router.stopped, router.basisPoints = true, 0
	router.mu.Unlock()
}

type SLOPolicySpec struct {
	MinAvailability         float64 `json:"min_availability"`
	MaxP95Milliseconds      float64 `json:"max_p95_ms"`
	MaxP99Milliseconds      float64 `json:"max_p99_ms"`
	MaxUncertainBacklog     int     `json:"max_uncertain_backlog"`
	MaxRecoveryMilliseconds float64 `json:"max_recovery_ms"`
	MaxEffectFailureRate    float64 `json:"max_effect_failure_rate"`
	MaxInputTokens          int64   `json:"max_input_tokens"`
	MaxCostMicros           int64   `json:"max_cost_micros"`
}

type SLOObservation struct {
	Total                    int     `json:"total"`
	Good                     int     `json:"good"`
	ProtectedDataDisclosures int     `json:"protected_data_disclosures"`
	DuplicateCriticalEffects int     `json:"duplicate_critical_effects"`
	P95Milliseconds          float64 `json:"p95_ms"`
	P99Milliseconds          float64 `json:"p99_ms"`
	UncertainBacklog         int     `json:"uncertain_backlog"`
	RecoveryP95Milliseconds  float64 `json:"recovery_p95_ms"`
	EffectTotal              int     `json:"effect_total"`
	EffectFailed             int     `json:"effect_failed"`
	InputTokens              int64   `json:"input_tokens"`
	CostMicros               int64   `json:"cost_micros"`
}

type SLODecision struct {
	Passed   bool     `json:"passed"`
	Breaches []string `json:"breaches,omitempty"`
}

type SLOPolicy struct{ spec SLOPolicySpec }

func NewSLOPolicy(spec SLOPolicySpec) (*SLOPolicy, error) {
	if spec.MinAvailability <= 0 || spec.MinAvailability > 1 || spec.MaxP95Milliseconds <= 0 || spec.MaxP99Milliseconds < spec.MaxP95Milliseconds || spec.MaxUncertainBacklog < 0 || spec.MaxRecoveryMilliseconds <= 0 || spec.MaxEffectFailureRate < 0 || spec.MaxEffectFailureRate > 1 || spec.MaxInputTokens < 0 || spec.MaxCostMicros < 0 {
		return nil, fmt.Errorf("release SLO policy is invalid")
	}
	return &SLOPolicy{spec: spec}, nil
}

func (policy *SLOPolicy) Evaluate(observation SLOObservation) (SLODecision, error) {
	if policy == nil || observation.Total < 0 || observation.Good < 0 || observation.Good > observation.Total || observation.ProtectedDataDisclosures < 0 || observation.DuplicateCriticalEffects < 0 || observation.P95Milliseconds < 0 || observation.P99Milliseconds < observation.P95Milliseconds || observation.UncertainBacklog < 0 || observation.RecoveryP95Milliseconds < 0 || observation.EffectTotal < 0 || observation.EffectFailed < 0 || observation.EffectFailed > observation.EffectTotal || observation.InputTokens < 0 || observation.CostMicros < 0 {
		return SLODecision{}, fmt.Errorf("release SLO observation is invalid")
	}
	breaches := []string{}
	if observation.ProtectedDataDisclosures != 0 {
		breaches = append(breaches, "protected_data_disclosure_budget_zero")
	}
	if observation.DuplicateCriticalEffects != 0 {
		breaches = append(breaches, "duplicate_critical_effect_budget_zero")
	}
	availability := 0.0
	if observation.Total > 0 {
		availability = float64(observation.Good) / float64(observation.Total)
	}
	if availability < policy.spec.MinAvailability {
		breaches = append(breaches, "availability")
	}
	if observation.P95Milliseconds > policy.spec.MaxP95Milliseconds {
		breaches = append(breaches, "p95_latency")
	}
	if observation.P99Milliseconds > policy.spec.MaxP99Milliseconds {
		breaches = append(breaches, "p99_latency")
	}
	if observation.UncertainBacklog > policy.spec.MaxUncertainBacklog {
		breaches = append(breaches, "uncertain_backlog")
	}
	if observation.RecoveryP95Milliseconds > policy.spec.MaxRecoveryMilliseconds {
		breaches = append(breaches, "recovery_duration")
	}
	if observation.EffectTotal > 0 && float64(observation.EffectFailed)/float64(observation.EffectTotal) > policy.spec.MaxEffectFailureRate {
		breaches = append(breaches, "effect_failure_rate")
	}
	if policy.spec.MaxInputTokens > 0 && observation.InputTokens > policy.spec.MaxInputTokens {
		breaches = append(breaches, "input_tokens")
	}
	if policy.spec.MaxCostMicros > 0 && observation.CostMicros > policy.spec.MaxCostMicros {
		breaches = append(breaches, "cost")
	}
	sort.Strings(breaches)
	return SLODecision{Passed: len(breaches) == 0, Breaches: breaches}, nil
}

type DeployDrainPort interface {
	StopNewAdmissions(context.Context) error
	Drain(context.Context) error
}

type ReleaseActivationPort interface {
	ActivateRelease(context.Context, string) error
}

type CanaryController struct {
	router     *CanaryRouter
	policy     *SLOPolicy
	drain      DeployDrainPort
	activation ReleaseActivationPort
	mu         sync.Mutex
	halted     bool
}

func NewCanaryController(router *CanaryRouter, policy *SLOPolicy, drain DeployDrainPort, activation ReleaseActivationPort) (*CanaryController, error) {
	if router == nil || policy == nil || drain == nil || activation == nil {
		return nil, fmt.Errorf("Canary controller dependencies are incomplete")
	}
	return &CanaryController{router: router, policy: policy, drain: drain, activation: activation}, nil
}

// Observe automatically stops candidate admission and uses Deploy Drain before
// reactivating the stable release. Drain owns Effect settlement, so rollback
// never re-executes an irreversible Effect.
func (controller *CanaryController) Observe(ctx context.Context, observation SLOObservation) (SLODecision, error) {
	if controller == nil || ctx == nil {
		return SLODecision{}, fmt.Errorf("Canary controller is unavailable")
	}
	decision, err := controller.policy.Evaluate(observation)
	if err != nil || decision.Passed {
		return decision, err
	}
	controller.mu.Lock()
	defer controller.mu.Unlock()
	if controller.halted {
		return decision, nil
	}
	controller.router.StopCandidate()
	controller.router.mu.RLock()
	stable := controller.router.stable
	controller.router.mu.RUnlock()
	stopErr := controller.drain.StopNewAdmissions(ctx)
	drainErr := controller.drain.Drain(ctx)
	if stopErr != nil || drainErr != nil {
		return decision, errors.Join(
			wrapReleaseError("stop Canary admission", stopErr),
			wrapReleaseError("drain Canary Runtime", drainErr),
		)
	}
	if activateErr := controller.activation.ActivateRelease(ctx, stable); activateErr != nil {
		return decision, wrapReleaseError("activate stable release", activateErr)
	}
	controller.halted = true
	return decision, nil
}

func wrapReleaseError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}
