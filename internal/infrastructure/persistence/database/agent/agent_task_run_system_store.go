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
	"github.com/domainry/domainry-orm/query"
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
	if err = s.readyQueue.age(ctx, tx, agentTaskEligiblePredicate(now), now); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Alias(runReadyQueueCandidateAlias).Projections(runReadyQueueProjections(runClaimCandidateColumns)...).Where(agentTaskEligiblePredicate(now)).Limit(1)
	builder = applyRunReadyQueueFairness(builder, runReadyQueueKey(agentRunKindTask, ""), "")
	statement, args, err := buildRunClaimQuery(s.store, builder)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	candidate, err := scanRunClaimCandidate(tx.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return agentpersistence.AgentTaskClaim{}, false, nil
	}
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	return s.claimAgentTaskCandidate(ctx, tx, turn, candidate, owner, now, duration)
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
