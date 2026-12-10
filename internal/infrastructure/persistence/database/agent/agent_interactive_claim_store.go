package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	"github.com/domainry/domainry-orm/query"
)

func (s *AgentTaskRunStore) ClaimInteractiveRun(ctx context.Context, tenantID, runID, owner string, now time.Time, leaseTTL time.Duration) (enterpriseinteractive.RunClaim, bool, error) {
	tenantID, runID, owner = strings.TrimSpace(tenantID), strings.TrimSpace(runID), strings.TrimSpace(owner)
	if tenantID == "" || runID == "" || owner == "" || leaseTTL <= 0 || now.IsZero() {
		return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("Interactive Run direct claim is invalid")
	}
	startedAt := time.Now()
	defer s.store.observeReadyQueueClaim(readyQueueClaimInteractive, startedAt)
	return s.retryInteractiveClaim(ctx, func() (enterpriseinteractive.RunClaim, bool, error) {
		return s.claimInteractiveRunOnce(ctx, tenantID, runID, owner, now.UTC(), leaseTTL)
	})
}

func (s *AgentTaskRunStore) ClaimNextInteractiveRun(ctx context.Context, owner string, now time.Time, leaseTTL time.Duration) (enterpriseinteractive.RunClaim, bool, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" || leaseTTL <= 0 || now.IsZero() {
		return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("Interactive Run recovery claim is invalid")
	}
	startedAt := time.Now()
	defer s.store.observeReadyQueueClaim(readyQueueClaimInteractive, startedAt)
	return s.retryInteractiveClaim(ctx, func() (enterpriseinteractive.RunClaim, bool, error) {
		return s.claimInteractiveRunOnce(ctx, "", "", owner, now.UTC(), leaseTTL)
	})
}

func (s *AgentTaskRunStore) retryInteractiveClaim(ctx context.Context, claim func() (enterpriseinteractive.RunClaim, bool, error)) (enterpriseinteractive.RunClaim, bool, error) {
	var lastErr error
	for attempt := 0; attempt < 16; attempt++ {
		value, found, err := claim()
		if err == nil {
			return value, found, nil
		}
		if !s.store.IsTransientError(err) {
			return enterpriseinteractive.RunClaim{}, false, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return enterpriseinteractive.RunClaim{}, false, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * time.Millisecond):
		}
	}
	return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("Interactive Run claim retry exhausted: %w", lastErr)
}

func (s *AgentTaskRunStore) claimInteractiveRunOnce(ctx context.Context, tenantID, runID, owner string, now time.Time, leaseTTL time.Duration) (claim enterpriseinteractive.RunClaim, found bool, returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	defer rollbackSQLTransaction(tx, "Interactive Run claim", &returnErr)
	turn, err := s.readyQueue.lockTurn(ctx, tx, agentRunKindInteractive, "", now)
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}

	predicates := []query.Predicate{interactiveRunEligiblePredicate(now)}
	if runID != "" {
		predicates = append(predicates, query.Equal("run_id", runID))
	}
	var statement string
	var args []any
	if tenantID != "" {
		builder := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
			Alias(runReadyQueueCandidateAlias).Projections(runReadyQueueProjections(runClaimCandidateColumns)...).Where(query.And(predicates...)).Limit(1)
		builder = builder.OrderBy(runReadyQueueFIFOOrder()...)
		statement, args, err = buildRunClaimQuery(s.store, builder)
	} else {
		builder := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Alias(runReadyQueueCandidateAlias).
			Projections(runReadyQueueProjections(runClaimCandidateColumns)...).Where(query.And(predicates...)).Limit(1)
		builder = applyRunReadyQueueFairness(builder, runReadyQueueKey(agentRunKindInteractive, ""), "user_id")
		statement, args, err = buildRunClaimQuery(s.store, builder)
	}
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	candidate, err := scanRunClaimCandidate(tx.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return enterpriseinteractive.RunClaim{}, false, nil
	}
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	token, expiresAt := candidate.fence+1, now.Add(leaseTTL)
	update, updateArgs, err := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, candidate.scopeKey).
		Set("lease_owner", owner).Set("fencing_token", token).Set("lease_expires_at", expiresAt.UnixMilli()).
		Set("kernel_lease_owner", owner).Set("kernel_fencing_token", token).
		Where(query.And(query.Equal("run_id", candidate.runID), query.Equal("fencing_token", candidate.fence), interactiveRunEligiblePredicate(now))).Build()
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	result, err := tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	if !updated {
		return enterpriseinteractive.RunClaim{}, false, nil
	}
	if err = s.readyQueue.advanceTurns(ctx, tx, turn, agentRunKindInteractive, "", candidate.scopeKey, candidate.userID.String, now); err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	load, loadArgs, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, candidate.scopeKey).
		Columns(interactiveRunProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindInteractive), query.Equal("run_id", candidate.runID))).Limit(1).Build()
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	run, physical, err := scanInteractiveRunProjection(tx.QueryRowContext(ctx, load, loadArgs...))
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("load claimed Interactive Run: %w", err)
	}
	if physical.fence != token || physical.leaseOwner != owner || physical.leaseExpiresAt != expiresAt.UnixMilli() {
		return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("claimed Interactive Run %q physical lease projection drift", candidate.runID)
	}
	if err = tx.Commit(); err != nil {
		return enterpriseinteractive.RunClaim{}, false, err
	}
	if expiredAt, takeover := candidate.takeoverLeaseExpiry(now); takeover {
		s.store.observeLeaseTakeover(readyQueueClaimInteractive, expiredAt, now)
	}
	envelope, envelopeFound, err := s.getHarnessRunEnvelope(ctx, run.TenantID, agentRunKindInteractive, run.ID)
	if err != nil {
		return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("load claimed Interactive Harness envelope: %w", err)
	}
	if !envelopeFound {
		return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("claimed Interactive Run %q has no Harness envelope", run.ID)
	}
	claim = enterpriseinteractive.RunClaim{Run: run, Envelope: envelope, Owner: owner, Fence: token, ExpiresAt: expiresAt}
	if !claim.Valid() {
		return enterpriseinteractive.RunClaim{}, false, fmt.Errorf("claimed Interactive Run %q is invalid", run.ID)
	}
	return claim, true, nil
}

func (s *AgentTaskRunStore) HeartbeatInteractiveRun(ctx context.Context, lease enterpriseinteractive.RunLease, now time.Time, leaseTTL time.Duration) (retained bool, returnErr error) {
	if !lease.Valid() || now.IsZero() || leaseTTL <= 0 {
		return false, fmt.Errorf("Interactive Run heartbeat is invalid")
	}
	defer func() {
		s.store.observeLeaseHeartbeat(readyQueueClaimInteractive, !retained, returnErr)
	}()
	expiresAt := now.UTC().Add(leaseTTL)
	statement, args, err := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, lease.TenantID).
		Set("lease_expires_at", expiresAt.UnixMilli()).Where(query.And(
		agentRunKindPredicate(agentRunKindInteractive), query.Equal("run_id", lease.RunID), query.Equal("status", string(agentmodel.AgentInteractiveRunRunning)),
		query.Equal("lease_owner", lease.Owner), query.Equal("fencing_token", lease.Fence), query.Equal("kernel_lease_owner", lease.Owner), query.Equal("kernel_fencing_token", lease.Fence),
		query.GreaterThan("lease_expires_at", now.UTC().UnixMilli()),
	)).Build()
	if err != nil {
		return false, err
	}
	result, err := s.db.ExecContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	return agentTaskExactlyOneRow(result)
}

func interactiveRunEligiblePredicate(now time.Time) query.Predicate {
	return query.And(
		agentRunKindPredicate(agentRunKindInteractive),
		query.Equal("status", string(agentmodel.AgentInteractiveRunRunning)),
		query.LessThanOrEqual("ready_at", now.UTC().UnixMilli()),
		query.LessThanOrEqual("lease_expires_at", now.UTC().UnixMilli()),
	)
}

var _ enterpriseinteractive.ExecutionRepository = (*AgentTaskRunStore)(nil)
