package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

// ReleaseCanaryEvaluation keeps the physical observation beside the decision
// that acted on it. Callers can persist or log the complete failure evidence
// even when Drain or stable activation returns an error.
type ReleaseCanaryEvaluation struct {
	ReleaseDigest string                           `json:"release_digest"`
	ObservedAt    time.Time                        `json:"observed_at"`
	Observation   releasegovernance.SLOObservation `json:"observation"`
	Decision      releasegovernance.SLODecision    `json:"decision"`
}

// ReleaseCanaryMonitor connects PostgreSQL physical SLI reads to the Canary
// control object. One evaluation performs bounded, set-based observations and
// one policy/control transition; it never scans payload JSON.
type ReleaseCanaryMonitor struct {
	candidate  harness.Digest
	source     *ReleaseSLOStore
	controller *releasegovernance.CanaryController
}

func NewReleaseCanaryMonitor(candidate harness.Digest, source *ReleaseSLOStore, controller *releasegovernance.CanaryController) (*ReleaseCanaryMonitor, error) {
	if !candidate.Valid() || source == nil || controller == nil {
		return nil, fmt.Errorf("Release Canary monitor dependencies are incomplete")
	}
	return &ReleaseCanaryMonitor{candidate: candidate, source: source, controller: controller}, nil
}

func (monitor *ReleaseCanaryMonitor) Evaluate(ctx context.Context, observedAt time.Time) (ReleaseCanaryEvaluation, error) {
	if monitor == nil || monitor.source == nil || monitor.controller == nil || ctx == nil || observedAt.IsZero() {
		return ReleaseCanaryEvaluation{}, fmt.Errorf("evaluate Release Canary: invalid input")
	}
	evaluation := ReleaseCanaryEvaluation{ReleaseDigest: string(monitor.candidate), ObservedAt: observedAt.UTC()}
	observation, err := monitor.source.Observe(ctx, monitor.candidate, observedAt)
	if err != nil {
		return evaluation, fmt.Errorf("observe candidate physical SLI: %w", err)
	}
	evaluation.Observation = observation
	decision, err := monitor.controller.Observe(ctx, observation)
	evaluation.Decision = decision
	if err != nil {
		return evaluation, fmt.Errorf("apply candidate SLO decision: %w", err)
	}
	return evaluation, nil
}
