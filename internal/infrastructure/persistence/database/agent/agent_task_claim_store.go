package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

func decodeClaimKernelState(candidate runClaimCandidate, kind string) (harness.State, error) {
	var state harness.State
	if err := json.Unmarshal(candidate.kernelStateJSON, &state); err != nil {
		return harness.State{}, fmt.Errorf("decode claimed %s Kernel state: %w", kind, err)
	}
	validationErr := state.Validate()
	actualDigest := harness.NewDigest(candidate.kernelStateJSON)
	// Revision zero has no Journal entry yet, so admission stores the digest of
	// the queued state itself. After the first Decision, kernel_commit_digest is
	// deliberately the digest of the complete immutable CommitRequest, not the
	// state JSON. Comparing that commit digest with the state digest rejects
	// every legitimate retry/takeover after revision zero.
	digestDrift := candidate.kernelRevision == 0 && actualDigest != harness.Digest(candidate.kernelCommitDigest)
	if validationErr != nil || state.RunID() != harness.RunID(candidate.runID) || state.Sequence() != uint64(candidate.kernelRevision) ||
		string(state.Status()) != candidate.kernelStatus || digestDrift {
		return harness.State{}, fmt.Errorf(
			"claimed %s Kernel physical projection drift: run=%q state_run=%q revision=%d state_sequence=%d status=%q state_status=%q digest=%q state_digest=%q validation=%v",
			kind, candidate.runID, state.RunID(), candidate.kernelRevision, state.Sequence(), candidate.kernelStatus, state.Status(), candidate.kernelCommitDigest, actualDigest, validationErr,
		)
	}
	return state, nil
}

func newClaimKernelActivation(candidate runClaimCandidate, owner string, token int64, now time.Time) (*harnessBatchCommitItem, error) {
	state, err := decodeClaimKernelState(candidate, "Task")
	if err != nil {
		return nil, err
	}
	var signal harness.Signal
	switch agentmodel.AgentTaskRunStatus(candidate.status) {
	case agentmodel.AgentTaskRunPending:
		if state.Status() != harness.RunStateQueued {
			return nil, fmt.Errorf("pending Task Kernel state %q is invalid", state.Status())
		}
		signal = harness.StartSignal{Sequence: state.Sequence() + 1, OccurredAt: now.UTC().UnixMilli()}
	case agentmodel.AgentTaskRunRetryScheduled:
		if state.Status() != harness.RunStateRetryScheduled {
			return nil, fmt.Errorf("retry Task Kernel state %q is invalid", state.Status())
		}
		signal = harness.RetryReadySignal{Sequence: state.Sequence() + 1, OccurredAt: now.UTC().UnixMilli()}
	case agentmodel.AgentTaskRunRunning:
		if state.Status() != harness.RunStateRunning && state.Status() != harness.RunStateWaiting {
			return nil, fmt.Errorf("takeover Task Kernel state %q is invalid", state.Status())
		}
		return nil, nil
	default:
		return nil, fmt.Errorf("Task claim status %q is invalid", candidate.status)
	}
	decision, err := harness.NewStateMachineKernel().Advance(state, signal)
	if err != nil {
		return nil, fmt.Errorf("activate claimed Task Kernel: %w", err)
	}
	request := harness.CommitRequest{
		RunNamespace: agentRunKindTask, ScopeKey: candidate.scopeKey, ExpectedRevision: state.Sequence(),
		Fence: harness.LeaseFence{Owner: owner, Token: token}, Decision: decision,
	}
	item, err := newHarnessBatchCommitItem(0, request)
	if err != nil {
		return nil, err
	}
	return &item, nil
}

func (s *AgentTaskRunStore) ClaimNext(ctx context.Context, tenantID string, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	startedAt := time.Now()
	defer s.store.observeReadyQueueClaim(readyQueueClaimTask, startedAt)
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
	startedAt := time.Now()
	defer s.store.observeReadyQueueClaim(readyQueueClaimTask, startedAt)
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

// ClaimAgentTaskRunWithCommittedState returns the exact Kernel projection
// produced by PostgreSQL's atomic Claim+Start statement. Application uses it
// only as an in-process session bootstrap; non-atomic dialects return an empty
// proof and continue through the normal durable reload path.
func (s *AgentTaskRunStore) ClaimAgentTaskRunWithCommittedState(ctx context.Context, tenantID, runID, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, harness.CommittedState, bool, error) {
	tenantID, runID, owner = strings.TrimSpace(tenantID), strings.TrimSpace(runID), strings.TrimSpace(owner)
	if tenantID == "" || runID == "" || owner == "" || duration <= 0 {
		return agentpersistence.AgentTaskClaim{}, harness.CommittedState{}, false, fmt.Errorf("agent task direct claim is invalid")
	}
	startedAt := time.Now()
	defer s.store.observeReadyQueueClaim(readyQueueClaimTask, startedAt)
	var lastErr error
	for attempt := 0; attempt < 16; attempt++ {
		claim, committed, found, err := s.claimAgentTaskRunWithCommittedStateOnce(ctx, tenantID, runID, owner, now, duration)
		if err == nil {
			return claim, committed, found, nil
		}
		if !s.store.IsTransientError(err) {
			return agentpersistence.AgentTaskClaim{}, harness.CommittedState{}, false, err
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return agentpersistence.AgentTaskClaim{}, harness.CommittedState{}, false, ctx.Err()
		case <-time.After(time.Duration(attempt+1) * time.Millisecond):
		}
	}
	return agentpersistence.AgentTaskClaim{}, harness.CommittedState{}, false, fmt.Errorf("agent task direct claim retry exhausted: %w", lastErr)
}

func (s *AgentTaskRunStore) claimAgentTaskRunWithCommittedStateOnce(ctx context.Context, tenantID, runID, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, harness.CommittedState, bool, error) {
	if engine := s.store.DatabaseEngine(); engine != nil && engine.SupportsAgentTaskAtomicClaim() {
		candidate, candidateFound, err := s.selectAgentTaskClaimCandidateOptimistically(ctx, tenantID, runID, now)
		if err != nil || !candidateFound {
			return agentpersistence.AgentTaskClaim{}, harness.CommittedState{}, false, err
		}
		claim, found, supported, claimErr := s.claimAgentTaskCandidateAtomically(ctx, candidate, owner, now, duration)
		if claimErr != nil {
			return agentpersistence.AgentTaskClaim{}, harness.CommittedState{}, false, claimErr
		}
		if supported {
			if !found {
				return agentpersistence.AgentTaskClaim{}, harness.CommittedState{}, false, nil
			}
			committed, committedErr := committedStateFromAtomicTaskClaim(candidate, owner, claim.Lease.FencingToken, now)
			return claim, committed, true, committedErr
		}
	}
	claim, found, err := s.claimAgentTaskRunOnce(ctx, tenantID, runID, owner, now, duration)
	return claim, harness.CommittedState{}, found, err
}

func committedStateFromAtomicTaskClaim(candidate runClaimCandidate, owner string, token int64, now time.Time) (harness.CommittedState, error) {
	var state harness.State
	digest := harness.Digest(candidate.kernelCommitDigest)
	activation, err := newClaimKernelActivation(candidate, owner, token, now)
	if err != nil {
		return harness.CommittedState{}, err
	}
	if activation != nil {
		state = activation.request.Decision.Transition.After.Clone()
		digest = activation.commitDigest
	} else if err = json.Unmarshal(candidate.kernelStateJSON, &state); err != nil {
		return harness.CommittedState{}, fmt.Errorf("decode atomic Task claim committed state: %w", err)
	}
	committed := harness.CommittedState{
		RunNamespace: agentRunKindTask, ScopeKey: candidate.scopeKey, Revision: state.Sequence(),
		Fence: harness.LeaseFence{Owner: owner, Token: token}, Digest: digest, MemoryRead: candidate.memoryRead, State: state,
	}
	if !committed.Valid() {
		return harness.CommittedState{}, fmt.Errorf("atomic Task claim committed state is invalid")
	}
	return committed, nil
}

var _ agentpersistence.AgentTaskRunDirectClaimRepository = (*AgentTaskRunStore)(nil)

func (s *AgentTaskRunStore) claimAgentTaskRunOnce(ctx context.Context, tenantID, runID, owner string, now time.Time, duration time.Duration) (claim agentpersistence.AgentTaskClaim, found bool, returnErr error) {
	if engine := s.store.DatabaseEngine(); engine != nil && engine.SupportsAgentTaskAtomicClaim() {
		candidate, candidateFound, err := s.selectAgentTaskClaimCandidateOptimistically(ctx, tenantID, runID, now)
		if err != nil || !candidateFound {
			return agentpersistence.AgentTaskClaim{}, false, err
		}
		claim, found, supported, err := s.claimAgentTaskCandidateAtomically(ctx, candidate, owner, now, duration)
		if err != nil || supported {
			return claim, found, err
		}
	}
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

func (s *AgentTaskRunStore) selectAgentTaskClaimCandidateOptimistically(ctx context.Context, tenantID, runID string, now time.Time) (runClaimCandidate, bool, error) {
	predicate := agentTaskEligiblePredicate(now)
	if runID != "" {
		predicate = query.And(predicate, query.Equal("run_id", runID))
	}
	builder := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Alias(runReadyQueueCandidateAlias).Projections(runReadyQueueProjections(runClaimCandidateColumns)...).
		Where(predicate).OrderBy(runReadyQueueFIFOOrder()...).Limit(1)
	statement, args, err := builder.Build()
	if err != nil {
		return runClaimCandidate{}, false, err
	}
	candidate, err := scanRunClaimCandidate(s.db.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return runClaimCandidate{}, false, nil
	}
	return candidate, err == nil, err
}

func (s *AgentTaskRunStore) claimAgentTaskCandidateAtomically(ctx context.Context, candidate runClaimCandidate, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, bool, error) {
	claim, found, supported, err := s.claimAgentTaskCandidateAtomicallyWithDatabase(ctx, s.db, candidate, owner, now, duration)
	if err == nil && supported && found {
		if expiredAt, takeover := candidate.takeoverLeaseExpiry(now); takeover {
			s.store.observeLeaseTakeover(readyQueueClaimTask, expiredAt, now)
		}
	}
	return claim, found, supported, err
}

func (s *AgentTaskRunStore) claimAgentTaskCandidateAtomicallyWithDatabase(ctx context.Context, database interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, candidate runClaimCandidate, owner string, now time.Time, duration time.Duration) (agentpersistence.AgentTaskClaim, bool, bool, error) {
	token, expires := candidate.fence+1, now.Add(duration)
	activation, err := newClaimKernelActivation(candidate, owner, token, now)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, true, err
	}
	builder, err := agentTaskClaimUpdateBuilder(s.store, candidate.scopeKey, candidate.runID, owner, token, candidate.fence, expires, now, activation)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, true, err
	}
	plan := agentdriver.AgentTaskAtomicClaimPlan{
		RunUpdate: builder, ReturningColumns: agentTaskProjectionColumns(),
		ReadyQueueTable: agentTaskReadyQueueTable, ReadyQueueTenantID: candidate.scopeKey, ReadyQueueRunID: candidate.runID,
		SchedulerSequence: agentRunSchedulerSequence, SchedulerScopeTable: agentRunSchedulerScopeTable,
		SchedulerQueueKey: runReadyQueueKey(agentRunKindTask, ""), SchedulerTenantID: candidate.scopeKey, SchedulerUpdatedAt: now.UTC().UnixMilli(),
	}
	if activation != nil {
		transition := activation.request.Decision.Transition
		plan.Journal = &agentdriver.HarnessAtomicInsert{Table: harnessRunJournalTable,
			Columns: []string{"run_namespace", "scope_key", "run_id", "sequence", "signal_kind", "decision_digest", "commit_digest", "commit_json", "occurred_at"},
			Values:  []any{activation.request.RunNamespace, activation.request.ScopeKey, string(transition.After.RunID()), int64(transition.Sequence), string(transition.Signal), string(activation.decisionDigest), string(activation.commitDigest), activation.commitJSON, transition.OccurredAt}}
		plan.DeleteReadyQueue = true
	}
	statement, args, supported, err := s.store.DatabaseEngine().BuildAgentTaskAtomicClaim(s.store.Renderer(), plan)
	if err != nil || !supported {
		return agentpersistence.AgentTaskClaim{}, false, supported, err
	}
	run, physical, err := scanAgentTaskProjection(database.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return agentpersistence.AgentTaskClaim{}, false, true, nil
	}
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, true, err
	}
	if physical.fence != token || run.Lease.Owner != owner || timeMillisValue(run.Lease.ExpiresAt) != expires.UnixMilli() || run.Status != agentmodel.AgentTaskRunRunning {
		return agentpersistence.AgentTaskClaim{}, false, true, fmt.Errorf("claimed Agent Task Run %q physical lease projection drift", candidate.runID)
	}
	run.Attempts = append(run.Attempts, agentmodel.AgentTaskAttempt{Number: run.Attempt, StartedAt: now})
	return agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease}, true, true, nil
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
	return s.selectAgentTaskClaimCandidateWhere(ctx, tx, tenantID, predicate)
}

func (s *AgentTaskRunStore) selectAgentTaskTakeoverCandidate(ctx context.Context, tx *sql.Tx, tenantID string, now time.Time) (runClaimCandidate, bool, error) {
	return s.selectAgentTaskClaimCandidateWhere(ctx, tx, tenantID, query.And(
		agentRunKindPredicate(agentRunKindTask),
		query.Equal("status", string(agentmodel.AgentTaskRunRunning)),
		query.LessThanOrEqual("lease_expires_at", now.UnixMilli()),
	))
}

func (s *AgentTaskRunStore) selectAgentTaskClaimCandidateWhere(ctx context.Context, tx *sql.Tx, tenantID string, predicate query.Predicate) (runClaimCandidate, bool, error) {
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
	activation, err := newClaimKernelActivation(candidate, owner, token, now)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	statement, args, returnsProjection, err := agentTaskClaimUpdate(s.store, candidate.scopeKey, candidate.runID, owner, token, candidate.fence, expires, now, activation)
	if err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	var run agentmodel.AgentTaskRun
	var physical agentTaskPhysicalProjection
	if returnsProjection {
		run, physical, err = scanAgentTaskProjection(tx.QueryRowContext(ctx, statement, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return agentpersistence.AgentTaskClaim{}, false, nil
		}
		if err != nil {
			return agentpersistence.AgentTaskClaim{}, false, err
		}
	} else {
		result, execErr := tx.ExecContext(ctx, statement, args...)
		if execErr != nil {
			return agentpersistence.AgentTaskClaim{}, false, execErr
		}
		updated, rowsErr := agentTaskExactlyOneRow(result)
		if rowsErr != nil || !updated {
			return agentpersistence.AgentTaskClaim{}, false, rowsErr
		}
	}
	if activation != nil {
		request := activation.request
		if err = (&HarnessCommitStore{store: s.store}).insertJournal(ctx, tx, request, activation.decisionDigest, activation.commitDigest, activation.commitJSON); err != nil {
			return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("insert claimed Task Kernel Journal: %w", err)
		}
	}
	if err = s.syncAgentTaskReadyQueue(ctx, tx, agentmodel.AgentTaskRun{ID: candidate.runID, TenantID: candidate.scopeKey, Status: agentmodel.AgentTaskRunRunning}); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	if !returnsProjection {
		load, loadArgs, loadErr := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, candidate.scopeKey).
			Columns(agentTaskProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", candidate.runID))).Limit(1).Build()
		if loadErr != nil {
			return agentpersistence.AgentTaskClaim{}, false, loadErr
		}
		run, physical, err = scanAgentTaskProjection(tx.QueryRowContext(ctx, load, loadArgs...))
		if err != nil {
			return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("load claimed Agent Task Run: %w", err)
		}
	}
	if physical.fence != token || run.Lease.Owner != owner || timeMillisValue(run.Lease.ExpiresAt) != expires.UnixMilli() || run.Status != agentmodel.AgentTaskRunRunning {
		return agentpersistence.AgentTaskClaim{}, false, fmt.Errorf("claimed Agent Task Run %q physical lease projection drift", candidate.runID)
	}
	claimed := []agentmodel.AgentTaskRun{run}
	// A brand-new pending Task has no Tool, operator-action, attempt-history or
	// Memory-receipt side rows. Hydrating four read-model collections here made
	// every first claim pay recovery cost. Retry and takeover claims still load
	// their prior-attempt evidence.
	if candidate.status != string(agentmodel.AgentTaskRunPending) {
		if err = s.hydrateAgentTaskReadModel(ctx, tx, claimed); err != nil {
			return agentpersistence.AgentTaskClaim{}, false, err
		}
	}
	run = claimed[0]
	run.Attempts = append(run.Attempts, agentmodel.AgentTaskAttempt{Number: run.Attempt, StartedAt: now})
	if err = s.readyQueue.advanceTurns(ctx, tx, turn, agentRunKindTask, "", candidate.scopeKey, "", now); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	if err = tx.Commit(); err != nil {
		return agentpersistence.AgentTaskClaim{}, false, err
	}
	if expiredAt, takeover := candidate.takeoverLeaseExpiry(now); takeover {
		s.store.observeLeaseTakeover(readyQueueClaimTask, expiredAt, now)
	}
	return agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease}, true, nil
}
