package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-orm/query"
)

// runClaimCandidate is the deliberately small row read by every Ready Queue
// claim path. Cold payloads and immutable Harness envelopes are loaded only
// after this row wins its fenced CAS.
type runClaimCandidate struct {
	scopeKey           string
	runID              string
	fence              int64
	leaseOwner         string
	leaseExpiresAt     int64
	userID             sql.NullString
	status             string
	kernelRevision     int64
	kernelStatus       string
	kernelCommitDigest string
	kernelStateJSON    []byte
	memoryRead         bool
}

var runClaimCandidateColumns = []string{
	"scope_key", "run_id", "fencing_token", "lease_owner", "lease_expires_at", "user_id", "status",
	"kernel_revision", "kernel_status", "kernel_commit_digest", "kernel_state_json", "harness_memory_read",
}

func runReadyQueueProjections(columns []string) []query.Projection {
	projections := make([]query.Projection, len(columns))
	for index, column := range columns {
		projections[index] = query.Project(query.QualifiedColumn(runReadyQueueCandidateAlias, column))
	}
	return projections
}

func scanRunClaimCandidate(row rowScanner) (runClaimCandidate, error) {
	var candidate runClaimCandidate
	if err := row.Scan(
		&candidate.scopeKey, &candidate.runID, &candidate.fence, &candidate.leaseOwner, &candidate.leaseExpiresAt, &candidate.userID, &candidate.status,
		&candidate.kernelRevision, &candidate.kernelStatus, &candidate.kernelCommitDigest, &candidate.kernelStateJSON, &candidate.memoryRead,
	); err != nil {
		return runClaimCandidate{}, err
	}
	if candidate.scopeKey == "" || candidate.runID == "" || candidate.fence < 0 || candidate.leaseExpiresAt < 0 || candidate.status == "" ||
		candidate.kernelRevision < 0 || candidate.kernelStatus == "" || candidate.kernelCommitDigest == "" || len(candidate.kernelStateJSON) == 0 {
		return runClaimCandidate{}, fmt.Errorf("Ready Queue claim candidate is invalid")
	}
	return candidate, nil
}

func (candidate runClaimCandidate) takeoverLeaseExpiry(now time.Time) (int64, bool) {
	expired := candidate.status == "running" && strings.TrimSpace(candidate.leaseOwner) != "" && candidate.leaseExpiresAt > 0 && candidate.leaseExpiresAt <= now.UTC().UnixMilli()
	return candidate.leaseExpiresAt, expired
}

const (
	runReadyQueueCandidateAlias = "ready_run"
	runReadyQueueTenantAlias    = "ready_tenant_turn"
	runReadyQueueSubjectAlias   = "ready_subject_turn"
)

func applyRunReadyQueueFairness(builder *query.SelectBuilder, queueKey, subjectColumn string) *query.SelectBuilder {
	joins := []query.Join{query.LeftJoin(agentRunSchedulerScopeTable, runReadyQueueTenantAlias, query.And(
		query.EqualValue(query.QualifiedColumn(runReadyQueueTenantAlias, "queue_key"), queueKey),
		query.EqualValue(query.QualifiedColumn(runReadyQueueTenantAlias, "scope_kind"), "tenant"),
		query.EqualExpressions(query.QualifiedColumn(runReadyQueueTenantAlias, "tenant_key"), query.QualifiedColumn(runReadyQueueCandidateAlias, "tenant_id")),
		query.EqualValue(query.QualifiedColumn(runReadyQueueTenantAlias, "subject_key"), ""),
	))}
	if subjectColumn = strings.TrimSpace(subjectColumn); subjectColumn != "" {
		joins = append(joins, query.LeftJoin(agentRunSchedulerScopeTable, runReadyQueueSubjectAlias, query.And(
			query.EqualValue(query.QualifiedColumn(runReadyQueueSubjectAlias, "queue_key"), queueKey),
			query.EqualValue(query.QualifiedColumn(runReadyQueueSubjectAlias, "scope_kind"), "subject"),
			query.EqualExpressions(query.QualifiedColumn(runReadyQueueSubjectAlias, "tenant_key"), query.QualifiedColumn(runReadyQueueCandidateAlias, "tenant_id")),
			query.EqualExpressions(query.QualifiedColumn(runReadyQueueSubjectAlias, "subject_key"), query.QualifiedColumn(runReadyQueueCandidateAlias, subjectColumn)),
		)))
	}
	return builder.Join(joins...).OrderBy(runReadyQueueOrder(subjectColumn != "")...)
}

func runReadyQueueOrder(includeSubject bool) []query.Order {
	orders := []query.Order{
		query.AscendingExpression(query.Coalesce(query.QualifiedColumn(runReadyQueueTenantAlias, "last_sequence"), query.Value(int64(0)))),
	}
	if includeSubject {
		orders = append(orders, query.AscendingExpression(query.Coalesce(query.QualifiedColumn(runReadyQueueSubjectAlias, "last_sequence"), query.Value(int64(0)))))
	}
	return append(orders, runReadyQueueFIFOOrder()...)
}

func runReadyQueueFIFOOrder() []query.Order {
	return []query.Order{
		query.AscendingExpression(query.QualifiedColumn(runReadyQueueCandidateAlias, "ready_at")),
		query.AscendingExpression(query.QualifiedColumn(runReadyQueueCandidateAlias, "created_at")),
		query.AscendingExpression(query.QualifiedColumn(runReadyQueueCandidateAlias, "run_id")),
	}
}

// runReadyQueueScheduler owns the mutable fairness projection. It never loads
// or rewrites a Run payload: one or two scope rows advance inside the same
// transaction as candidate selection and claim.
type runReadyQueueScheduler struct{ store *Store }

type runReadyQueueTurn struct {
	queueKey       string
	current        int64
	lastRecoveryAt int64
}

func (turn runReadyQueueTurn) recoveryProbeDue(now time.Time, lease time.Duration) bool {
	interval := lease / 2
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	return turn.lastRecoveryAt <= now.UTC().Add(-interval).UnixMilli()
}

func (scheduler *runReadyQueueScheduler) markRecoveryProbe(ctx context.Context, tx *sql.Tx, turn runReadyQueueTurn, now time.Time) error {
	if scheduler == nil || scheduler.store == nil || tx == nil || turn.queueKey == "" || turn.current < 0 || turn.lastRecoveryAt < 0 || now.IsZero() {
		return fmt.Errorf("Ready Queue recovery probe is invalid")
	}
	statement, args, err := query.NewUpdateBuilder(scheduler.store.Renderer(), agentRunSchedulerClockTable).
		Set("last_recovery_at", now.UTC().UnixMilli()).Set("updated_at", now.UTC().UnixMilli()).
		Where(query.And(
			query.Equal("queue_key", turn.queueKey),
			query.Equal("last_recovery_at", turn.lastRecoveryAt),
		)).Build()
	if err != nil {
		return fmt.Errorf("build Ready Queue recovery probe: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("mark Ready Queue recovery probe: %w", err)
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return fmt.Errorf("inspect Ready Queue recovery probe: %w", err)
	}
	if !updated {
		return fmt.Errorf("Ready Queue recovery lock was lost")
	}
	return nil
}

func (scheduler *runReadyQueueScheduler) ensureClock(ctx context.Context, executor modulehost.Executor, kind, runtimeID string, now time.Time) error {
	if scheduler == nil || scheduler.store == nil || executor == nil || strings.TrimSpace(kind) == "" || now.IsZero() {
		return fmt.Errorf("Ready Queue clock admission is invalid")
	}
	queueKey := runReadyQueueKey(kind, runtimeID)
	statement, args, err := query.NewInsertBuilder(scheduler.store.Renderer(), agentRunSchedulerClockTable).
		Columns("queue_key", "next_sequence", "last_recovery_at", "updated_at").
		Values(queueKey, int64(0), int64(0), now.UTC().UnixMilli()).
		OnConflictDoNothing("queue_key").Build()
	if err != nil {
		return fmt.Errorf("build Ready Queue clock admission: %w", err)
	}
	if _, err = executor.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("admit Ready Queue clock: %w", err)
	}
	return nil
}

func (scheduler *runReadyQueueScheduler) tryLockRecoveryProbe(ctx context.Context, tx *sql.Tx, turn runReadyQueueTurn) (bool, error) {
	if scheduler == nil || scheduler.store == nil || tx == nil || turn.queueKey == "" || turn.lastRecoveryAt < 0 {
		return false, fmt.Errorf("Ready Queue recovery lock is invalid")
	}
	engine := scheduler.store.DatabaseEngine()
	if engine == nil {
		return false, fmt.Errorf("Ready Queue database engine is unavailable")
	}
	return engine.TryLockReadyQueueRecovery(ctx, tx, scheduler.store.Renderer(), agentRunSchedulerClockTable, turn.queueKey, turn.lastRecoveryAt)
}

func (scheduler *runReadyQueueScheduler) advanceTurns(ctx context.Context, tx *sql.Tx, turn runReadyQueueTurn, kind, runtimeID, tenantID, subjectID string, now time.Time) error {
	if scheduler == nil || scheduler.store == nil || tx == nil || strings.TrimSpace(kind) == "" || strings.TrimSpace(tenantID) == "" || now.IsZero() {
		return fmt.Errorf("Ready Queue fairness turn is invalid")
	}
	queueKey := runReadyQueueKey(kind, runtimeID)
	if turn.queueKey != queueKey || turn.current <= 0 {
		return fmt.Errorf("Ready Queue fairness turn reservation is invalid")
	}
	switch kind {
	case agentRunKindTask, agentRunKindInteractive, agentRunKindConversation:
	default:
		return fmt.Errorf("Ready Queue fairness run kind %q is invalid", kind)
	}
	sequence := turn.current
	updatedAt := now.UTC().UnixMilli()
	scopes := query.NewInsertBuilder(scheduler.store.Renderer(), agentRunSchedulerScopeTable).
		Columns("queue_key", "scope_kind", "tenant_key", "subject_key", "last_sequence", "updated_at").
		Values(queueKey, "tenant", tenantID, "", sequence, updatedAt)
	if subjectID = strings.TrimSpace(subjectID); subjectID != "" {
		scopes.Values(queueKey, "subject", tenantID, subjectID, sequence, updatedAt)
	}
	currentSequence := query.QualifiedColumn(agentRunSchedulerScopeTable, "last_sequence")
	monotonic := query.CaseWhen(query.LessThanValue(currentSequence, sequence), sequence).Else(currentSequence)
	statement, args, err := scopes.OnConflictDoUpdate(
		[]string{"queue_key", "scope_kind", "tenant_key", "subject_key"},
		query.AssignExpression("last_sequence", monotonic), query.Assign("updated_at", updatedAt),
	).Build()
	if err != nil {
		return fmt.Errorf("build Ready Queue fairness scope advance: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("advance Ready Queue fairness scopes: %w", err)
	}
	return nil
}

func runReadyQueueKey(kind, runtimeID string) string {
	queueKey := strings.TrimSpace(kind)
	if runtimeID = strings.TrimSpace(runtimeID); runtimeID != "" {
		queueKey += ":" + runtimeID
	}
	return queueKey
}

// lockTurn reserves a fairness sequence using the database-specific engine.
// PostgreSQL uses a non-transactional sequence, so a slow claim never holds a
// queue-wide clock row until commit. MySQL and SQLite retain their native
// row-serialization implementations behind the same composition-time engine.
func (scheduler *runReadyQueueScheduler) lockTurn(ctx context.Context, tx *sql.Tx, kind, runtimeID string, now time.Time) (runReadyQueueTurn, error) {
	if scheduler == nil || scheduler.store == nil || tx == nil || strings.TrimSpace(kind) == "" || now.IsZero() {
		return runReadyQueueTurn{}, fmt.Errorf("Ready Queue clock lock is invalid")
	}
	queueKey := runReadyQueueKey(kind, runtimeID)
	engine := scheduler.store.DatabaseEngine()
	if engine == nil {
		return runReadyQueueTurn{}, fmt.Errorf("Ready Queue database engine is unavailable")
	}
	sequence, lastRecoveryAt, err := engine.ReserveReadyQueueTurn(ctx, tx, scheduler.store.Renderer(), agentRunSchedulerClockTable, queueKey, now.UTC().UnixMilli())
	if err != nil {
		return runReadyQueueTurn{}, err
	}
	turn := runReadyQueueTurn{queueKey: queueKey, current: sequence, lastRecoveryAt: lastRecoveryAt}
	if turn.current <= 0 || turn.lastRecoveryAt < 0 {
		return runReadyQueueTurn{}, fmt.Errorf("Ready Queue clock %q is exhausted", queueKey)
	}
	return turn, nil
}

func buildRunClaimQuery(store *Store, builder *query.SelectBuilder) (string, []any, error) {
	if store == nil || builder == nil {
		return "", nil, fmt.Errorf("Ready Queue claim query is invalid")
	}
	engine := store.DatabaseEngine()
	if engine == nil || !engine.Capabilities().RowLock {
		return builder.Build()
	}
	locked, err := engine.ApplyReadyQueueClaimLock(builder, runReadyQueueCandidateAlias, engine.Capabilities().SkipLocked)
	if err != nil {
		return "", nil, fmt.Errorf("apply Ready Queue claim lock: %w", err)
	}
	return locked.Build()
}
