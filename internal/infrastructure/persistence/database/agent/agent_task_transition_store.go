package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

// Every transition in this file is fenced by the immutable Run identity plus
// the current status/revision or lease owner/token. READ COMMITTED lets that
// physical CAS decide the winner without PostgreSQL SSI aborting independent
// Runs merely because their updates touch the same indexes.
const agentTaskTransitionIsolation = sql.LevelReadCommitted

func (s *AgentTaskRunStore) Heartbeat(ctx context.Context, tenantID, runID string, owner string, token int64, now time.Time, duration time.Duration) (heartbeatResult agentpersistence.AgentTaskHeartbeatResult, returnErr error) {
	expires := now.Add(duration)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: agentTaskTransitionIsolation})
	if err != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback Agent Task heartbeat: %w", rollbackErr))
		}
	}()
	leasePredicate := query.And(
		agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", runID), query.Equal("status", string(agentmodel.AgentTaskRunRunning)),
		query.Equal("lease_owner", owner), query.Equal("fencing_token", token), query.GreaterThan("lease_expires_at", now.UnixMilli()),
	)
	read, readArgs, buildErr := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Columns(agentTaskProjectionColumns()...).Where(leasePredicate).Limit(1).Build()
	if buildErr != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, buildErr
	}
	run, _, err := scanAgentTaskProjection(tx.QueryRowContext(ctx, read, readArgs...))
	if errors.Is(err, sql.ErrNoRows) {
		return agentpersistence.AgentTaskHeartbeatResult{Lost: true}, nil
	}
	if err != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, err
	}
	previousRevision := run.Revision
	run.Lease.ExpiresAt, run.UpdatedAt, run.Revision = expires, now, run.Revision+1
	payload, marshalErr := marshalAgentTaskValueSnapshot(run)
	if marshalErr != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, fmt.Errorf("encode heartbeat Agent Task Run: %w", marshalErr)
	}
	persistBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Set("lease_expires_at", expires.UnixMilli()).Set("payload_json", payload).Set("updated_at", now.UnixMilli()).Where(query.And(leasePredicate, query.Equal("task_revision", previousRevision)))
	persist, persistArgs, buildErr := setAgentTaskRuntimeProjection(persistBuilder, run).Build()
	if buildErr != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, buildErr
	}
	result, err := tx.ExecContext(ctx, persist, persistArgs...)
	if err != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, err
	}
	updated, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, rowsErr
	}
	if !updated {
		return agentpersistence.AgentTaskHeartbeatResult{Lost: true}, nil
	}
	if err = tx.Commit(); err != nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, err
	}
	return agentpersistence.AgentTaskHeartbeatResult{Lease: agentmodel.AgentTaskLease{Owner: owner, FencingToken: token, ExpiresAt: expires}}, nil
}

func (s *AgentTaskRunStore) SaveRunning(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64) error {
	return retryAgentTaskStoreTransient(ctx, s.store.IsTransientError, func() error {
		return s.saveRunningOnce(ctx, run, owner, token)
	})
}

func (s *AgentTaskRunStore) saveRunningOnce(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64) (returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: agentTaskTransitionIsolation})
	if err != nil {
		return err
	}
	defer rollbackSQLTransaction(tx, "running Agent Task projection", &returnErr)
	read, readArgs, buildErr := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, run.TenantID).
		Columns(agentTaskProjectionColumns()...).Where(agentTaskLeasePredicate(run.ID, owner, token)).Limit(1).Build()
	if buildErr != nil {
		return buildErr
	}
	current, _, err := scanAgentTaskProjection(tx.QueryRowContext(ctx, read, readArgs...))
	if err == sql.ErrNoRows {
		return agentError("conflict", "agent.task.terminal_fence_rejected")
	} else if err != nil {
		return err
	}
	previousRevision := current.Revision

	run.ToolCallCount = current.ToolCallCount
	run.MemoryPreference = current.MemoryPreference
	run.MemoryContext = current.MemoryContext
	run.Evidence.Memory = mergeAgentMemoryEvidence(current.Evidence.Memory, run.Evidence.Memory)
	if run.Revision <= current.Revision {
		run.Revision = current.Revision + 1
	}
	payload, err := marshalAgentTaskValueSnapshot(run)
	if err != nil {
		return err
	}
	next := timeMillis(run.NextAttemptAt)
	statementBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, run.TenantID).
		Set("status", string(run.Status)).Set("ready_at", next).Set("kernel_retry_at", next).Set("memory_candidate_state", memoryCandidateState(run.Evidence.Memory)).Set("payload_json", payload).Set("updated_at", run.UpdatedAt.UnixMilli()).
		Where(query.And(agentTaskLeasePredicate(run.ID, owner, token), query.Equal("task_revision", previousRevision)))
	statement, args, buildErr := setAgentTaskRuntimeProjection(statementBuilder, run).Build()
	if buildErr != nil {
		return buildErr
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	updated, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return rowsErr
	}
	if !updated {
		return agentError("conflict", "agent.task.terminal_fence_rejected")
	}
	return tx.Commit()
}

func mergeAgentMemoryEvidence(frozen, incoming *agentsdk.AgentMemoryEvidence) *agentsdk.AgentMemoryEvidence {
	if frozen == nil && incoming == nil {
		return nil
	}
	if frozen == nil {
		out := *incoming
		out.Candidates = append([]agentsdk.AgentMemoryCandidate(nil), incoming.Candidates...)
		out.CandidateReceipts = append([]agentsdk.AgentMemoryCandidateReceipt(nil), incoming.CandidateReceipts...)
		return &out
	}
	out := *frozen
	out.Receipts = append([]agentsdk.MemoryContextReceipt(nil), frozen.Receipts...)
	if incoming != nil {
		out.Candidates = append([]agentsdk.AgentMemoryCandidate(nil), incoming.Candidates...)
		if len(frozen.CandidateReceipts) == 0 {
			out.CandidateReceipts = append([]agentsdk.AgentMemoryCandidateReceipt(nil), incoming.CandidateReceipts...)
		} else {
			out.CandidateReceipts = append([]agentsdk.AgentMemoryCandidateReceipt(nil), frozen.CandidateReceipts...)
		}
	}
	return &out
}

func (s *AgentTaskRunStore) SaveWaitingApproval(ctx context.Context, run agentmodel.AgentTaskRun, expectedRevision int64) (returnErr error) {
	if run.Approval == nil || run.Approval.ProposalID == "" {
		return agentError("conflict", "agent.task.approval_state_conflict")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: agentTaskTransitionIsolation})
	if err != nil {
		return err
	}
	defer rollbackSQLTransaction(tx, "waiting Agent Task approval", &returnErr)
	payload, err := marshalAgentTaskValueSnapshot(run)
	if err != nil {
		return err
	}
	statement, args, buildErr := agentTaskStatusUpdate(
		s.store, run, payload, agentmodel.AgentTaskRunWaitingApproval, expectedRevision,
		query.Equal("task_approval_proposal_id", run.Approval.ProposalID),
	)
	if buildErr != nil {
		return buildErr
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	updated, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return rowsErr
	}
	if !updated {
		return agentError("conflict", "agent.task.approval_state_conflict")
	}
	return tx.Commit()
}

func (s *AgentTaskRunStore) SaveTerminalOverride(ctx context.Context, run agentmodel.AgentTaskRun, expectedRevision int64) (returnErr error) {
	if !run.Status.Terminal() {
		return agentError("conflict", "agent.task.override_terminal_required")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: agentTaskTransitionIsolation})
	if err != nil {
		return err
	}
	defer rollbackSQLTransaction(tx, "terminal Agent Task override", &returnErr)
	payload, err := marshalAgentTaskValueSnapshot(run)
	if err != nil {
		return err
	}
	statementBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, run.TenantID).
		Set("payload_json", payload).Set("updated_at", run.UpdatedAt.UnixMilli()).Where(query.And(
		agentTaskStatusPredicate(run.ID, run.Status), query.Equal("task_revision", expectedRevision),
	))
	statement, args, buildErr := setAgentTaskRuntimeProjection(statementBuilder, run).Build()
	if buildErr != nil {
		return buildErr
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	updated, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return rowsErr
	}
	if !updated {
		return agentError("conflict", "agent.task.override_state_conflict")
	}
	if err = s.persistPendingAgentTaskOperatorAction(ctx, tx, run); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *AgentTaskRunStore) RequestCancel(ctx context.Context, tenantID, runID, reason string, now time.Time) (agentmodel.AgentTaskRun, bool, error) {
	run, found, err := s.Get(ctx, tenantID, runID)
	if err != nil || !found {
		return run, false, err
	}
	if run.Status.Terminal() || run.CancelRequestedAt != nil {
		return run, true, nil
	}
	previousRevision := run.Revision
	run.CancelRequestedAt, run.CancellationReason, run.UpdatedAt, run.Revision = &now, reason, now, run.Revision+1
	payload, marshalErr := marshalAgentTaskValueSnapshot(run)
	if marshalErr != nil {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("encode cancelled Agent Task Run: %w", marshalErr)
	}
	statementBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Set("status", string(run.Status)).Set("payload_json", payload).Set("updated_at", now.UnixMilli()).Where(query.And(
		agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", runID), query.Equal("task_revision", previousRevision), query.Equal("task_cancel_requested_at", int64(0)),
	))
	statement, args, buildErr := setAgentTaskRuntimeProjection(statementBuilder, run).Build()
	if buildErr != nil {
		return agentmodel.AgentTaskRun{}, false, buildErr
	}
	result, err := s.db.ExecContext(ctx, statement, args...)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	updated, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return agentmodel.AgentTaskRun{}, false, rowsErr
	}
	if !updated {
		latest, _, getErr := s.Get(ctx, tenantID, runID)
		return latest, true, getErr
	}
	return run, false, nil
}

func (s *AgentTaskRunStore) SaveOperationalTransition(ctx context.Context, run agentmodel.AgentTaskRun, expectedStatus agentmodel.AgentTaskRunStatus, expectedRevision int64) (returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: agentTaskTransitionIsolation})
	if err != nil {
		return err
	}
	defer rollbackSQLTransaction(tx, "Agent Task operational transition", &returnErr)
	payload, err := marshalAgentTaskValueSnapshot(run)
	if err != nil {
		return err
	}
	statement, args, buildErr := agentTaskStatusUpdate(s.store, run, payload, expectedStatus, expectedRevision)
	if buildErr != nil {
		return buildErr
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	updated, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return rowsErr
	}
	if !updated {
		return agentError("conflict", "agent.task.operation_state_conflict")
	}
	if err = s.persistPendingAgentTaskOperatorAction(ctx, tx, run); err != nil {
		return err
	}
	return tx.Commit()
}
