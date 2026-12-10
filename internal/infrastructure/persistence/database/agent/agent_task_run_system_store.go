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
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	"github.com/domainry/domainry-orm/query"
)

const (
	agentTaskWorkerScopeAlias    = "task_worker_scope"
	agentTaskSchedulerScopeAlias = "task_scheduler_scope"
	agentTaskEligibleRunAlias    = "eligible_task_run"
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

func (s *AgentTaskRunStore) ClaimNextAgentTaskRunForWorker(ctx context.Context, scope agentpersistence.SystemScope, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	if err := requireAgentTaskWorkerScope(scope); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	owner = strings.TrimSpace(owner)
	if owner == "" || duration <= 0 {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("Agent Task system claim is invalid")
	}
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
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	defer rollbackSQLTransaction(tx, "system Agent Task claim", &returnErr)
	turn, err := s.readyQueue.lockTurn(ctx, tx, agentRunKindTask, "", now)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	tenantID, tenantFound, err := s.selectNextAgentTaskTenant(ctx, tx, now)
	if err != nil || !tenantFound {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	candidate, candidateFound, err := s.selectAgentTaskClaimCandidate(ctx, tx, tenantID, "", now)
	if err != nil || !candidateFound {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	return s.claimAgentTaskCandidate(ctx, tx, turn, candidate, owner, now, duration)
}

// selectNextAgentTaskTenant makes each registered tenant participate once in
// global fairness. The correlated EXISTS stops at the first eligible Run in
// that tenant, so a deep backlog does not duplicate the same fairness key for
// every queued Run. The queue clock serializes this choice with candidate claim
// and scope advancement in the surrounding transaction.
func (s *AgentTaskRunStore) selectNextAgentTaskTenant(ctx context.Context, tx *sql.Tx, now time.Time) (string, bool, error) {
	builder := s.nextAgentTaskTenantQuery(now)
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

func (s *AgentTaskRunStore) nextAgentTaskTenantQuery(now time.Time) *query.SelectBuilder {
	eligible := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(agentTaskEligibleRunAlias).
		Columns("run_id").Where(query.And(
		agentTaskEligiblePredicate(now),
		query.EqualExpressions(
			query.QualifiedColumn(agentTaskEligibleRunAlias, "tenant_id"),
			query.QualifiedColumn(agentTaskWorkerScopeAlias, "scope_key"),
		),
	)).Limit(1)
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
			query.ExistsSubquery(eligible),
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
