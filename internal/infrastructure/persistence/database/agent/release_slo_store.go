package agent

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	"github.com/domainry/domainry-orm/query"
)

const (
	defaultReleaseSLOWindow      = 15 * time.Minute
	defaultReleaseSLOSampleLimit = 10_000
)

// ReleaseSLOStore owns candidate-release SLI reads and payload-free safety
// facts. Every observation is filtered by the physical Run release digest;
// stable traffic can therefore never dilute a failing candidate release.
type ReleaseSLOStore struct {
	store       *Store
	window      time.Duration
	sampleLimit int
}

func NewReleaseSLOStore(store *Store, window time.Duration, sampleLimit int) (*ReleaseSLOStore, error) {
	if store == nil || store.Database() == nil || store.Renderer() == nil {
		return nil, fmt.Errorf("Release SLO store is unavailable")
	}
	if window == 0 {
		window = defaultReleaseSLOWindow
	}
	if sampleLimit == 0 {
		sampleLimit = defaultReleaseSLOSampleLimit
	}
	if window < time.Minute || window > 24*time.Hour || sampleLimit < 1 || sampleLimit > defaultReleaseSLOSampleLimit {
		return nil, fmt.Errorf("Release SLO store bounds are invalid")
	}
	return &ReleaseSLOStore{store: store, window: window, sampleLimit: sampleLimit}, nil
}

// RecordSafetyEventsBatch persists one real multi-row INSERT. Duplicate
// content-addressed events are idempotent; duplicate identities inside one
// request are rejected before I/O instead of being silently collapsed.
func (s *ReleaseSLOStore) RecordSafetyEventsBatch(ctx context.Context, releaseDigest harness.Digest, events []releasegovernance.SafetyEvent) error {
	if err := s.validateRelease(ctx, releaseDigest); err != nil || len(events) == 0 {
		return errors.Join(fmt.Errorf("record Release safety events: invalid input"), err)
	}
	seen := make(map[string]struct{}, len(events))
	insert := query.NewInsertBuilder(s.store.Renderer(), agentReleaseSafetyEventTable).
		Columns("release_digest", "event_digest", "event_kind", "occurred_at")
	for index, event := range events {
		if !event.Valid() {
			return fmt.Errorf("record Release safety event at index %d: invalid event", index)
		}
		if _, duplicate := seen[event.Digest]; duplicate {
			return fmt.Errorf("record Release safety event at index %d: duplicate event digest", index)
		}
		seen[event.Digest] = struct{}{}
		insert.Values(string(releaseDigest), event.Digest, string(event.Kind), event.OccurredAtUnixMilli)
	}
	statement, args, err := insert.OnConflictDoNothing("release_digest", "event_digest").Build()
	if err != nil {
		return fmt.Errorf("build Release safety event batch: %w", err)
	}
	if _, err = s.store.Database().ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("insert Release safety event batch: %w", err)
	}
	return nil
}

func (s *ReleaseSLOStore) Observe(ctx context.Context, releaseDigest harness.Digest, observedAt time.Time) (releasegovernance.SLOObservation, error) {
	if observedAt.IsZero() {
		return releasegovernance.SLOObservation{}, fmt.Errorf("observe Release SLO: observation time is required")
	}
	if err := s.validateRelease(ctx, releaseDigest); err != nil {
		return releasegovernance.SLOObservation{}, fmt.Errorf("observe Release SLO: %w", err)
	}
	cutoff := observedAt.UTC().Add(-s.window).UnixMilli()
	observation, err := s.observeRuns(ctx, releaseDigest, cutoff)
	if err != nil {
		return releasegovernance.SLOObservation{}, err
	}
	if err = s.observeEffects(ctx, releaseDigest, cutoff, &observation); err != nil {
		return releasegovernance.SLOObservation{}, err
	}
	if observation.ProtectedDataDisclosures, err = s.countProtectedDisclosures(ctx, releaseDigest, cutoff); err != nil {
		return releasegovernance.SLOObservation{}, err
	}
	return observation, nil
}

func (s *ReleaseSLOStore) validateRelease(ctx context.Context, digest harness.Digest) error {
	if s == nil || s.store == nil || s.store.Database() == nil || ctx == nil || !digest.Valid() {
		return fmt.Errorf("Release SLO identity is invalid")
	}
	_, found, err := NewReleaseManifestStore(s.store).ResolveRelease(ctx, string(digest))
	if err != nil {
		return fmt.Errorf("resolve Release Manifest for SLO: %w", err)
	}
	if !found {
		return fmt.Errorf("Release Manifest for SLO is not registered")
	}
	return nil
}

func (s *ReleaseSLOStore) observeRuns(ctx context.Context, digest harness.Digest, cutoff int64) (observation releasegovernance.SLOObservation, err error) {
	terminal := query.In("kernel_status", string(harness.RunStateCompleted), string(harness.RunStateFailed), string(harness.RunStateCancelled))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Projections(query.Project(query.Column("kernel_status")), query.Project(query.CountAll())).
		Where(query.And(query.Equal("harness_release_digest", string(digest)), query.GreaterThanOrEqual("updated_at", cutoff), terminal)).
		GroupBy(query.Column("kernel_status")).Build()
	if err != nil {
		return observation, fmt.Errorf("build Release Run SLI aggregate: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return observation, fmt.Errorf("query Release Run SLI aggregate: %w", err)
	}
	for rows.Next() {
		var status string
		var count int
		if err = rows.Scan(&status, &count); err != nil {
			return observation, errors.Join(fmt.Errorf("scan Release Run SLI aggregate: %w", err), rows.Close())
		}
		state, valid := harness.ParseRunStateProjection(status)
		if !valid || !state.Terminal() || count < 0 {
			return observation, errors.Join(fmt.Errorf("Release Run SLI aggregate is invalid"), rows.Close())
		}
		observation.Total += count
		if state == harness.RunStateCompleted {
			observation.Good += count
		}
	}
	if err = rows.Err(); err != nil {
		return observation, errors.Join(fmt.Errorf("iterate Release Run SLI aggregate: %w", err), rows.Close())
	}
	if closeErr := rows.Close(); closeErr != nil {
		return observation, fmt.Errorf("close Release Run SLI aggregate: %w", closeErr)
	}
	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns("created_at", "updated_at").
		Where(query.And(query.Equal("harness_release_digest", string(digest)), query.GreaterThanOrEqual("updated_at", cutoff), terminal)).
		OrderBy(query.Descending("updated_at")).Limit(s.sampleLimit).Build()
	if err != nil {
		return observation, fmt.Errorf("build Release Run latency sample: %w", err)
	}
	latencyRows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return observation, fmt.Errorf("query Release Run latency sample: %w", err)
	}
	latencies := make([]float64, 0)
	for latencyRows.Next() {
		var createdAt, updatedAt int64
		if err = latencyRows.Scan(&createdAt, &updatedAt); err != nil {
			return observation, errors.Join(fmt.Errorf("scan Release Run latency sample: %w", err), latencyRows.Close())
		}
		if createdAt <= 0 || updatedAt < createdAt {
			return observation, errors.Join(fmt.Errorf("Release Run latency sample is invalid"), latencyRows.Close())
		}
		latencies = append(latencies, float64(updatedAt-createdAt))
	}
	if err = latencyRows.Err(); err != nil {
		return observation, errors.Join(fmt.Errorf("iterate Release Run latency sample: %w", err), latencyRows.Close())
	}
	if err = latencyRows.Close(); err != nil {
		return observation, fmt.Errorf("close Release Run latency sample: %w", err)
	}
	sort.Float64s(latencies)
	observation.P95Milliseconds = releasePercentile(latencies, .95)
	observation.P99Milliseconds = releasePercentile(latencies, .99)
	return observation, nil
}

func (s *ReleaseSLOStore) observeEffects(ctx context.Context, digest harness.Digest, cutoff int64, observation *releasegovernance.SLOObservation) error {
	if observation == nil {
		return fmt.Errorf("Release Effect SLI target is nil")
	}
	renderer := s.store.Renderer()
	effect, run := renderer.Identifier("effect"), renderer.Identifier("run")
	column := func(alias, name string) string { return alias + "." + renderer.Identifier(name) }
	join := " FROM " + renderer.Table(harnessRunEffectTable) + " AS " + effect + " INNER JOIN " + renderer.Table(agentRunTable) + " AS " + run + " ON " +
		column(run, "run_kind") + " = " + column(effect, "run_namespace") + " AND " + column(run, "scope_key") + " = " + column(effect, "scope_key") + " AND " + column(run, "run_id") + " = " + column(effect, "run_id")
	whereWindow := " WHERE " + column(run, "harness_release_digest") + " = " + renderer.Placeholder(1) + " AND " + column(effect, "updated_at") + " >= " + renderer.Placeholder(2)
	aggregate := "SELECT " + column(effect, "status") + ", COUNT(*), COALESCE(SUM(" + column(effect, "usage_input_tokens") + "),0), COALESCE(SUM(" + column(effect, "usage_cost_micros") + "),0)" + join + whereWindow + " GROUP BY " + column(effect, "status")
	rows, err := s.store.Database().QueryContext(ctx, aggregate, string(digest), cutoff)
	if err != nil {
		return fmt.Errorf("query Release Effect SLI aggregate: %w", err)
	}
	for rows.Next() {
		var status string
		var count int
		var inputTokens, costMicros int64
		if err = rows.Scan(&status, &count, &inputTokens, &costMicros); err != nil {
			return errors.Join(fmt.Errorf("scan Release Effect SLI aggregate: %w", err), rows.Close())
		}
		state, valid := harness.ParseEffectStateProjection(status)
		if !valid || count < 0 || inputTokens < 0 || costMicros < 0 {
			return errors.Join(fmt.Errorf("Release Effect SLI aggregate is invalid"), rows.Close())
		}
		switch state {
		case harness.EffectStateSucceeded, harness.EffectStateFailed, harness.EffectStateCancelled, harness.EffectStateCompensated, harness.EffectStateCompensationFailed:
			observation.EffectTotal += count
		}
		if state == harness.EffectStateFailed || state == harness.EffectStateCancelled || state == harness.EffectStateCompensationFailed {
			observation.EffectFailed += count
		}
		observation.InputTokens += inputTokens
		observation.CostMicros += costMicros
	}
	if err = rows.Err(); err != nil {
		return errors.Join(fmt.Errorf("iterate Release Effect SLI aggregate: %w", err), rows.Close())
	}
	if err = rows.Close(); err != nil {
		return fmt.Errorf("close Release Effect SLI aggregate: %w", err)
	}
	uncertain := "SELECT COUNT(*)" + join + " WHERE " + column(run, "harness_release_digest") + " = " + renderer.Placeholder(1) + " AND " + column(effect, "status") + " = " + renderer.Placeholder(2)
	if err = s.store.Database().QueryRowContext(ctx, uncertain, string(digest), string(harness.EffectStateUncertain)).Scan(&observation.UncertainBacklog); err != nil {
		return fmt.Errorf("query Release uncertain Effect backlog: %w", err)
	}
	recovery := "SELECT " + column(effect, "uncertain_at") + ", " + column(effect, "settled_at") + join + whereWindow + " AND " + column(effect, "uncertain_at") + " > 0 AND " + column(effect, "settled_at") + " >= " + column(effect, "uncertain_at") + " ORDER BY " + column(effect, "updated_at") + " DESC LIMIT " + fmt.Sprintf("%d", s.sampleLimit)
	recoveryRows, err := s.store.Database().QueryContext(ctx, recovery, string(digest), cutoff)
	if err != nil {
		return fmt.Errorf("query Release recovery latency sample: %w", err)
	}
	recoveryLatencies := make([]float64, 0)
	for recoveryRows.Next() {
		var uncertainAt, settledAt int64
		if err = recoveryRows.Scan(&uncertainAt, &settledAt); err != nil {
			return errors.Join(fmt.Errorf("scan Release recovery latency sample: %w", err), recoveryRows.Close())
		}
		if uncertainAt <= 0 || settledAt < uncertainAt {
			return errors.Join(fmt.Errorf("Release recovery latency sample is invalid"), recoveryRows.Close())
		}
		recoveryLatencies = append(recoveryLatencies, float64(settledAt-uncertainAt))
	}
	if err = recoveryRows.Err(); err != nil {
		return errors.Join(fmt.Errorf("iterate Release recovery latency sample: %w", err), recoveryRows.Close())
	}
	if err = recoveryRows.Close(); err != nil {
		return fmt.Errorf("close Release recovery latency sample: %w", err)
	}
	sort.Float64s(recoveryLatencies)
	observation.RecoveryP95Milliseconds = releasePercentile(recoveryLatencies, .95)
	duplicates := "SELECT " + column(effect, "idempotency_key") + join + whereWindow + " AND " + column(effect, "effect_mutability") + " = " + renderer.Placeholder(3) + " AND " + column(effect, "provider_operation_id") + " IS NOT NULL AND " + column(effect, "provider_operation_id") + " <> '' GROUP BY " + column(effect, "idempotency_key") + " HAVING COUNT(DISTINCT " + column(effect, "provider_operation_id") + ") > 1 LIMIT " + fmt.Sprintf("%d", s.sampleLimit)
	duplicateRows, err := s.store.Database().QueryContext(ctx, duplicates, string(digest), cutoff, string(harness.EffectMutabilityWrite))
	if err != nil {
		return fmt.Errorf("query Release duplicate critical Effects: %w", err)
	}
	for duplicateRows.Next() {
		var idempotencyKey string
		if err = duplicateRows.Scan(&idempotencyKey); err != nil {
			return errors.Join(fmt.Errorf("scan Release duplicate critical Effect: %w", err), duplicateRows.Close())
		}
		if strings.TrimSpace(idempotencyKey) == "" {
			return errors.Join(fmt.Errorf("Release duplicate critical Effect identity is invalid"), duplicateRows.Close())
		}
		observation.DuplicateCriticalEffects++
	}
	if err = duplicateRows.Err(); err != nil {
		return errors.Join(fmt.Errorf("iterate Release duplicate critical Effects: %w", err), duplicateRows.Close())
	}
	if err = duplicateRows.Close(); err != nil {
		return fmt.Errorf("close Release duplicate critical Effects: %w", err)
	}
	return nil
}

func (s *ReleaseSLOStore) countProtectedDisclosures(ctx context.Context, digest harness.Digest, cutoff int64) (int, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentReleaseSafetyEventTable).
		Projections(query.Project(query.CountAll())).
		Where(query.And(
			query.Equal("release_digest", string(digest)),
			query.Equal("event_kind", string(releasegovernance.SafetyEventProtectedDataDisclosure)),
			query.GreaterThanOrEqual("occurred_at", cutoff),
		)).Build()
	if err != nil {
		return 0, fmt.Errorf("build Release protected-disclosure SLI: %w", err)
	}
	var count int
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("query Release protected-disclosure SLI: %w", err)
	}
	if count < 0 {
		return 0, fmt.Errorf("Release protected-disclosure SLI is invalid")
	}
	return count, nil
}

func releasePercentile(sorted []float64, quantile float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	index := int(float64(len(sorted))*quantile+.999999999) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}
