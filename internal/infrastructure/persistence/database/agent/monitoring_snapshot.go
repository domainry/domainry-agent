package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	"github.com/domainry/domainry-orm/query"
)

const monitoringTenantGroupLimit = 10000
const monitoringWorkLedgerLimit = 1000
const monitoringWorkReservationLimit = monitoringWorkLedgerLimit * 33

// AgentMonitoringSnapshot projects only aggregate operational facts from the
// same tables and configured limits used by Agent admission and workers. It
// never returns a tenant, user, run, model, tool or payload identity.
func (s *ConversationStore) AgentMonitoringSnapshot(ctx context.Context, observedAt time.Time) (monitoringmodel.PersistenceSnapshot, error) {
	if s == nil || s.store == nil || s.store.Database() == nil {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("Agent monitoring persistence is unavailable")
	}
	if observedAt.IsZero() {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("Agent monitoring observation time is required")
	}
	observedAt = observedAt.UTC()
	snapshot := monitoringmodel.PersistenceSnapshot{
		ObservedAt: observedAt,
		Window:     monitoringmodel.CompletionWindow,
		WaitingByReason: map[string]int{
			"needs_reconciliation": 0,
			"queued":               0,
			"retry_scheduled":      0,
			"waiting_approval":     0,
			"waiting_confirmation": 0,
			"waiting_user":         0,
		},
		ModelBudgetKnown: true,
		ModelBudgetLimit: 1,
		ToolBudgetKnown:  true,
		ToolBudgetLimit:  1,
	}
	snapshot.ReadyQueueClaim = s.store.claimLatency.snapshot()
	snapshot.LeaseRecovery = s.store.leaseRuntime.snapshot()
	if limits, configured := s.conversationExecutionLimits(); configured {
		snapshot.CapacityConfigured = true
		snapshot.TenantQueueLimit = limits.MaxQueuedPerTenant
		snapshot.TenantRunningLimit = limits.MaxRunningPerTenant
	}

	runStatuses, runOldest, err := s.monitoringRunStatuses(ctx)
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	for key, count := range runStatuses {
		switch key {
		case agentRunKindConversation + ":queued", agentRunKindTask + ":" + string(agentmodel.AgentTaskRunPending):
			snapshot.WaitingByReason["queued"] += count
		case agentRunKindTask + ":" + string(agentmodel.AgentTaskRunRetryScheduled):
			snapshot.WaitingByReason["retry_scheduled"] += count
		case agentRunKindTask + ":" + string(agentmodel.AgentTaskRunWaitingApproval):
			snapshot.WaitingByReason["waiting_approval"] += count
		case agentRunKindConversation + ":waiting_confirmation":
			snapshot.WaitingByReason["waiting_confirmation"] += count
		case agentRunKindConversation + ":waiting_user":
			snapshot.WaitingByReason["waiting_user"] += count
		case agentRunKindConversation + ":needs_reconciliation":
			snapshot.WaitingByReason["needs_reconciliation"] += count
		}
	}

	taskQueued, taskOldest, err := s.monitoringConversationTaskQueue(ctx)
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.WaitingByReason["queued"] += taskQueued
	oldestMillis := oldestPositive(runOldest, taskOldest)
	for _, count := range snapshot.WaitingByReason {
		snapshot.QueueDepth += count
	}
	if snapshot.QueueDepth > 0 && oldestMillis > 0 && oldestMillis <= observedAt.UnixMilli() {
		snapshot.OldestQueuedAge = observedAt.Sub(time.UnixMilli(oldestMillis).UTC())
	}

	snapshot.LiveRunning, err = s.monitoringLiveRunning(ctx, observedAt)
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	queuedByTenant, err := s.monitoringTenantCounts(ctx, agentRunTable,
		query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("status", "queued")), "tenant_id")
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	queuedTasksByTenant, err := s.monitoringTenantCounts(ctx, conversationTaskTable,
		query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("status", agentsdk.ConversationTaskStatusQueued)), "tenant_key")
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	for tenant, count := range queuedTasksByTenant {
		queuedByTenant[tenant] += count
	}
	snapshot.PeakTenantQueue = peakCount(queuedByTenant)
	runningByTenant, err := s.monitoringTenantCounts(ctx, agentRunTable,
		query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("status", "running")), "tenant_id")
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.PeakTenantRunning = peakCount(runningByTenant)
	tenantSet := make(map[string]struct{}, len(queuedByTenant)+len(runningByTenant))
	for tenant := range queuedByTenant {
		tenantSet[tenant] = struct{}{}
	}
	for tenant := range runningByTenant {
		tenantSet[tenant] = struct{}{}
	}
	snapshot.Tenant = monitoringmodel.TenantSLI{Observed: len(tenantSet), PeakQueue: snapshot.PeakTenantQueue, PeakRunning: snapshot.PeakTenantRunning}

	cutoff := observedAt.Add(-snapshot.Window).UnixMilli()
	arrivals, err := s.monitoringCount(ctx, agentRunTable, query.And(
		query.In("run_kind", agentRunKindTask, agentRunKindConversation),
		query.GreaterThanOrEqual("created_at", cutoff),
	))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	goodPredicate := query.Or(
		query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("status", "completed")),
		query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("status", string(agentmodel.AgentTaskRunSucceeded))),
	)
	badPredicate := query.Or(
		query.And(agentRunKindPredicate(agentRunKindConversation), query.In("status", "failed", "cancelled")),
		query.And(agentRunKindPredicate(agentRunKindTask), query.In("status",
			string(agentmodel.AgentTaskRunManualReview), string(agentmodel.AgentTaskRunRejected), string(agentmodel.AgentTaskRunNoResult),
			string(agentmodel.AgentTaskRunFailed), string(agentmodel.AgentTaskRunCancelled), string(agentmodel.AgentTaskRunDeadLetter))),
	)
	snapshot.CompletionGood, err = s.monitoringCount(ctx, agentRunTable, query.And(goodPredicate, query.GreaterThanOrEqual("updated_at", cutoff)))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.CompletionBad, err = s.monitoringCount(ctx, agentRunTable, query.And(badPredicate, query.GreaterThanOrEqual("updated_at", cutoff)))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.CompletionTotal = snapshot.CompletionGood + snapshot.CompletionBad
	snapshot.RunLatency, err = s.monitoringRunLatency(ctx, cutoff, query.Or(goodPredicate, badPredicate))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	seconds := snapshot.Window.Seconds()
	snapshot.ArrivalRate = float64(arrivals) / seconds
	snapshot.CompletionRate = float64(snapshot.CompletionTotal) / seconds

	if err := s.monitoringModelBudget(ctx, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	if err := s.monitoringHarnessBudgets(ctx, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	if err := s.monitoringHarnessEffectSLI(ctx, cutoff, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.ReconciliationBacklog.Effects = snapshot.Effect.UncertainBacklog
	if err := s.monitoringMemorySLI(ctx, cutoff, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	if err := s.monitoringCompactionSLI(ctx, cutoff, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	if err := s.monitoringReleaseQualitySLI(ctx, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	if err = s.monitoringRuntimeStateSLI(ctx, observedAt, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	if err = s.monitoringDatabaseSLI(ctx, &snapshot); err != nil {
		return monitoringmodel.PersistenceSnapshot{}, err
	}
	snapshot.UnsettledEffects, err = s.monitoringCount(ctx, harnessRunEffectTable, query.In("status",
		string(harness.EffectStatePrepared), string(harness.EffectStateExecuting), string(harness.EffectStateUncertain),
		string(harness.EffectStateCompensationPending), string(harness.EffectStateCompensating),
	))
	if err != nil {
		return monitoringmodel.PersistenceSnapshot{}, fmt.Errorf("count unsettled Harness Effects for drain: %w", err)
	}
	return snapshot, nil
}

type monitoringSQLDatabaseStats interface {
	Stats() sql.DBStats
}

func (s *ConversationStore) monitoringDatabaseSLI(ctx context.Context, snapshot *monitoringmodel.PersistenceSnapshot) error {
	if snapshot == nil || s == nil || s.store == nil || s.store.Database() == nil {
		return fmt.Errorf("Agent monitoring database target is required")
	}
	if database, ok := s.store.Database().(monitoringSQLDatabaseStats); ok {
		stats := database.Stats()
		snapshot.Database.PoolKnown = true
		snapshot.Database.PoolMaxOpen = stats.MaxOpenConnections
		snapshot.Database.PoolOpen = stats.OpenConnections
		snapshot.Database.PoolInUse = stats.InUse
		snapshot.Database.PoolIdle = stats.Idle
		snapshot.Database.PoolWaitCount = stats.WaitCount
		snapshot.Database.PoolWaitDuration = stats.WaitDuration
	}
	observer, ok := s.store.DatabaseEngine().(agentdriver.DatabaseRuntimeObserver)
	if !ok {
		return nil
	}
	stats, err := observer.ObserveDatabaseRuntime(ctx, s.store.Database())
	if err != nil {
		return err
	}
	if stats.LockWaiters < 0 || stats.LongestLockWait < 0 {
		return fmt.Errorf("Agent monitoring database lock stats are invalid")
	}
	snapshot.Database.LockKnown = true
	snapshot.Database.LockWaiters = stats.LockWaiters
	snapshot.Database.LongestLockWait = stats.LongestLockWait
	return nil
}

// monitoringReleaseQualitySLI reads the active Release and its immutable
// quality attestation in one bounded join. It returns no release or model
// identifiers to the monitoring boundary.
func (s *ConversationStore) monitoringReleaseQualitySLI(ctx context.Context, snapshot *monitoringmodel.PersistenceSnapshot) (returnErr error) {
	if snapshot == nil {
		return fmt.Errorf("Agent monitoring Release quality target is required")
	}
	renderer := s.store.Renderer()
	controlAlias, qualityAlias := renderer.Identifier("control"), renderer.Identifier("quality")
	qualified := func(alias, column string) string { return alias + "." + renderer.Identifier(column) }
	projections := make([]string, 1, len(releaseQualityColumns))
	projections[0] = qualified(controlAlias, "release_digest")
	for _, column := range releaseQualityColumns[:len(releaseQualityColumns)-1] {
		projections = append(projections, qualified(qualityAlias, column))
	}
	statement := "SELECT " + strings.Join(projections, ",") +
		" FROM " + renderer.Table(agentReleaseControlTable) + " AS " + controlAlias +
		" LEFT JOIN " + renderer.Table(agentReleaseQualityTable) + " AS " + qualityAlias + " ON " +
		qualified(qualityAlias, "release_digest") + " = " + qualified(controlAlias, "release_digest") +
		" WHERE " + qualified(controlAlias, "active") + " = TRUE ORDER BY " + qualified(controlAlias, "updated_at") + " DESC LIMIT 2"
	rows, err := s.store.Database().QueryContext(ctx, statement)
	if err != nil {
		return fmt.Errorf("query active Release quality SLI: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	count := 0
	for rows.Next() {
		count++
		var controlRelease string
		var attestationDigest, releaseDigest sql.NullString
		var development, holdout, gate sql.NullString
		var cacheDevelopment, cacheHoldout, memoryDevelopment, memoryHoldout sql.NullString
		var compactionDevelopment, compactionHoldout sql.NullString
		var modelFamilies sql.NullInt64
		var providerCache, memory, compaction, overall sql.NullBool
		if err = rows.Scan(
			&controlRelease, &attestationDigest, &releaseDigest, &development, &holdout, &gate,
			&cacheDevelopment, &cacheHoldout, &memoryDevelopment, &memoryHoldout,
			&compactionDevelopment, &compactionHoldout, &modelFamilies, &providerCache, &memory, &compaction, &overall,
		); err != nil {
			return fmt.Errorf("scan active Release quality SLI: %w", err)
		}
		if count > 1 {
			return fmt.Errorf("multiple active Releases violate the monitoring quality invariant")
		}
		snapshot.Release.Active = true
		stringsPresent := []sql.NullString{attestationDigest, releaseDigest, development, holdout, gate, cacheDevelopment, cacheHoldout, memoryDevelopment, memoryHoldout, compactionDevelopment, compactionHoldout}
		known, missing := modelFamilies.Valid && providerCache.Valid && memory.Valid && compaction.Valid && overall.Valid, !modelFamilies.Valid && !providerCache.Valid && !memory.Valid && !compaction.Valid && !overall.Valid
		for _, value := range stringsPresent {
			known = known && value.Valid
			missing = missing && !value.Valid
		}
		if !known && !missing {
			return fmt.Errorf("active Release quality physical projection is partial")
		}
		if missing {
			continue
		}
		if modelFamilies.Int64 < 1 || modelFamilies.Int64 > int64(^uint(0)>>1) {
			return fmt.Errorf("active Release quality model-family count is invalid")
		}
		if releaseDigest.String != controlRelease {
			return fmt.Errorf("active Release quality ownership is invalid")
		}
		spec := releasegovernance.ReleaseQualitySpec{
			Version:       releasegovernance.ReleaseQualityAttestationVersion,
			ReleaseDigest: releaseDigest.String,
			EvaluationReports: releasegovernance.EvaluationReports{
				Development: development.String, Holdout: holdout.String, Gate: gate.String,
				ProviderCacheDevelopment: cacheDevelopment.String, ProviderCacheHoldout: cacheHoldout.String,
				MemoryDevelopment: memoryDevelopment.String, MemoryHoldout: memoryHoldout.String,
				CompactionDevelopment: compactionDevelopment.String, CompactionHoldout: compactionHoldout.String,
			},
			ModelFamilies: int(modelFamilies.Int64), ProviderCachePassed: providerCache.Bool, MemoryPassed: memory.Bool,
			CompactionPassed: compaction.Bool, OverallPassed: overall.Bool,
		}
		if err = releasegovernance.ValidateReleaseQualityProjection(attestationDigest.String, spec); err != nil {
			return fmt.Errorf("validate active Release quality SLI: %w", err)
		}
		snapshot.Release.Known = true
		snapshot.Release.ModelFamilies = int(modelFamilies.Int64)
		snapshot.Release.ProviderCachePassed = providerCache.Bool
		snapshot.Release.MemoryPassed = memory.Bool
		snapshot.Release.CompactionPassed = compaction.Bool
		snapshot.Release.OverallPassed = overall.Bool
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate active Release quality SLI: %w", err)
	}
	return nil
}

// monitoringRuntimeStateSLI uses the same physical predicates as the three
// Ready Queue claim paths. One aggregate query reports claimable work, expired
// leases, scheduled retries, and active Harness Runs without loading payloads.
func (s *ConversationStore) monitoringRuntimeStateSLI(ctx context.Context, observedAt time.Time, snapshot *monitoringmodel.PersistenceSnapshot) error {
	if snapshot == nil || observedAt.IsZero() {
		return fmt.Errorf("Agent monitoring runtime-state target is required")
	}
	statement, args, err := s.monitoringRuntimeStateStatement(observedAt)
	if err != nil {
		return err
	}
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(
		&snapshot.ActiveHarnessRuns, &snapshot.ReadyRuns, &snapshot.StaleLeases, &snapshot.RetryScheduledRuns,
		&snapshot.ProjectionDrift.Runs, &snapshot.ProjectionDrift.Identity, &snapshot.ProjectionDrift.Lease, &snapshot.ProjectionDrift.KernelState,
		&snapshot.ReconciliationBacklog.KernelRuns, &snapshot.ReconciliationBacklog.TaskDeliveries,
	); err != nil {
		return fmt.Errorf("query runtime-state SLI aggregates: %w", err)
	}
	if snapshot.ActiveHarnessRuns < 0 || snapshot.ReadyRuns < 0 || snapshot.StaleLeases < 0 || snapshot.RetryScheduledRuns < 0 ||
		snapshot.ProjectionDrift.Runs < 0 || snapshot.ProjectionDrift.Identity < 0 || snapshot.ProjectionDrift.Lease < 0 || snapshot.ProjectionDrift.KernelState < 0 ||
		snapshot.ReconciliationBacklog.KernelRuns < 0 || snapshot.ReconciliationBacklog.TaskDeliveries < 0 {
		return fmt.Errorf("runtime-state SLI aggregate is invalid")
	}
	return nil
}

func (s *ConversationStore) monitoringRuntimeStateStatement(observedAt time.Time) (string, []any, error) {
	if s == nil || s.store == nil || observedAt.IsZero() {
		return "", nil, fmt.Errorf("Agent monitoring runtime-state query is unavailable")
	}
	now := observedAt.UTC()
	conversationReady := query.And(
		agentRunKindPredicate(agentRunKindConversation), query.LessThanOrEqual("ready_at", now.UnixMilli()),
		query.Or(
			query.Equal("status", "queued"),
			query.And(query.Equal("status", "running"), query.LessThanOrEqual("lease_expires_at", now.UnixMilli())),
		),
	)
	ready := query.Or(agentTaskEligiblePredicate(now), conversationReady, interactiveRunEligiblePredicate(now))
	staleLease := query.And(
		query.In("run_kind", agentRunKindTask, agentRunKindConversation, agentRunKindInteractive),
		query.Equal("status", "running"), query.NotEqual("lease_owner", ""),
		query.GreaterThan("lease_expires_at", int64(0)), query.LessThanOrEqual("lease_expires_at", now.UnixMilli()),
	)
	retryScheduled := query.Or(
		query.Equal("kernel_status", string(harness.RunStateRetryScheduled)),
		query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("status", string(agentmodel.AgentTaskRunRetryScheduled))),
	)
	activeHarness := query.And(
		query.NotEqual("harness_mode", ""),
		query.In("kernel_status", string(harness.RunStateQueued), string(harness.RunStateRunning), string(harness.RunStateWaiting), string(harness.RunStateRetryScheduled)),
	)
	identityDrift, leaseDrift, kernelStateDrift := monitoringProjectionDriftPredicates()
	projectionDrift := query.Or(identityDrift, leaseDrift, kernelStateDrift)
	kernelReconciliation := query.And(
		query.Equal("kernel_status", string(harness.RunStateWaiting)),
		query.Equal("kernel_wait_state", string(harness.WaitStateReconciliation)),
	)
	taskReconciliation := query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("task_reconciliation_required", true))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Projections(
		query.Project(query.Count(query.CaseWhen(activeHarness, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(ready, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(staleLease, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(retryScheduled, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(projectionDrift, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(identityDrift, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(leaseDrift, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(kernelStateDrift, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(kernelReconciliation, query.Column("id")))),
		query.Project(query.Count(query.CaseWhen(taskReconciliation, query.Column("id")))),
	).Build()
	if err != nil {
		return "", nil, fmt.Errorf("build runtime-state SLI aggregate query: %w", err)
	}
	return statement, args, nil
}

func monitoringProjectionDriftPredicates() (identity, lease, kernelState query.Predicate) {
	identity = query.And(query.NotEqual("harness_mode", ""), query.Not(query.Or(
		query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("harness_mode", string(harness.RunModeTask))),
		query.And(agentRunKindPredicate(agentRunKindConversation), query.In("harness_mode", string(harness.RunModeInteractive), string(harness.RunModeBackground), string(harness.RunModeDelegated))),
		query.And(agentRunKindPredicate(agentRunKindInteractive), query.Equal("harness_mode", string(harness.RunModeInteractive))),
	)))
	lease = query.Not(query.And(
		query.EqualExpressions(query.Column("lease_owner"), query.Column("kernel_lease_owner")),
		query.EqualExpressions(query.Column("fencing_token"), query.Column("kernel_fencing_token")),
	))
	validKernelState := query.Or(
		query.And(
			query.Equal("kernel_status", string(harness.RunStateQueued)), query.Equal("kernel_step_state", string(harness.StepStatePending)),
			query.Equal("kernel_attempt_state", string(harness.AttemptStatePending)), query.Equal("kernel_wait_state", string(harness.WaitStateNone)),
			query.Equal("kernel_attempt_number", int64(0)), query.Equal("kernel_retry_at", int64(0)),
		),
		query.And(
			query.Equal("kernel_status", string(harness.RunStateRunning)), query.Equal("kernel_step_state", string(harness.StepStateRunning)),
			query.Equal("kernel_attempt_state", string(harness.AttemptStateRunning)), query.Equal("kernel_wait_state", string(harness.WaitStateNone)),
			query.GreaterThan("kernel_attempt_number", int64(0)), query.Equal("kernel_retry_at", int64(0)),
		),
		query.And(
			query.Equal("kernel_status", string(harness.RunStateWaiting)), query.Equal("kernel_step_state", string(harness.StepStateWaiting)),
			query.In("kernel_attempt_state", string(harness.AttemptStateRunning), string(harness.AttemptStateUncertain)), query.NotEqual("kernel_wait_state", string(harness.WaitStateNone)),
			query.GreaterThan("kernel_attempt_number", int64(0)), query.Equal("kernel_retry_at", int64(0)),
		),
		query.And(
			query.Equal("kernel_status", string(harness.RunStateRetryScheduled)), query.Equal("kernel_step_state", string(harness.StepStateRunning)),
			query.Equal("kernel_attempt_state", string(harness.AttemptStateFailed)), query.Equal("kernel_wait_state", string(harness.WaitStateNone)),
			query.GreaterThan("kernel_attempt_number", int64(0)), query.GreaterThanExpressions(query.Column("kernel_retry_at"), query.Column("kernel_updated_at")),
		),
		query.And(
			query.Equal("kernel_status", string(harness.RunStateCompleted)), query.Equal("kernel_step_state", string(harness.StepStateSucceeded)),
			query.Equal("kernel_attempt_state", string(harness.AttemptStateSucceeded)), query.Equal("kernel_wait_state", string(harness.WaitStateNone)),
			query.GreaterThan("kernel_attempt_number", int64(0)), query.Equal("kernel_retry_at", int64(0)),
		),
		query.And(
			query.Equal("kernel_status", string(harness.RunStateFailed)), query.Equal("kernel_step_state", string(harness.StepStateFailed)),
			query.Equal("kernel_attempt_state", string(harness.AttemptStateFailed)), query.Equal("kernel_wait_state", string(harness.WaitStateNone)),
			query.GreaterThan("kernel_attempt_number", int64(0)), query.Equal("kernel_retry_at", int64(0)),
		),
		query.And(
			query.Equal("kernel_status", string(harness.RunStateCancelled)), query.Equal("kernel_step_state", string(harness.StepStateCancelled)),
			query.In("kernel_attempt_state", string(harness.AttemptStateCancelled), string(harness.AttemptStateFailed)), query.Equal("kernel_wait_state", string(harness.WaitStateNone)),
			query.Equal("kernel_retry_at", int64(0)),
		),
	)
	kernelState = query.Not(validKernelState)
	return identity, lease, kernelState
}

const monitoringMemorySnapshotLimit = 10000

func (s *ConversationStore) monitoringMemorySLI(ctx context.Context, cutoff int64, snapshot *monitoringmodel.PersistenceSnapshot) error {
	if snapshot == nil {
		return fmt.Errorf("agent monitoring Memory SLI target is required")
	}
	conversationSnapshots, err := s.monitoringMemoryProjectionRows(ctx, conversationStepInputTable, conversationMemoryProjectionColumns, query.And(
		query.Equal("memory_present", true), query.GreaterThanOrEqual("memory_frozen_at", cutoff),
	))
	if err != nil {
		return fmt.Errorf("collect Conversation Memory SLI projections: %w", err)
	}
	taskSnapshots, err := s.monitoringMemoryProjectionRows(ctx, agentRunTable, []string{
		"task_memory_snapshot_id", "task_memory_content_hash", "task_memory_present", "task_memory_frozen_at",
		"task_memory_candidate_count", "task_memory_selected_count", "task_memory_selected_bytes", "task_memory_degraded",
	}, query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("task_memory_present", true), query.GreaterThanOrEqual("task_memory_frozen_at", cutoff)))
	if err != nil {
		return fmt.Errorf("collect Task Memory SLI projections: %w", err)
	}
	for id, projection := range taskSnapshots {
		if existing, duplicate := conversationSnapshots[id]; duplicate && existing != projection {
			return fmt.Errorf("memory snapshot %q has conflicting physical projections", id)
		}
		conversationSnapshots[id] = projection
	}
	for _, projection := range conversationSnapshots {
		snapshot.Memory.Queries++
		snapshot.Memory.CandidateCount += projection.CandidateCount
		snapshot.Memory.SelectedCount += projection.SelectedCount
		snapshot.Memory.SelectedBytes += projection.SelectedBytes
		if projection.SelectedCount > 0 {
			snapshot.Memory.NonEmpty++
		}
		if projection.Degraded {
			snapshot.Memory.Degraded++
		}
	}
	return s.monitoringModelMemoryEvidenceSLI(ctx, cutoff, snapshot)
}

// monitoringModelMemoryEvidenceSLI reads only narrow Effect columns. Unknown
// exact-token/adoption samples stay outside averages and rates instead of
// becoming false zeroes.
func (s *ConversationStore) monitoringModelMemoryEvidenceSLI(ctx context.Context, cutoff int64, snapshot *monitoringmodel.PersistenceSnapshot) error {
	effectColumn := func(name string) query.Expression { return query.QualifiedColumn("e", name) }
	adoptionColumn := func(name string) query.Expression { return query.QualifiedColumn("a", name) }
	tokenKnown := query.EqualValue(effectColumn("memory_selected_tokens_known"), true)
	adoptionKnown := query.EqualValue(effectColumn("memory_adoption_known"), true)
	adopted := query.And(adoptionKnown, query.GreaterThanExpression(effectColumn("memory_adopted_count"), int64(0)))
	adoptionCounts := query.NewSelectBuilder(s.store.Renderer(), agentConversationMemoryAdoptionTable).Projections(
		query.Project(query.Column("run_namespace")), query.Project(query.Column("scope_key")), query.Project(query.Column("run_id")), query.Project(query.Column("effect_id")),
		query.ProjectAs(query.CountAll(), "receipt_count"),
	).GroupBy(query.Column("run_namespace"), query.Column("scope_key"), query.Column("run_id"), query.Column("effect_id"))
	join := query.LeftJoinSubquery(adoptionCounts, "a", query.And(
		query.EqualExpressions(effectColumn("run_namespace"), adoptionColumn("run_namespace")),
		query.EqualExpressions(effectColumn("scope_key"), adoptionColumn("scope_key")),
		query.EqualExpressions(effectColumn("run_id"), adoptionColumn("run_id")),
		query.EqualExpressions(effectColumn("effect_id"), adoptionColumn("effect_id")),
	))
	missingTokenIdentity := query.Or(
		query.IsNullExpression(effectColumn("memory_model_provider")), query.IsNullExpression(effectColumn("memory_model_protocol")), query.IsNullExpression(effectColumn("memory_model_name")),
		query.IsNullExpression(effectColumn("memory_tokenizer_identity")), query.IsNullExpression(effectColumn("memory_tokenizer_version")),
		query.IsNullExpression(effectColumn("memory_full_provider_digest")), query.IsNullExpression(effectColumn("memory_baseline_provider_digest")),
	)
	tokenDrift := query.Or(
		query.And(tokenKnown, query.Or(
			missingTokenIdentity,
			query.GreaterThanExpressions(effectColumn("memory_baseline_tokens"), effectColumn("memory_full_tokens")),
			query.NotEqualExpressions(effectColumn("memory_selected_tokens"), query.Subtract(effectColumn("memory_full_tokens"), effectColumn("memory_baseline_tokens"))),
		)),
		query.And(query.Not(tokenKnown), query.Or(
			query.GreaterThanExpression(effectColumn("memory_selected_tokens"), int64(0)), query.GreaterThanExpression(effectColumn("memory_full_tokens"), int64(0)),
			query.GreaterThanExpression(effectColumn("memory_baseline_tokens"), int64(0)), query.IsNotNullExpression(effectColumn("memory_tokenizer_identity")),
		)),
	)
	receiptCount := query.Coalesce(adoptionColumn("receipt_count"), query.Value(int64(0)))
	adoptionDrift := query.Or(
		query.And(adoptionKnown, query.Or(
			query.GreaterThanExpressions(effectColumn("memory_adopted_count"), effectColumn("memory_selected_count")),
			query.NotEqualExpressions(effectColumn("memory_adopted_count"), receiptCount),
		)),
		query.And(query.Not(adoptionKnown), query.Or(
			query.GreaterThanExpression(effectColumn("memory_adopted_count"), int64(0)), query.GreaterThanExpressions(receiptCount, query.Value(int64(0))),
		)),
	)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectTable).Alias("e").Join(join).Projections(
		query.Project(query.CountAll()),
		query.Project(query.Count(query.CaseWhen(tokenKnown, effectColumn("effect_id")))),
		query.Project(query.Coalesce(query.Sum(query.CaseWhen(tokenKnown, effectColumn("memory_selected_tokens")).Else(int64(0))), query.Value(int64(0)))),
		query.Project(query.Count(query.CaseWhen(adoptionKnown, effectColumn("effect_id")))),
		query.Project(query.Count(query.CaseWhen(adopted, effectColumn("effect_id")))),
		query.Project(query.Coalesce(query.Sum(query.CaseWhen(adoptionKnown, effectColumn("memory_selected_count")).Else(int64(0))), query.Value(int64(0)))),
		query.Project(query.Coalesce(query.Sum(query.CaseWhen(adoptionKnown, effectColumn("memory_adopted_count")).Else(int64(0))), query.Value(int64(0)))),
		query.Project(query.Count(query.CaseWhen(query.Or(tokenDrift, adoptionDrift), effectColumn("effect_id")))),
	).Where(query.And(
		query.EqualValue(effectColumn("effect_kind"), string(harness.EffectKindModel)), query.EqualValue(effectColumn("memory_context_present"), true),
		query.GreaterThanOrEqualValue(effectColumn("settled_at"), cutoff),
	)).Build()
	if err != nil {
		return fmt.Errorf("build Model Memory evidence SLI query: %w", err)
	}
	var physicalDrift int
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(
		&snapshot.Memory.SelectedTokenEligible, &snapshot.Memory.SelectedTokenKnown, &snapshot.Memory.SelectedTokens,
		&snapshot.Memory.AdoptionKnown, &snapshot.Memory.AdoptedQueries, &snapshot.Memory.AdoptionSelectedItems, &snapshot.Memory.AdoptedItems,
		&physicalDrift,
	); err != nil {
		return fmt.Errorf("query Model Memory evidence SLI: %w", err)
	}
	snapshot.Memory.AdoptionEligible = snapshot.Memory.SelectedTokenEligible
	if physicalDrift != 0 {
		return fmt.Errorf("Model Memory evidence physical projection drift detected for %d Effects", physicalDrift)
	}
	if snapshot.Memory.SelectedTokenKnown < 0 || snapshot.Memory.SelectedTokenKnown > snapshot.Memory.SelectedTokenEligible || snapshot.Memory.SelectedTokens < 0 ||
		snapshot.Memory.AdoptionKnown < 0 || snapshot.Memory.AdoptionKnown > snapshot.Memory.AdoptionEligible || snapshot.Memory.AdoptedQueries < 0 || snapshot.Memory.AdoptedQueries > snapshot.Memory.AdoptionKnown ||
		snapshot.Memory.AdoptionSelectedItems < 0 || snapshot.Memory.AdoptedItems < 0 || snapshot.Memory.AdoptedItems > snapshot.Memory.AdoptionSelectedItems {
		return fmt.Errorf("Model Memory evidence SLI aggregate is invalid")
	}
	return nil
}

// monitoringMemoryProjectionRows performs one bounded set read per physical
// owner table. DISTINCT removes replayed references to the same immutable
// snapshot; the in-memory merge rejects identity drift across Conversation and
// Task instead of hiding it behind an aggregate.
func (s *ConversationStore) monitoringMemoryProjectionRows(ctx context.Context, table string, columns []string, predicate query.Predicate) (out map[string]memorySnapshotPhysicalProjection, returnErr error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).
		Distinct().Columns(columns...).Where(predicate).OrderBy(query.Ascending(columns[0])).Limit(monitoringMemorySnapshotLimit + 1).Build()
	if err != nil {
		return nil, fmt.Errorf("build Memory SLI projection query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query Memory SLI projections: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	out = make(map[string]memorySnapshotPhysicalProjection)
	for rows.Next() {
		var projection memorySnapshotPhysicalProjection
		if err = rows.Scan(
			&projection.SnapshotID, &projection.ContentHash, &projection.Present, &projection.FrozenAt,
			&projection.CandidateCount, &projection.SelectedCount, &projection.SelectedBytes, &projection.Degraded,
		); err != nil {
			return nil, fmt.Errorf("scan Memory SLI projection: %w", err)
		}
		if len(out) == monitoringMemorySnapshotLimit {
			return nil, fmt.Errorf("memory SLI projection cardinality exceeds collection bound")
		}
		if !projection.Present || projection.SnapshotID == "" || projection.ContentHash == "" || projection.FrozenAt <= 0 || projection.CandidateCount < projection.SelectedCount || projection.SelectedCount < 0 || projection.SelectedBytes < 0 {
			return nil, fmt.Errorf("memory snapshot %q physical SLI projection is invalid", projection.SnapshotID)
		}
		if existing, duplicate := out[projection.SnapshotID]; duplicate && existing != projection {
			return nil, fmt.Errorf("memory snapshot %q physical SLI projection drift", projection.SnapshotID)
		}
		out[projection.SnapshotID] = projection
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Memory SLI projections: %w", err)
	}
	return out, nil
}

// monitoringCompactionSLI performs one grouped query over physical event
// columns. It never decodes event payloads and does not issue per-event I/O.
func (s *ConversationStore) monitoringCompactionSLI(ctx context.Context, cutoff int64, snapshot *monitoringmodel.PersistenceSnapshot) (returnErr error) {
	if snapshot == nil {
		return fmt.Errorf("agent monitoring Compaction SLI target is required")
	}
	toolResultEvents := query.Count(query.CaseWhen(query.GreaterThan("compaction_results", int64(0)), query.Column("id")))
	intervalEvents := query.Count(query.CaseWhen(query.GreaterThan("compaction_intervals", int64(0)), query.Column("id")))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Projections(
			query.Project(query.Column("compaction_kind")), query.Project(query.CountAll()),
			query.Project(query.Coalesce(query.Sum(query.Column("compaction_messages")), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.Column("compaction_results")), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.Column("compaction_intervals")), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.Column("compaction_before_bytes")), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.Column("compaction_after_bytes")), query.Value(0))),
			query.Project(toolResultEvents), query.Project(intervalEvents),
		).
		Where(query.And(query.Equal("item_kind", conversationItemRunEvent), query.NotEqual("compaction_kind", ""), query.GreaterThanOrEqual("created_at", cutoff))).
		GroupBy(query.Column("compaction_kind")).Build()
	if err != nil {
		return fmt.Errorf("build Compaction SLI aggregate query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Compaction SLI aggregates: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	for rows.Next() {
		var kind string
		var count, toolResults, intervals int
		var messages, results, compactedIntervals, beforeBytes, afterBytes int64
		if err = rows.Scan(&kind, &count, &messages, &results, &compactedIntervals, &beforeBytes, &afterBytes, &toolResults, &intervals); err != nil {
			return fmt.Errorf("scan Compaction SLI aggregate: %w", err)
		}
		if count < 0 || messages < 0 || results < 0 || compactedIntervals < 0 || beforeBytes < 0 || afterBytes < 0 || toolResults < 0 || intervals < 0 {
			return fmt.Errorf("Compaction SLI aggregate for kind %q is invalid", kind)
		}
		snapshot.Compaction.Total += count
		snapshot.Compaction.Messages += messages
		snapshot.Compaction.Results += results
		snapshot.Compaction.Intervals += compactedIntervals
		snapshot.Compaction.BeforeBytes += beforeBytes
		snapshot.Compaction.AfterBytes += afterBytes
		snapshot.Compaction.ToolResultEvents += toolResults
		snapshot.Compaction.IntervalEvents += intervals
		switch kind {
		case agentsdk.ConversationCompactionKindHistorySummary:
			snapshot.Compaction.HistorySummaries += count
		case agentsdk.ConversationCompactionKindHistoryRebuild:
			snapshot.Compaction.HistoryRebuilds += count
		case agentsdk.ConversationCompactionKindExecutionContext:
			snapshot.Compaction.ExecutionContexts += count
		default:
			return fmt.Errorf("Compaction SLI kind %q is invalid", kind)
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Compaction SLI aggregates: %w", err)
	}
	return nil
}

func (s *ConversationStore) monitoringRunLatency(ctx context.Context, cutoff int64, terminal query.Predicate) (latency monitoringmodel.LatencySLI, returnErr error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns("created_at", "updated_at").
		Where(query.And(terminal, query.GreaterThanOrEqual("updated_at", cutoff))).
		OrderBy(query.Descending("updated_at")).Limit(monitoringEffectSampleLimit).Build()
	if err != nil {
		return monitoringmodel.LatencySLI{}, fmt.Errorf("build Run latency sample query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return monitoringmodel.LatencySLI{}, fmt.Errorf("query Run latency samples: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	values := make([]float64, 0)
	for rows.Next() {
		var createdAt, updatedAt int64
		if err = rows.Scan(&createdAt, &updatedAt); err != nil {
			return monitoringmodel.LatencySLI{}, fmt.Errorf("scan Run latency sample: %w", err)
		}
		if updatedAt >= createdAt {
			values = append(values, float64(updatedAt-createdAt))
		}
	}
	if err = rows.Err(); err != nil {
		return monitoringmodel.LatencySLI{}, fmt.Errorf("iterate Run latency samples: %w", err)
	}
	return percentileLatency(values), nil
}

func (s *ConversationStore) monitoringRunStatuses(ctx context.Context) (map[string]int, int64, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Projections(query.Project(query.Column("run_kind")), query.Project(query.Column("status")), query.Project(query.CountAll()), query.Project(query.Min(query.Column("created_at")))).
		Where(query.In("run_kind", agentRunKindTask, agentRunKindConversation)).
		GroupBy(query.Column("run_kind"), query.Column("status")).Build()
	if err != nil {
		return nil, 0, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, 0, err
	}
	counts, oldest := map[string]int{}, int64(0)
	for rows.Next() {
		var kind, status string
		var count int
		var created int64
		if err = rows.Scan(&kind, &status, &count, &created); err != nil {
			return nil, 0, errorsJoinClose(err, rows)
		}
		counts[kind+":"+status] = count
		switch kind + ":" + status {
		case agentRunKindConversation + ":queued",
			agentRunKindConversation + ":waiting_confirmation",
			agentRunKindConversation + ":waiting_user",
			agentRunKindConversation + ":needs_reconciliation",
			agentRunKindTask + ":" + string(agentmodel.AgentTaskRunPending),
			agentRunKindTask + ":" + string(agentmodel.AgentTaskRunRetryScheduled),
			agentRunKindTask + ":" + string(agentmodel.AgentTaskRunWaitingApproval):
			oldest = oldestPositive(oldest, created)
		}
	}
	return counts, oldest, errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) monitoringConversationTaskQueue(ctx context.Context) (int, int64, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
		Projections(query.Project(query.CountAll()), query.Project(query.Min(query.Column("created_at")))).
		Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("status", agentsdk.ConversationTaskStatusQueued))).Build()
	if err != nil {
		return 0, 0, err
	}
	var count int
	var oldest *int64
	if err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count, &oldest); err != nil {
		return 0, 0, err
	}
	if oldest == nil {
		return count, 0, nil
	}
	return count, *oldest, nil
}

func (s *ConversationStore) monitoringLiveRunning(ctx context.Context, observedAt time.Time) (int, error) {
	return s.monitoringCount(ctx, agentRunTable, query.And(
		query.In("run_kind", agentRunKindTask, agentRunKindConversation),
		query.Equal("status", "running"),
		query.GreaterThan("lease_expires_at", observedAt.UnixMilli()),
	))
}

func (s *ConversationStore) monitoringTenantCounts(ctx context.Context, table string, predicate query.Predicate, column string) (map[string]int, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).
		Projections(query.Project(query.Column(column)), query.Project(query.CountAll())).
		Where(predicate).GroupBy(query.Column(column)).Limit(monitoringTenantGroupLimit + 1).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for rows.Next() {
		var tenant *string
		var count int
		if err = rows.Scan(&tenant, &count); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if tenant != nil && *tenant != "" {
			counts[*tenant] = count
		}
		if len(counts) > monitoringTenantGroupLimit {
			return nil, errorsJoinClose(fmt.Errorf("Agent monitoring tenant cardinality exceeds collection bound"), rows)
		}
	}
	return counts, errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) monitoringCount(ctx context.Context, table string, predicate query.Predicate) (int, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).
		Projections(query.Project(query.CountAll())).Where(predicate).Build()
	if err != nil {
		return 0, err
	}
	var count int
	err = s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count)
	return count, err
}

func (s *ConversationStore) monitoringModelBudget(ctx context.Context, snapshot *monitoringmodel.PersistenceSnapshot) error {
	type workKey struct {
		runtimeID, tenantID, rootID string
	}
	type workState struct {
		budget           agentsdk.ConversationWorkBudget
		usage            agentsdk.ConversationWorkUsage
		reservedInput    int64
		reservedOutput   int64
		reservedDuration int64
		reservedCost     float64
		reservations     int
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkBudgetTable).
		Columns(
			"runtime_id", "tenant_id", "root_conversation_id",
			"max_input_tokens", "max_output_tokens", "max_duration_milliseconds", "max_model_cost", "currency",
			"usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_cost", "usage_cost_known",
		).OrderBy(query.Descending("updated_at")).Limit(monitoringWorkLedgerLimit + 1).Build()
	if err != nil {
		return err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	ledgers := make(map[workKey]*workState, monitoringWorkLedgerLimit)
	count := 0
	for rows.Next() {
		count++
		if count > monitoringWorkLedgerLimit {
			snapshot.ModelBudgetKnown = false
			return rows.Close()
		}
		var key workKey
		var state workState
		var maxCost sql.NullFloat64
		var maxDurationMilliseconds int64
		if err = rows.Scan(
			&key.runtimeID, &key.tenantID, &key.rootID,
			&state.budget.MaxInputTokens, &state.budget.MaxOutputTokens, &maxDurationMilliseconds, &maxCost, &state.budget.Currency,
			&state.usage.InputTokens, &state.usage.OutputTokens, &state.usage.DurationMilliseconds, &state.usage.ModelCost, &state.usage.CostKnown,
		); err != nil {
			return errorsJoinClose(err, rows)
		}
		if maxDurationMilliseconds < 1 || maxDurationMilliseconds%1000 != 0 {
			return errorsJoinClose(fmt.Errorf("Conversation work budget monitoring projection is invalid"), rows)
		}
		state.budget.MaxDurationSeconds = maxDurationMilliseconds / 1000
		if maxCost.Valid {
			state.budget.MaxModelCost = &maxCost.Float64
		}
		ledgers[key] = &state
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return err
	}

	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationWorkReservationTable).
		Columns(
			"runtime_id", "tenant_id", "root_conversation_id",
			"input_token_upper_bound", "max_output_tokens", "max_duration_milliseconds",
			"price_input_per_million", "price_output_per_million", "price_currency",
		).Limit(monitoringWorkReservationLimit + 1).Build()
	if err != nil {
		return err
	}
	rows, err = s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	reservationCount := 0
	for rows.Next() {
		reservationCount++
		if reservationCount > monitoringWorkReservationLimit {
			snapshot.ModelBudgetKnown = false
			return rows.Close()
		}
		var key workKey
		var input, output, duration int64
		var priceInput, priceOutput sql.NullFloat64
		var priceCurrency string
		if err = rows.Scan(&key.runtimeID, &key.tenantID, &key.rootID, &input, &output, &duration, &priceInput, &priceOutput, &priceCurrency); err != nil {
			return errorsJoinClose(err, rows)
		}
		state, ok := ledgers[key]
		if !ok {
			continue
		}
		state.reservations++
		state.reservedInput += input
		state.reservedOutput += output
		state.reservedDuration += duration
		if state.budget.MaxModelCost != nil {
			if !priceInput.Valid || !priceOutput.Valid || priceCurrency != state.budget.Currency {
				state.usage.CostKnown = false
			} else {
				state.reservedCost += (float64(input)*priceInput.Float64 + float64(output)*priceOutput.Float64) / 1_000_000
			}
		}
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, state := range ledgers {
		if state.reservations == 0 {
			continue
		}
		snapshot.ModelBudgetConfigured = true
		ratios := []float64{
			float64(state.usage.InputTokens+state.reservedInput) / float64(state.budget.MaxInputTokens),
			float64(state.usage.OutputTokens+state.reservedOutput) / float64(state.budget.MaxOutputTokens),
			float64(state.usage.DurationMilliseconds+state.reservedDuration) / float64(state.budget.MaxDurationSeconds*1000),
		}
		if state.budget.MaxModelCost != nil {
			if !state.usage.CostKnown || *state.budget.MaxModelCost <= 0 {
				snapshot.ModelBudgetKnown = false
				continue
			}
			ratios = append(ratios, (state.usage.ModelCost+state.reservedCost)/(*state.budget.MaxModelCost))
		}
		for _, ratio := range ratios {
			if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 {
				snapshot.ModelBudgetKnown = false
				continue
			}
			snapshot.ModelBudgetCurrent = math.Max(snapshot.ModelBudgetCurrent, ratio)
		}
	}
	return nil
}

const monitoringHarnessBudgetLimit = 10000

type monitoringBudgetDimension struct {
	name                      string
	limit, usage, reservation int64
}

// monitoringHarnessBudgets reads the frozen per-Run budget ledger in one
// bounded set query. Model and tool capacity are kept separate because token
// and monetary limits are not interchangeable with tool call/cost-unit limits.
func (s *ConversationStore) monitoringHarnessBudgets(ctx context.Context, snapshot *monitoringmodel.PersistenceSnapshot) (returnErr error) {
	if snapshot == nil {
		return fmt.Errorf("Agent monitoring Harness budget target is required")
	}
	columns := []string{
		"kernel_budget_max_model_attempts", "kernel_budget_usage_model_attempts", "kernel_budget_reserved_model_attempts",
		"kernel_budget_max_input_tokens", "kernel_budget_usage_input_tokens", "kernel_budget_reserved_input_tokens",
		"kernel_budget_max_output_tokens", "kernel_budget_usage_output_tokens", "kernel_budget_reserved_output_tokens",
		"kernel_budget_max_cost_micros", "kernel_budget_usage_cost_micros", "kernel_budget_reserved_cost_micros",
		"kernel_budget_max_duration_ms", "kernel_budget_usage_duration_ms", "kernel_budget_reserved_duration_ms",
		"kernel_budget_max_tool_calls", "kernel_budget_usage_tool_calls", "kernel_budget_reserved_tool_calls",
		"kernel_budget_max_cost_units", "kernel_budget_usage_cost_units", "kernel_budget_reserved_cost_units",
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns(columns...).
		Where(query.And(
			query.NotEqual("harness_mode", ""),
			query.In("kernel_status", string(harness.RunStateQueued), string(harness.RunStateRunning), string(harness.RunStateWaiting), string(harness.RunStateRetryScheduled)),
		)).
		OrderBy(query.Descending("kernel_updated_at")).Limit(monitoringHarnessBudgetLimit + 1).Build()
	if err != nil {
		return fmt.Errorf("build Harness budget monitoring query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Harness budget monitoring projection: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	count := 0
	var values [21]int64
	targets := make([]any, len(values))
	for index := range values {
		targets[index] = &values[index]
	}
	for rows.Next() {
		count++
		if count > monitoringHarnessBudgetLimit {
			snapshot.ModelBudgetConfigured, snapshot.ToolBudgetConfigured = true, true
			snapshot.ModelBudgetKnown, snapshot.ToolBudgetKnown = false, false
			return nil
		}
		if err = rows.Scan(targets...); err != nil {
			return fmt.Errorf("scan Harness budget monitoring projection: %w", err)
		}
		model := [...]monitoringBudgetDimension{
			{name: "model_attempts", limit: values[0], usage: values[1], reservation: values[2]},
			{name: "input_tokens", limit: values[3], usage: values[4], reservation: values[5]},
			{name: "output_tokens", limit: values[6], usage: values[7], reservation: values[8]},
			{name: "cost_micros", limit: values[9], usage: values[10], reservation: values[11]},
			{name: "duration_milliseconds", limit: values[12], usage: values[13], reservation: values[14]},
		}
		tool := [...]monitoringBudgetDimension{
			{name: "tool_calls", limit: values[15], usage: values[16], reservation: values[17]},
			{name: "cost_units", limit: values[18], usage: values[19], reservation: values[20]},
		}
		if err = mergeMonitoringBudgetDimensions("model", model[:], &snapshot.ModelBudgetConfigured, &snapshot.ModelBudgetCurrent); err != nil {
			return err
		}
		if err = mergeMonitoringBudgetDimensions("tool", tool[:], &snapshot.ToolBudgetConfigured, &snapshot.ToolBudgetCurrent); err != nil {
			return err
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Harness budget monitoring projections: %w", err)
	}
	return nil
}

func mergeMonitoringBudgetDimensions(kind string, dimensions []monitoringBudgetDimension, configured *bool, current *float64) error {
	if configured == nil || current == nil {
		return fmt.Errorf("%s Harness budget monitoring target is invalid", kind)
	}
	for _, dimension := range dimensions {
		if dimension.limit < harness.UnlimitedBudget || dimension.usage < 0 || dimension.reservation < 0 {
			return fmt.Errorf("%s Harness budget dimension %q is invalid", kind, dimension.name)
		}
		if dimension.limit == harness.UnlimitedBudget {
			continue
		}
		if dimension.limit == 0 {
			if dimension.usage != 0 || dimension.reservation != 0 {
				return fmt.Errorf("%s Harness budget dimension %q consumed a prohibited budget", kind, dimension.name)
			}
			continue
		}
		*configured = true
		ratio := float64(dimension.usage)/float64(dimension.limit) + float64(dimension.reservation)/float64(dimension.limit)
		if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 {
			return fmt.Errorf("%s Harness budget dimension %q ratio is invalid", kind, dimension.name)
		}
		*current = math.Max(*current, ratio)
	}
	return nil
}

func oldestPositive(values ...int64) int64 {
	var oldest int64
	for _, value := range values {
		if value > 0 && (oldest == 0 || value < oldest) {
			oldest = value
		}
	}
	return oldest
}

func peakCount(values map[string]int) int {
	peak := 0
	for _, value := range values {
		peak = max(peak, value)
	}
	return peak
}
