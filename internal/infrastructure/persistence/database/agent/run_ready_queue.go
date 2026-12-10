package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/domainry/domainry-orm/query"
)

// runClaimCandidate is the deliberately small row read by every Ready Queue
// claim path. Cold payloads and immutable Harness envelopes are loaded only
// after this row wins its fenced CAS.
type runClaimCandidate struct {
	scopeKey string
	runID    string
	fence    int64
	userID   sql.NullString
}

var runClaimCandidateColumns = []string{"scope_key", "run_id", "fencing_token", "user_id"}

func scanRunClaimCandidate(row rowScanner) (runClaimCandidate, error) {
	var candidate runClaimCandidate
	if err := row.Scan(&candidate.scopeKey, &candidate.runID, &candidate.fence, &candidate.userID); err != nil {
		return runClaimCandidate{}, err
	}
	if candidate.scopeKey == "" || candidate.runID == "" || candidate.fence < 0 {
		return runClaimCandidate{}, fmt.Errorf("Ready Queue claim candidate is invalid")
	}
	return candidate, nil
}

func runReadyQueueOrder() []query.Order {
	return []query.Order{
		query.Descending("priority"),
		query.Ascending("tenant_turn_seq"),
		query.Ascending("user_turn_seq"),
		query.Ascending("ready_at"),
		query.Ascending("created_at"),
		query.Ascending("run_id"),
	}
}

const (
	runPriorityAgingInterval = 30 * time.Second
	runMaximumAgedPriority   = int64(100)
)

// runReadyQueueScheduler owns the mutable scheduling projection. It never
// loads or rewrites a Run payload: aging and fairness are one set-based SQL
// statement each, inside the same transaction as candidate selection/claim.
type runReadyQueueScheduler struct{ store *Store }

func (scheduler *runReadyQueueScheduler) age(ctx context.Context, tx *sql.Tx, eligible query.Predicate, now time.Time) error {
	if scheduler == nil || scheduler.store == nil || tx == nil || eligible == nil || now.IsZero() {
		return fmt.Errorf("Ready Queue aging request is invalid")
	}
	cutoff := now.UTC().Add(-runPriorityAgingInterval).UnixMilli()
	statement, args, err := query.NewUpdateBuilder(scheduler.store.Renderer(), agentRunTable).
		SetExpression("priority", query.Add(query.Column("priority"), query.Value(int64(1)))).
		Set("priority_aged_at", now.UTC().UnixMilli()).
		Where(query.And(
			eligible,
			query.LessThan("priority", runMaximumAgedPriority),
			query.LessThanOrEqual("created_at", cutoff),
			query.LessThanOrEqual("priority_aged_at", cutoff),
		)).Build()
	if err != nil {
		return fmt.Errorf("build Ready Queue priority aging: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("age Ready Queue priorities: %w", err)
	}
	return nil
}

func (scheduler *runReadyQueueScheduler) advanceTurns(ctx context.Context, tx *sql.Tx, kind, runtimeID, tenantID, claimedRunID, userColumn, userID string, now time.Time) error {
	if scheduler == nil || scheduler.store == nil || tx == nil || strings.TrimSpace(kind) == "" || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(claimedRunID) == "" || now.IsZero() {
		return fmt.Errorf("Ready Queue fairness turn is invalid")
	}
	var eligible query.Predicate
	switch kind {
	case agentRunKindTask:
		eligible = query.Or(
			query.And(query.In("status", "pending", "retry_scheduled"), query.LessThanOrEqual("ready_at", now.UTC().UnixMilli())),
			query.And(query.Equal("status", "running"), query.LessThanOrEqual("lease_expires_at", now.UTC().UnixMilli())),
		)
	case agentRunKindInteractive:
		eligible = query.And(query.Equal("status", "running"), query.LessThanOrEqual("lease_expires_at", now.UTC().UnixMilli()))
	case agentRunKindConversation:
		eligible = query.Or(
			query.And(query.Equal("status", "queued"), query.LessThanOrEqual("ready_at", now.UTC().UnixMilli())),
			query.And(query.Equal("status", "running"), query.LessThanOrEqual("ready_at", now.UTC().UnixMilli()), query.LessThanOrEqual("lease_expires_at", now.UTC().UnixMilli())),
		)
	default:
		return fmt.Errorf("Ready Queue fairness run kind %q is invalid", kind)
	}
	// The selected Run has already received a fresh lease and is no longer
	// eligible by time. Keep it in the fairness update, but leave unrelated
	// live leases untouched: rewriting every active Run in the tenant makes a
	// claim contend with other workers' heartbeat and commit paths.
	predicates := []query.Predicate{
		agentRunKindPredicate(kind),
		query.Equal("tenant_id", tenantID),
		query.Or(query.Equal("run_id", claimedRunID), eligible),
	}
	if runtimeID = strings.TrimSpace(runtimeID); runtimeID != "" {
		predicates = append(predicates, query.Equal("runtime_id", runtimeID))
	}
	turn, err := scheduler.nextTurn(ctx, tx, kind, runtimeID, now)
	if err != nil {
		return err
	}
	builder := query.NewUpdateBuilder(scheduler.store.Renderer(), agentRunTable).
		Set("tenant_turn_seq", turn).
		Where(query.And(predicates...))
	if userColumn = strings.TrimSpace(userColumn); userColumn != "" && strings.TrimSpace(userID) != "" {
		builder = builder.SetExpression("user_turn_seq", query.CaseWhen(query.Equal(userColumn, userID), turn).Else(query.Column("user_turn_seq")))
	}
	statement, args, err := builder.Build()
	if err != nil {
		return fmt.Errorf("build Ready Queue fairness turn: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("advance Ready Queue fairness turn: %w", err)
	}
	return nil
}

func (scheduler *runReadyQueueScheduler) nextTurn(ctx context.Context, tx *sql.Tx, kind, runtimeID string, now time.Time) (int64, error) {
	queueKey := strings.TrimSpace(kind)
	if runtimeID = strings.TrimSpace(runtimeID); runtimeID != "" {
		queueKey += ":" + runtimeID
	}
	insert, insertArgs, err := query.NewInsertBuilder(scheduler.store.Renderer(), agentRunSchedulerClockTable).
		Columns("queue_key", "next_sequence", "updated_at").Values(queueKey, int64(0), now.UTC().UnixMilli()).
		OnConflictDoNothing("queue_key").Build()
	if err != nil {
		return 0, fmt.Errorf("build Ready Queue clock admission: %w", err)
	}
	if _, err = tx.ExecContext(ctx, insert, insertArgs...); err != nil {
		return 0, fmt.Errorf("admit Ready Queue clock: %w", err)
	}
	selectBuilder := query.NewSelectBuilder(scheduler.store.Renderer(), agentRunSchedulerClockTable).
		Columns("next_sequence").Where(query.Equal("queue_key", queueKey)).Limit(1)
	if scheduler.store.Profile() != nil && scheduler.store.Profile().Capabilities().RowLock {
		selectBuilder, err = scheduler.store.Profile().ApplyClaimLock(selectBuilder, false)
		if err != nil {
			return 0, fmt.Errorf("apply Ready Queue clock lock: %w", err)
		}
	}
	selectStatement, selectArgs, err := selectBuilder.Build()
	if err != nil {
		return 0, fmt.Errorf("build Ready Queue clock read: %w", err)
	}
	var current int64
	if err = tx.QueryRowContext(ctx, selectStatement, selectArgs...).Scan(&current); err != nil {
		return 0, fmt.Errorf("read Ready Queue clock: %w", err)
	}
	if current < 0 || current == 1<<63-1 {
		return 0, fmt.Errorf("Ready Queue clock %q is exhausted", queueKey)
	}
	next := current + 1
	update, updateArgs, err := query.NewUpdateBuilder(scheduler.store.Renderer(), agentRunSchedulerClockTable).
		Set("next_sequence", next).Set("updated_at", now.UTC().UnixMilli()).
		Where(query.And(query.Equal("queue_key", queueKey), query.Equal("next_sequence", current))).Build()
	if err != nil {
		return 0, fmt.Errorf("build Ready Queue clock advance: %w", err)
	}
	result, err := tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return 0, fmt.Errorf("advance Ready Queue clock: %w", err)
	}
	advanced, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return 0, fmt.Errorf("inspect Ready Queue clock advance: %w", err)
	}
	if !advanced {
		return 0, fmt.Errorf("Ready Queue clock %q changed concurrently", queueKey)
	}
	return next, nil
}

func applyRunClaimLock(store *Store, builder *query.SelectBuilder) (*query.SelectBuilder, error) {
	if store == nil || builder == nil || store.Profile() == nil || !store.Profile().Capabilities().RowLock {
		return builder, nil
	}
	locked, err := store.Profile().ApplyClaimLock(builder, store.Profile().Capabilities().SkipLocked)
	if err != nil {
		return nil, fmt.Errorf("apply Ready Queue claim lock: %w", err)
	}
	return locked, nil
}
