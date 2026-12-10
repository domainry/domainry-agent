package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	"github.com/domainry/domainry-orm/query"
)

const (
	agentTaskWorkerScopeAlias    = "task_worker_scope"
	agentTaskSchedulerScopeAlias = "task_scheduler_scope"
	agentTaskReadyRunAlias       = "ready_task_run"
	agentTaskTakeoverRunAlias    = "takeover_task_run"
)

func (s *AgentTaskRunStore) ListAgentTaskRunsForWorker(ctx context.Context, scope agentpersistence.SystemScope, filter agentpersistence.AgentTaskRunFilter) ([]agentmodel.AgentTaskRun, error) {
	if err := requireAgentTaskWorkerScope(scope); err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	predicates := agentTaskSystemFilterPredicates(filter)
	builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Alias(runReadyQueueCandidateAlias).Projections(runReadyQueueProjections(agentTaskProjectionColumns())...).Where(query.And(predicates...)).Limit(limit)
	builder = applyRunReadyQueueFairness(builder, runReadyQueueKey(agentRunKindTask, ""), "")
	statement, args, err := builder.Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	out := make([]agentmodel.AgentTaskRun, 0, limit)
	for rows.Next() {
		run, _, scanErr := scanAgentTaskProjection(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, run)
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()
	if rowsErr != nil || closeErr != nil {
		return nil, errors.Join(rowsErr, closeErr)
	}
	if err = s.hydrateAgentTaskReadModel(ctx, s.db, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *AgentTaskRunStore) LoadPendingTaskWorkflowCompletion(ctx context.Context, staleBefore time.Time) (agentmodel.AgentTaskRun, bool, error) {
	terminal := []any{
		string(agentmodel.AgentTaskRunSucceeded), string(agentmodel.AgentTaskRunManualReview), string(agentmodel.AgentTaskRunRejected),
		string(agentmodel.AgentTaskRunNoResult), string(agentmodel.AgentTaskRunFailed), string(agentmodel.AgentTaskRunCancelled), string(agentmodel.AgentTaskRunDeadLetter),
	}
	run, found, err := s.loadPendingTaskRecoveryProjection(ctx, query.And(
		agentRunKindPredicate(agentRunKindTask), query.In("status", terminal...), query.NotEqual("process_id", ""),
		query.Equal("task_reconciliation_required", true), query.Or(
			query.Equal("task_reconciliation_state", "workflow_callback_pending"),
			query.And(query.Equal("task_reconciliation_state", "workflow_callback_delivering"), query.LessThanOrEqual("task_reconciliation_checked_at", staleBefore.UTC().UnixMilli())),
		),
	))
	if err != nil || !found {
		return run, found, err
	}
	runs := []agentmodel.AgentTaskRun{run}
	candidateAttempts, err := s.hydrateAgentTaskAttempts(ctx, s.db, runs)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	if memory := runs[0].Evidence.Memory; memory != nil && len(memory.Candidates) != 0 {
		if err = s.hydrateAgentTaskMemoryCandidateReceipts(ctx, s.db, runs, candidateAttempts); err != nil {
			return agentmodel.AgentTaskRun{}, false, err
		}
	}
	if runs[0].ToolCallCount > 0 {
		if err = s.hydrateAgentTaskToolInvocations(ctx, s.db, runs); err != nil {
			return agentmodel.AgentTaskRun{}, false, err
		}
	}
	if runs[0].Status == agentmodel.AgentTaskRunManualReview || runs[0].Status == agentmodel.AgentTaskRunRejected {
		if err = s.hydrateAgentTaskOperatorActions(ctx, s.db, runs); err != nil {
			return agentmodel.AgentTaskRun{}, false, err
		}
	}
	return runs[0], true, nil
}

func (s *AgentTaskRunStore) LoadPendingTaskMemoryCandidateDelivery(ctx context.Context) (agentmodel.AgentTaskRun, bool, error) {
	run, found, err := s.loadPendingTaskRecoveryProjection(ctx, query.And(
		agentRunKindPredicate(agentRunKindTask), query.Equal("memory_candidate_state", memoryCandidateStatePending),
	))
	if err != nil || !found {
		return run, found, err
	}
	runs := []agentmodel.AgentTaskRun{run}
	candidateAttempts, err := s.hydrateAgentTaskAttempts(ctx, s.db, runs)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	if err = s.hydrateAgentTaskMemoryCandidateReceipts(ctx, s.db, runs, candidateAttempts); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return runs[0], true, nil
}

func (s *AgentTaskRunStore) loadPendingTaskRecoveryProjection(ctx context.Context, predicate query.Predicate) (agentmodel.AgentTaskRun, bool, error) {
	builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(runReadyQueueCandidateAlias).
		Projections(runReadyQueueProjections(agentTaskProjectionColumns())...).Where(predicate).Limit(1)
	builder = applyRunReadyQueueFairness(builder, runReadyQueueKey(agentRunKindTask, ""), "")
	statement, args, err := builder.Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	run, found, err := s.scanRun(s.db.QueryRowContext(ctx, statement, args...))
	if err != nil || !found {
		return run, found, err
	}
	return run, true, nil
}

func (s *AgentTaskRunStore) ClaimNextAgentTaskRunForWorker(ctx context.Context, scope agentpersistence.SystemScope, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	if err := requireAgentTaskWorkerScope(scope); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	owner = strings.TrimSpace(owner)
	if owner == "" || duration <= 0 {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("Agent Task system claim is invalid")
	}
	startedAt := time.Now()
	defer s.store.observeReadyQueueClaim(readyQueueClaimTask, startedAt)
	var lastErr error
	for attempt := 0; attempt < 16; attempt++ {
		claim, found, err := s.claimNextForWorkerOnce(ctx, owner, now, duration)
		if err == nil {
			return claim, found, nil
		}
		if !s.store.IsTransientError(err) {
			return agentpersistence.AgentTaskClaim{}, false, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return agentpersistence.AgentTaskClaim{}, false, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * time.Millisecond):
		}
	}
	return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("Agent Task system claim retry exhausted: %w", lastErr)
}

func (s *AgentTaskRunStore) claimNextForWorkerOnce(ctx context.Context, owner string, now time.Time, duration time.Duration) (claim agentpersistence.AgentTaskClaim, found bool, returnErr error) {
	if engine := s.store.DatabaseEngine(); engine != nil && engine.SupportsAgentTaskAtomicClaim() {
		_, candidateFound, supported, candidateErr := s.selectAgentTaskSystemCandidate(ctx, s.db, now, duration, false)
		if candidateErr != nil {
			return agentpersistence.AgentTaskClaim{}, false, candidateErr
		}
		if supported && candidateFound {
			tx, txErr := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
			if txErr != nil {
				return agentpersistence.AgentTaskClaim{}, false, txErr
			}
			defer rollbackSQLTransaction(tx, "locked system Agent Task claim", &returnErr)
			candidate, locked, lockSupported, lockErr := s.selectAgentTaskSystemCandidate(ctx, tx, now, duration, true)
			if lockErr != nil {
				return agentpersistence.AgentTaskClaim{}, false, lockErr
			}
			if !lockSupported {
				return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("Agent Task system candidate lock is unsupported")
			}
			if !locked {
				return agentpersistence.AgentTaskClaim{}, false, nil
			}
			claim, found, claimSupported, claimErr := s.claimAgentTaskCandidateAtomicallyWithDatabase(ctx, tx, candidate, owner, now, duration)
			if claimErr != nil {
				return agentpersistence.AgentTaskClaim{}, false, claimErr
			}
			if !claimSupported {
				return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("Agent Task atomic system claim is unsupported")
			}
			if !found {
				return agentpersistence.AgentTaskClaim{}, false, nil
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return agentpersistence.AgentTaskClaim{}, false, commitErr
			}
			if expiredAt, takeover := candidate.takeoverLeaseExpiry(now); takeover {
				s.store.observeLeaseTakeover(readyQueueClaimTask, expiredAt, now)
			}
			return claim, true, nil
		}
		if supported && !candidateFound {
			lastRecoveryAt, clockFound, clockErr := s.loadTaskRecoveryClock(ctx)
			if clockErr != nil {
				return agentpersistence.AgentTaskClaim{}, false, clockErr
			}
			turn := runReadyQueueTurn{queueKey: runReadyQueueKey(agentRunKindTask, ""), lastRecoveryAt: lastRecoveryAt}
			if clockFound && !turn.recoveryProbeDue(now, duration) {
				return agentpersistence.AgentTaskClaim{}, false, nil
			}
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	defer rollbackSQLTransaction(tx, "system Agent Task claim", &returnErr)
	turn, err := s.readyQueue.lockTurn(ctx, tx, agentRunKindTask, "", now)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	recoveryProbed := false
	if turn.recoveryProbeDue(now, duration) {
		probeLocked, lockErr := s.readyQueue.tryLockRecoveryProbe(ctx, tx, turn)
		if lockErr != nil {
			return agentpersistence.AgentTaskClaim{}, false, lockErr
		}
		if probeLocked {
			tenantID, tenantFound, selectionErr := s.selectNextAgentTaskTenant(ctx, tx, now, true)
			if selectionErr != nil {
				return agentpersistence.AgentTaskClaim{}, false, selectionErr
			}
			if tenantFound {
				candidate, candidateFound, candidateErr := s.selectAgentTaskTakeoverCandidate(ctx, tx, tenantID, now)
				if candidateErr != nil || !candidateFound {
					return agentpersistence.AgentTaskClaim{}, false, candidateErr
				}
				return s.claimAgentTaskCandidate(ctx, tx, turn, candidate, owner, now, duration)
			}
			if err = s.readyQueue.markRecoveryProbe(ctx, tx, turn, now); err != nil {
				return agentpersistence.AgentTaskClaim{}, false, err
			}
			recoveryProbed = true
		}
	}
	tenantID, tenantFound, err := s.selectNextAgentTaskTenant(ctx, tx, now, false)
	if err != nil || !tenantFound {
		if err == nil && recoveryProbed {
			err = tx.Commit()
		}
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	candidate, candidateFound, err := s.selectAgentTaskClaimCandidate(ctx, tx, tenantID, "", now)
	if err != nil || !candidateFound {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	return s.claimAgentTaskCandidate(ctx, tx, turn, candidate, owner, now, duration)
}

func (s *AgentTaskRunStore) loadTaskRecoveryClock(ctx context.Context) (int64, bool, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunSchedulerClockTable).
		Columns("last_recovery_at").Where(query.Equal("queue_key", runReadyQueueKey(agentRunKindTask, ""))).Limit(1).Build()
	if err != nil {
		return 0, false, err
	}
	var lastRecoveryAt int64
	if err = s.db.QueryRowContext(ctx, statement, args...).Scan(&lastRecoveryAt); errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	} else if err != nil {
		return 0, false, err
	}
	return lastRecoveryAt, true, nil
}

func (s *AgentTaskRunStore) selectAgentTaskSystemCandidate(ctx context.Context, database interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, now time.Time, duration time.Duration, lockCandidate bool) (runClaimCandidate, bool, bool, error) {
	interval := duration / 2
	if interval < time.Millisecond {
		interval = time.Millisecond
	}
	plan := agentdriver.AgentTaskSystemCandidatePlan{
		RunTable: agentRunTable, WorkerScopeTable: sharedworkerscope.TableName,
		SchedulerClockTable: agentRunSchedulerClockTable, SchedulerScopeTable: agentRunSchedulerScopeTable,
		ReturningColumns: runClaimCandidateColumns, QueueKey: runReadyQueueKey(agentRunKindTask, ""), WorkerOwner: agentTaskWorkerQueueKind,
		ReadyAt: now.UTC().UnixMilli(), RecoveryStaleBefore: now.UTC().Add(-interval).UnixMilli(), LockCandidate: lockCandidate,
	}
	statement, args, supported, err := s.store.DatabaseEngine().BuildAgentTaskSystemCandidate(s.store.Renderer(), plan)
	if err != nil || !supported {
		return runClaimCandidate{}, false, supported, err
	}
	candidate, err := scanRunClaimCandidate(database.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return runClaimCandidate{}, false, true, nil
	}
	return candidate, err == nil, true, err
}

// selectNextAgentTaskTenant makes each registered tenant participate once in
// global fairness. The correlated EXISTS stops at the first eligible Run in
// that tenant, so a deep backlog does not duplicate the same fairness key for
// every queued Run. The queue clock serializes this choice with candidate claim
// and scope advancement in the surrounding transaction.
func (s *AgentTaskRunStore) selectNextAgentTaskTenant(ctx context.Context, tx *sql.Tx, now time.Time, takeover bool) (string, bool, error) {
	builder := s.nextAgentTaskTenantQuery(now, takeover)
	statement, args, err := builder.Build()
	if err != nil {
		return "", false, fmt.Errorf("build global Agent Task tenant selection: %w", err)
	}
	var tenantID string
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&tenantID); errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	} else if err != nil {
		return "", false, fmt.Errorf("select global Agent Task tenant: %w", err)
	}
	tenantID = strings.TrimSpace(tenantID)
	if tenantID == "" {
		return "", false, fmt.Errorf("selected global Agent Task tenant is empty")
	}
	return tenantID, true, nil
}

func (s *AgentTaskRunStore) nextAgentTaskTenantQuery(now time.Time, takeoverOnly bool) *query.SelectBuilder {
	tenantMatches := func(alias string) query.Predicate {
		return query.EqualExpressions(
			query.QualifiedColumn(alias, "tenant_id"),
			query.QualifiedColumn(agentTaskWorkerScopeAlias, "scope_key"),
		)
	}
	ready := query.NewSelectBuilder(s.store.Renderer(), agentTaskReadyQueueTable).Alias(agentTaskReadyRunAlias).
		Columns("run_id").Where(query.And(
		query.LessThanOrEqual("ready_at", now.UnixMilli()),
		tenantMatches(agentTaskReadyRunAlias),
	)).Limit(1)
	takeover := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(agentTaskTakeoverRunAlias).
		Columns("run_id").Where(query.And(
		agentRunKindPredicate(agentRunKindTask),
		query.Equal("status", string(agentmodel.AgentTaskRunRunning)),
		query.LessThanOrEqual("lease_expires_at", now.UnixMilli()),
		tenantMatches(agentTaskTakeoverRunAlias),
	)).Limit(1)
	eligible := query.Or(query.ExistsSubquery(ready))
	if takeoverOnly {
		eligible = query.Or(query.ExistsSubquery(takeover))
	}
	queueKey := runReadyQueueKey(agentRunKindTask, "")
	return query.NewSelectBuilder(s.store.Renderer(), sharedworkerscope.TableName).Alias(agentTaskWorkerScopeAlias).
		Projections(query.Project(query.QualifiedColumn(agentTaskWorkerScopeAlias, "scope_key"))).
		Join(query.LeftJoin(agentRunSchedulerScopeTable, agentTaskSchedulerScopeAlias, query.And(
			query.EqualValue(query.QualifiedColumn(agentTaskSchedulerScopeAlias, "queue_key"), queueKey),
			query.EqualValue(query.QualifiedColumn(agentTaskSchedulerScopeAlias, "scope_kind"), "tenant"),
			query.EqualExpressions(query.QualifiedColumn(agentTaskSchedulerScopeAlias, "tenant_key"), query.QualifiedColumn(agentTaskWorkerScopeAlias, "scope_key")),
			query.EqualValue(query.QualifiedColumn(agentTaskSchedulerScopeAlias, "subject_key"), ""),
		))).
		Where(query.And(
			query.EqualValue(query.QualifiedColumn(agentTaskWorkerScopeAlias, "owner"), agentTaskWorkerQueueKind),
			eligible,
		)).
		OrderBy(
			query.AscendingExpression(query.Coalesce(query.QualifiedColumn(agentTaskSchedulerScopeAlias, "last_sequence"), query.Value(int64(0)))),
			query.AscendingExpression(query.QualifiedColumn(agentTaskWorkerScopeAlias, "scope_key")),
		).Limit(1)
}

func agentTaskSystemFilterPredicates(filter agentpersistence.AgentTaskRunFilter) []query.Predicate {
	predicates := []query.Predicate{agentRunKindPredicate(agentRunKindTask)}
	if processID := strings.TrimSpace(filter.ProcessID); processID != "" {
		predicates = append(predicates, query.Equal("process_id", processID))
	}
	if taskKey := strings.TrimSpace(filter.TaskKey); taskKey != "" {
		predicates = append(predicates, query.Equal("task_key", taskKey))
	}
	if len(filter.Statuses) != 0 {
		values := make([]any, len(filter.Statuses))
		for index, status := range filter.Statuses {
			values[index] = string(status)
		}
		predicates = append(predicates, query.In("status", values...))
	}
	if filter.MemoryCandidatesPending {
		predicates = append(predicates, query.Equal("memory_candidate_state", memoryCandidateStatePending))
	}
	return predicates
}

func requireAgentTaskWorkerScope(scope agentpersistence.SystemScope) error {
	if strings.TrimSpace(scope.Purpose) == "" || scope.Kind != agentpersistence.AgentSystemScopeKindGlobal {
		return agentpersistence.ErrSystemScopeRequired
	}
	return nil
}

var _ agentpersistence.AgentTaskRunSystemWorkerRepository = (*AgentTaskRunStore)(nil)
