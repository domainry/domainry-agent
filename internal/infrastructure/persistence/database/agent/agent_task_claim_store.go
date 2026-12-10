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

func (s *AgentTaskRunStore) ClaimNext(ctx context.Context, tenantID string, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	var lastErr error
	for attempt := 0; attempt < 16; attempt++ {
		claim, found, err := s.claimNextOnce(ctx, tenantID, owner, now, duration)
		if err == nil {
			return claim, found, nil
		}
		if !s.store.IsTransientError(err) {
			return agentpersistence.AgentTaskClaim{}, false, err
		}
		lastErr = err
		delay := time.Duration(attempt+1) * time.Millisecond
		select {
		case <-ctx.Done():
			return agentpersistence.AgentTaskClaim{}, false, ctx.Err()
		case <-time.After(delay):
		}
	}
	return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("agent task claim retry exhausted: %w", lastErr)
}

func (s *AgentTaskRunStore) ClaimAgentTaskRun(ctx context.Context, tenantID, runID, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	tenantID, runID, owner = strings.TrimSpace(tenantID), strings.TrimSpace(runID), strings.TrimSpace(owner)
	if len(tenantID) == 0 {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("agent task direct claim is invalid")
	}
	if runID == "" || owner == "" || duration <= 0 {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("agent task direct claim is invalid")
	}
	var lastErr error
	for attempt := 0; attempt < 16; attempt++ {
		claim, found, err := s.claimAgentTaskRunOnce(ctx, tenantID, runID, owner, now, duration)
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
	return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("agent task direct claim retry exhausted: %w", lastErr)
}

var _ agentpersistence.AgentTaskRunDirectClaimRepository = (*AgentTaskRunStore)(nil)

func (s *AgentTaskRunStore) claimAgentTaskRunOnce(ctx context.Context, tenantID, runID, owner string, now time.Time, duration time.Duration) (claim agentpersistence.AgentTaskClaim, found bool, returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	defer rollbackSQLTransaction(tx, "direct Agent Task claim", &returnErr)
	turn, err := s.readyQueue.lockTurn(ctx, tx, agentRunKindTask, "", now)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	candidate, candidateFound, err := s.selectAgentTaskClaimCandidate(ctx, tx, tenantID, runID, now)
	if err != nil || !candidateFound {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	return s.claimAgentTaskCandidate(ctx, tx, turn, candidate, owner, now, duration)
}

func (s *AgentTaskRunStore) claimNextOnce(ctx context.Context, tenantID string, owner string, now time.Time, duration time.Duration) (claim agentpersistence.AgentTaskClaim, found bool, returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	defer rollbackSQLTransaction(tx, "next Agent Task claim", &returnErr)
	turn, err := s.readyQueue.lockTurn(ctx, tx, agentRunKindTask, "", now)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	candidate, candidateFound, err := s.selectAgentTaskClaimCandidate(ctx, tx, tenantID, "", now)
	if err != nil || !candidateFound {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	return s.claimAgentTaskCandidate(ctx, tx, turn, candidate, owner, now, duration)
}

func (s *AgentTaskRunStore) selectAgentTaskClaimCandidate(ctx context.Context, tx *sql.Tx, tenantID, runID string, now time.Time) (runClaimCandidate, bool, error) {
	predicate := agentTaskEligiblePredicate(now)
	if runID != "" {
		predicate = query.And(predicate, query.Equal("run_id", runID))
	}
	builder := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Alias(runReadyQueueCandidateAlias).Projections(runReadyQueueProjections(runClaimCandidateColumns)...).Where(predicate).Limit(1)
	// This repository path is already scoped to one tenant. Every candidate
	// would join the same tenant fairness row, so sorting the whole tenant queue
	// by that constant only makes claim cost grow with backlog width. Global
	// cross-tenant recovery keeps the fairness join in claimNextForWorkerOnce.
	builder = builder.OrderBy(runReadyQueueFIFOOrder()...)
	statement, args, err := buildRunClaimQuery(s.store, builder)
	if err != nil {
		return runClaimCandidate{}, false, err
	}
	candidate, err := scanRunClaimCandidate(tx.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return runClaimCandidate{}, false, nil
	}
	return candidate, err == nil, err
}

func (s *AgentTaskRunStore) claimAgentTaskCandidate(ctx context.Context, tx *sql.Tx, turn runReadyQueueTurn, candidate runClaimCandidate, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	token, expires := candidate.fence+1, now.Add(duration)
	statement, args, err := agentTaskClaimUpdate(s.store, candidate.scopeKey, candidate.runID, owner, token, candidate.fence, expires, now)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil || !updated {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	if err = s.readyQueue.advanceTurns(ctx, tx, turn, agentRunKindTask, "", candidate.scopeKey, "", now); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	load, loadArgs, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, candidate.scopeKey).
		Columns(agentTaskProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", candidate.runID))).Limit(1).Build()
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	run, physical, err := scanAgentTaskProjection(tx.QueryRowContext(ctx, load, loadArgs...))
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("load claimed Agent Task Run: %w", err)
	}
	if physical.fence != token || run.Lease.Owner != owner || timeMillisValue(run.Lease.ExpiresAt) != expires.UnixMilli() || run.Status != agentmodel.AgentTaskRunRunning {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("claimed Agent Task Run %q physical lease projection drift", candidate.runID)
	}
	claimed := []agentmodel.AgentTaskRun{run}
	if err = s.hydrateAgentTaskReadModel(ctx, tx, claimed); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	run = claimed[0]
	run.Attempts = append(run.Attempts, agentmodel.AgentTaskAttempt{Number: run.Attempt, StartedAt: now})
	if err = tx.Commit(); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	return agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease}, true, nil
}
