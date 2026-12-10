package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type AgentTaskRunStore struct {
	store            *Store
	db               modulehost.Database
	readyQueue       *runReadyQueueScheduler
	harnessCommits   *HarnessCommitStore
	harnessCommitErr error
}

func RegisterAgentTaskWorkerScope(ctx context.Context, store *Store, executor modulehost.Executor, tenantID string, updatedAt time.Time) error {
	if store == nil {
		return fmt.Errorf("agent task worker scope store unavailable")
	}
	return store.registerWorkerScope(ctx, executor, tenantID, updatedAt.UTC())
}

func NewAgentTaskRunStore(store *Store) *AgentTaskRunStore {
	if store == nil {
		return &AgentTaskRunStore{}
	}
	return &AgentTaskRunStore{store: store, db: store.Database(), readyQueue: &runReadyQueueScheduler{store: store}}
}

func (s *AgentTaskRunStore) BindHarnessProjectionHandlers(handlers ...HarnessProjectionHandler) error {
	if s == nil || s.store == nil {
		return fmt.Errorf("Agent Task Run store unavailable")
	}
	if s.harnessCommits != nil || s.harnessCommitErr != nil {
		return fmt.Errorf("Task Harness projection registry is already bound")
	}
	commits, err := NewHarnessCommitStore(s.store, handlers...)
	if err != nil {
		s.harnessCommitErr = err
		return fmt.Errorf("bind Task Harness projection registry: %w", err)
	}
	s.harnessCommits = commits
	return nil
}

func (s *AgentTaskRunStore) LoadPendingChildJoin(ctx context.Context) (harness.ChildJoinBatch, bool, error) {
	if s == nil || s.harnessCommits == nil {
		if s != nil && s.harnessCommitErr != nil {
			return harness.ChildJoinBatch{}, false, fmt.Errorf("initialize child supervision store: %w", s.harnessCommitErr)
		}
		return harness.ChildJoinBatch{}, false, fmt.Errorf("child supervision store is not bound")
	}
	return s.harnessCommits.LoadPendingChildJoin(ctx)
}

func (s *AgentTaskRunStore) Create(ctx context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, bool, error) {
	return agentmodel.AgentTaskRun{}, false, fmt.Errorf("legacy Task Run admission without a frozen Harness envelope is not supported")
}

func (s *AgentTaskRunStore) CreateTaskRun(ctx context.Context, run agentmodel.AgentTaskRun, envelope harness.RunEnvelope) (agentmodel.AgentTaskRun, bool, error) {
	if envelope.Validate() != nil || envelope.ID() != harness.RunID(run.ID) || envelope.Mode() != harness.RunModeTask {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("Task Harness envelope is invalid")
	}
	return s.create(ctx, run, &envelope)
}

func (s *AgentTaskRunStore) create(ctx context.Context, run agentmodel.AgentTaskRun, envelope *harness.RunEnvelope) (agentmodel.AgentTaskRun, bool, error) {
	run = prepareAgentTaskAdmissionFence(run)
	payload, err := marshalAgentTaskValueSnapshot(run)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("encode Agent Task Run: %w", err)
	}
	harnessAdmission, err := newHarnessAdmissionRecord(harness.RunID(run.ID), envelope)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	if harnessAdmission.parentRunID != nil {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("Task child Run admission requires an atomic parent transition")
	}
	values := []any{agentRunKindTask, run.TenantID, run.ID, run.IdempotencyKey, run.TaskKey, run.ProcessID, string(run.Status), timeMillis(run.NextAttemptAt), timeMillis(run.NextAttemptAt), run.Lease.Owner, run.Lease.FencingToken, timeMillisValue(run.Lease.ExpiresAt), run.Lease.Owner, run.Lease.FencingToken}
	values = append(values, agentTaskRuntimeProjectionValues(run)...)
	values = append(values, harnessAdmission.values()...)
	values = append(values, payload, run.CreatedAt.UnixMilli(), run.UpdatedAt.UnixMilli())
	statement, args, buildErr := query.NewTenantInsertBuilder(s.store.Renderer(), agentRunTable, run.TenantID).
		Columns(agentTaskRunColumns()...).Values(values...).Build()
	if buildErr != nil {
		return agentmodel.AgentTaskRun{}, false, buildErr
	}
	atomicAdmission, atomicErr := s.commitAgentTaskAdmissionAtomically(ctx, run, agentTaskRunColumns(), values)
	if atomicErr != nil {
		return agentmodel.AgentTaskRun{}, false, atomicErr
	}
	if atomicAdmission.Supported {
		if atomicAdmission.Applied {
			return run, false, nil
		}
		return s.loadReplayedTaskAdmission(ctx, run, envelope, agentError("conflict", "agent.task.idempotency_conflict"))
	}
	tx, txErr := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: agentTaskTransitionIsolation})
	if txErr != nil {
		return agentmodel.AgentTaskRun{}, false, txErr
	}
	_, err = tx.ExecContext(ctx, statement, args...)
	if err == nil {
		if queueErr := s.syncAgentTaskReadyQueue(ctx, tx, run); queueErr != nil {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				queueErr = errors.Join(queueErr, fmt.Errorf("rollback Agent Task admission after Ready Queue failure: %w", rollbackErr))
			}
			return agentmodel.AgentTaskRun{}, false, queueErr
		}
		if registerErr := RegisterAgentTaskWorkerScope(ctx, s.store, tx, run.TenantID, run.UpdatedAt); registerErr != nil {
			if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				registerErr = errors.Join(registerErr, fmt.Errorf("rollback Agent Task admission after Worker Scope failure: %w", rollbackErr))
			}
			return agentmodel.AgentTaskRun{}, false, registerErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return agentmodel.AgentTaskRun{}, false, commitErr
		}
		return run, false, nil
	}
	if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
		return agentmodel.AgentTaskRun{}, false, errors.Join(err, fmt.Errorf("rollback Agent Task admission: %w", rollbackErr))
	}
	return s.loadReplayedTaskAdmission(ctx, run, envelope, err)
}

func (s *AgentTaskRunStore) loadReplayedTaskAdmission(ctx context.Context, run agentmodel.AgentTaskRun, envelope *harness.RunEnvelope, cause error) (agentmodel.AgentTaskRun, bool, error) {
	existing, found, getErr := s.getByIdempotency(ctx, run.TenantID, run.IdempotencyKey)
	if getErr == nil && found {
		if envelope != nil {
			stored, envelopeFound, envelopeErr := s.getHarnessRunEnvelope(ctx, run.TenantID, agentRunKindTask, existing.ID)
			if envelopeErr != nil {
				return agentmodel.AgentTaskRun{}, false, envelopeErr
			}
			if !envelopeFound || !envelope.Equal(stored) {
				return agentmodel.AgentTaskRun{}, false, agentError("conflict", "agent.task.idempotency_conflict")
			}
		}
		if registerErr := RegisterAgentTaskWorkerScope(ctx, s.store, s.db, existing.TenantID, existing.UpdatedAt); registerErr != nil {
			return agentmodel.AgentTaskRun{}, false, registerErr
		}
		return existing, true, nil
	}
	if getErr != nil {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("read replayed Agent Task Run: %w", getErr)
	}
	return agentmodel.AgentTaskRun{}, false, cause
}

func prepareAgentTaskAdmissionFence(run agentmodel.AgentTaskRun) agentmodel.AgentTaskRun {
	run.Lease = agentmodel.AgentTaskLease{Owner: enterprisetask.RunLeaseOwner(run.ID), FencingToken: 1}
	return run
}

func (s *AgentTaskRunStore) getHarnessRunEnvelope(ctx context.Context, tenantID, kind, runID string) (harness.RunEnvelope, bool, error) {
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Columns(harnessEnvelopeProjectionColumns()...).Where(query.And(agentRunKindPredicate(kind), query.Equal("run_id", runID))).Limit(1).Build()
	if err != nil {
		return harness.RunEnvelope{}, false, err
	}
	var raw []byte
	var envelopeDigest, mode, inputContract, inputDigest, specDigest, kernelDigest, handlerDigest, releaseDigest, policyRevision, policyDigest sql.NullString
	var inputVersion int64
	var relationKind, parentNamespace, parentScopeKey, parentRunID, parentEffectID, joinPolicy sql.NullString
	var parentRowID sql.NullInt64
	var maxDepth, maxFanOut, maxParallelChildren, maxDelegatedCost, delegatedCost, lineageDepth int64
	var memoryRead bool
	if err := s.db.QueryRowContext(ctx, statement, args...).Scan(
		&raw, &envelopeDigest, &mode, &inputContract, &inputVersion, &inputDigest, &specDigest, &kernelDigest, &handlerDigest, &releaseDigest, &policyRevision, &policyDigest, &memoryRead,
		&relationKind, &parentNamespace, &parentScopeKey, &parentRunID, &parentEffectID, &parentRowID, &joinPolicy, &maxDepth, &maxFanOut, &maxParallelChildren, &maxDelegatedCost, &delegatedCost, &lineageDepth,
	); err == sql.ErrNoRows {
		return harness.RunEnvelope{}, false, nil
	} else if err != nil {
		return harness.RunEnvelope{}, false, err
	}
	if len(raw) == 0 {
		return harness.RunEnvelope{}, false, nil
	}
	var envelope harness.RunEnvelope
	if err := unmarshalDurableJSON(raw, &envelope); err != nil {
		return harness.RunEnvelope{}, false, fmt.Errorf("decode Task Harness envelope: %w", err)
	}
	if err := validateHarnessEnvelopeProjection(envelope, raw, envelopeDigest, mode, inputContract, inputVersion, inputDigest, specDigest, kernelDigest, handlerDigest, releaseDigest, policyRevision, policyDigest, memoryRead,
		relationKind, parentNamespace, parentScopeKey, parentRunID, parentEffectID, parentRowID, joinPolicy, maxDepth, maxFanOut, maxParallelChildren, maxDelegatedCost, delegatedCost, lineageDepth); err != nil {
		return harness.RunEnvelope{}, false, fmt.Errorf("validate Harness envelope projection: %w", err)
	}
	return envelope, true, nil
}

func (s *AgentTaskRunStore) Get(ctx context.Context, tenantID, runID string) (agentmodel.AgentTaskRun, bool, error) {
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, strings.TrimSpace(tenantID)).
		Columns(agentTaskProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", strings.TrimSpace(runID)))).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	run, found, err := s.scanRun(s.db.QueryRowContext(ctx, statement, args...))
	if err != nil || !found {
		return run, found, err
	}
	runs := []agentmodel.AgentTaskRun{run}
	if err = s.hydrateAgentTaskReadModel(ctx, s.db, runs); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return runs[0], true, nil
}

// LoadTaskExecutionProjection loads only state needed to invoke the Provider.
// Tool evidence is an execution dependency only after at least one Tool call;
// management-only attempts, operator actions and Memory receipts stay cold.
func (s *AgentTaskRunStore) LoadTaskExecutionProjection(ctx context.Context, tenantID, runID string) (agentmodel.AgentTaskRun, bool, error) {
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, strings.TrimSpace(tenantID)).
		Columns(agentTaskProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", strings.TrimSpace(runID)))).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	run, found, err := s.scanRun(s.db.QueryRowContext(ctx, statement, args...))
	if err != nil || !found || run.ToolCallCount == 0 {
		return run, found, err
	}
	runs := []agentmodel.AgentTaskRun{run}
	if err = s.hydrateAgentTaskToolInvocations(ctx, s.db, runs); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return runs[0], true, nil
}

func (s *AgentTaskRunStore) getByIdempotency(ctx context.Context, tenantID, key string) (agentmodel.AgentTaskRun, bool, error) {
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Columns(agentTaskProjectionColumns()...).Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("idempotency_key", key))).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	run, found, err := s.scanRun(s.db.QueryRowContext(ctx, statement, args...))
	if err != nil || !found {
		return run, found, err
	}
	runs := []agentmodel.AgentTaskRun{run}
	if err = s.hydrateAgentTaskReadModel(ctx, s.db, runs); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return runs[0], true, nil
}

type rowScanner interface{ Scan(...any) error }

func (s *AgentTaskRunStore) scanRun(row rowScanner) (agentmodel.AgentTaskRun, bool, error) {
	run, _, err := scanAgentTaskProjection(row)
	if err == sql.ErrNoRows {
		return agentmodel.AgentTaskRun{}, false, nil
	}
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return run, true, nil
}

func (s *AgentTaskRunStore) List(ctx context.Context, tenantID string, filter agentpersistence.AgentTaskRunFilter) ([]agentmodel.AgentTaskRun, error) {
	predicates := []query.Predicate{agentRunKindPredicate(agentRunKindTask)}
	if filter.ProcessID != "" {
		predicates = append(predicates, query.Equal("process_id", strings.TrimSpace(filter.ProcessID)))
	}
	if filter.TaskKey != "" {
		predicates = append(predicates, query.Equal("task_key", strings.TrimSpace(filter.TaskKey)))
	}
	if len(filter.Statuses) > 0 {
		values := make([]any, len(filter.Statuses))
		for index, status := range filter.Statuses {
			values[index] = string(status)
		}
		predicates = append(predicates, query.In("status", values...))
	}
	if filter.MemoryCandidatesPending {
		predicates = append(predicates, query.Equal("memory_candidate_state", memoryCandidateStatePending))
	}
	limit := filter.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	builder := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, strings.TrimSpace(tenantID)).Columns(agentTaskProjectionColumns()...)
	if len(predicates) > 0 {
		builder = builder.Where(query.And(predicates...))
	}
	statement, args, buildErr := builder.OrderBy(query.Ascending("created_at")).Limit(limit).Build()
	if buildErr != nil {
		return nil, buildErr
	}
	rows, err := s.db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	out := []agentmodel.AgentTaskRun{}
	for rows.Next() {
		run, _, err := s.scanRun(rows)
		if err != nil {
			return nil, err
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

func agentTaskRunColumns() []string {
	columns := []string{"run_kind", "scope_key", "run_id", "idempotency_key", "task_key", "process_id", "status", "ready_at", "kernel_retry_at", "lease_owner", "fencing_token", "lease_expires_at", "kernel_lease_owner", "kernel_fencing_token"}
	columns = append(columns, agentTaskRuntimeProjectionColumns()...)
	columns = append(columns, harnessAdmissionColumns()...)
	return append(columns, "payload_json", "created_at", "updated_at")
}

func agentTaskProjectionColumns() []string {
	return []string{
		"payload_json", "scope_key", "run_id", "idempotency_key", "task_key", "process_id", "status",
		"lease_owner", "fencing_token", "lease_expires_at", "kernel_retry_at", "kernel_lease_owner", "kernel_fencing_token", "created_at", "updated_at",
		"task_revision", "task_attempt", "task_payload_version", "task_version", "task_node_instance_id", "task_interactive_run_id", "task_outcome", "task_raw_evidence_ref",
		"task_max_attempts", "task_timeout_seconds", "task_max_tool_calls", "task_max_cost_units", "task_tool_call_count",
		"task_cancel_requested_at", "task_cancellation_reason", "task_approval_proposal_id", "task_approval_status", "task_approval_expires_at",
		"task_memory_snapshot_id", "task_memory_content_hash", "task_memory_present", "task_memory_frozen_at",
		"task_memory_candidate_count", "task_memory_selected_count", "task_memory_selected_bytes", "task_memory_degraded",
		"task_reconciliation_required", "task_reconciliation_state", "task_reconciliation_external_run_id", "task_reconciliation_checked_at", "task_completed_at", "task_last_error_code",
	}
}

type agentTaskPhysicalProjection struct {
	scopeKey, runID, idempotencyKey, taskKey string
	processID                                sql.NullString
	status, leaseOwner, kernelLeaseOwner     string
	fence, leaseExpiresAt, nextAttemptAt     int64
	kernelFence, createdAt, updatedAt        int64
	taskRevision, taskAttempt                int64
	taskPayloadVersion                       int64
	taskVersion, taskNodeInstanceID          sql.NullString
	taskInteractiveRunID, taskOutcome        sql.NullString
	taskRawEvidenceRef                       sql.NullString
	taskMaxAttempts, taskTimeoutSeconds      int64
	taskMaxToolCalls, taskMaxCostUnits       int64
	taskToolCallCount                        int64
	taskCancelRequestedAt                    int64
	taskCancellationReason                   sql.NullString
	taskApprovalProposalID                   sql.NullString
	taskApprovalStatus                       sql.NullString
	taskApprovalExpiresAt                    int64
	taskMemorySnapshotID                     sql.NullString
	taskMemoryContentHash                    sql.NullString
	taskMemoryPresent                        bool
	taskMemoryFrozenAt                       int64
	taskMemoryCandidateCount                 int64
	taskMemorySelectedCount                  int64
	taskMemorySelectedBytes                  int64
	taskMemoryDegraded                       bool
	taskReconciliationRequired               bool
	taskReconciliationState                  sql.NullString
	taskReconciliationExternalRunID          sql.NullString
	taskReconciliationCheckedAt              int64
	taskCompletedAt                          int64
	taskLastErrorCode                        sql.NullString
}

func scanAgentTaskProjection(row rowScanner) (agentmodel.AgentTaskRun, agentTaskPhysicalProjection, error) {
	var payload []byte
	var physical agentTaskPhysicalProjection
	if err := row.Scan(
		&payload, &physical.scopeKey, &physical.runID, &physical.idempotencyKey, &physical.taskKey, &physical.processID, &physical.status,
		&physical.leaseOwner, &physical.fence, &physical.leaseExpiresAt, &physical.nextAttemptAt, &physical.kernelLeaseOwner, &physical.kernelFence, &physical.createdAt, &physical.updatedAt,
		&physical.taskRevision, &physical.taskAttempt, &physical.taskPayloadVersion, &physical.taskVersion, &physical.taskNodeInstanceID, &physical.taskInteractiveRunID, &physical.taskOutcome, &physical.taskRawEvidenceRef,
		&physical.taskMaxAttempts, &physical.taskTimeoutSeconds, &physical.taskMaxToolCalls, &physical.taskMaxCostUnits, &physical.taskToolCallCount,
		&physical.taskCancelRequestedAt, &physical.taskCancellationReason, &physical.taskApprovalProposalID, &physical.taskApprovalStatus, &physical.taskApprovalExpiresAt,
		&physical.taskMemorySnapshotID, &physical.taskMemoryContentHash,
		&physical.taskMemoryPresent, &physical.taskMemoryFrozenAt, &physical.taskMemoryCandidateCount,
		&physical.taskMemorySelectedCount, &physical.taskMemorySelectedBytes, &physical.taskMemoryDegraded,
		&physical.taskReconciliationRequired, &physical.taskReconciliationState, &physical.taskReconciliationExternalRunID, &physical.taskReconciliationCheckedAt, &physical.taskCompletedAt, &physical.taskLastErrorCode,
	); err != nil {
		return agentmodel.AgentTaskRun{}, agentTaskPhysicalProjection{}, err
	}
	run, err := decodeAgentTaskValueSnapshot(payload, physical)
	if err != nil {
		return agentmodel.AgentTaskRun{}, agentTaskPhysicalProjection{}, err
	}
	if err := physical.validate(run); err != nil {
		return agentmodel.AgentTaskRun{}, agentTaskPhysicalProjection{}, err
	}
	return run, physical, nil
}

func (physical agentTaskPhysicalProjection) validate(run agentmodel.AgentTaskRun) error {
	processID := ""
	if physical.processID.Valid {
		processID = physical.processID.String
	}
	if physical.scopeKey != run.TenantID || physical.runID != run.ID || physical.idempotencyKey != run.IdempotencyKey || physical.taskKey != run.TaskKey || processID != run.ProcessID ||
		physical.status != string(run.Status) || physical.leaseOwner != run.Lease.Owner || physical.fence != run.Lease.FencingToken ||
		physical.kernelLeaseOwner != run.Lease.Owner || physical.kernelFence != run.Lease.FencingToken ||
		physical.leaseExpiresAt != timeMillisValue(run.Lease.ExpiresAt) || physical.nextAttemptAt != timeMillis(run.NextAttemptAt) ||
		physical.createdAt != timeMillisValue(run.CreatedAt) || physical.updatedAt != timeMillisValue(run.UpdatedAt) ||
		!physical.matchesTaskRuntime(run) {
		return fmt.Errorf("Agent Task Run physical projection drift for run %q", physical.runID)
	}
	return nil
}

func (physical agentTaskPhysicalProjection) taskMemoryProjection() memorySnapshotPhysicalProjection {
	return memorySnapshotPhysicalProjection{
		SnapshotID: nullStringValue(physical.taskMemorySnapshotID), ContentHash: nullStringValue(physical.taskMemoryContentHash),
		Present: physical.taskMemoryPresent, FrozenAt: physical.taskMemoryFrozenAt,
		CandidateCount: physical.taskMemoryCandidateCount, SelectedCount: physical.taskMemorySelectedCount,
		SelectedBytes: physical.taskMemorySelectedBytes, Degraded: physical.taskMemoryDegraded,
	}
}

func agentTaskRuntimeProjectionColumns() []string {
	return []string{
		"task_revision", "task_attempt", "task_payload_version", "task_version", "task_node_instance_id", "task_interactive_run_id", "task_outcome", "task_raw_evidence_ref",
		"task_max_attempts", "task_timeout_seconds", "task_max_tool_calls", "task_max_cost_units", "task_tool_call_count",
		"task_cancel_requested_at", "task_cancellation_reason", "task_approval_proposal_id", "task_approval_status", "task_approval_expires_at",
		"task_memory_snapshot_id", "task_memory_content_hash", "task_memory_present", "task_memory_frozen_at",
		"task_memory_candidate_count", "task_memory_selected_count", "task_memory_selected_bytes", "task_memory_degraded",
		"task_reconciliation_required", "task_reconciliation_state", "task_reconciliation_external_run_id", "task_reconciliation_checked_at", "task_completed_at", "task_last_error_code",
	}
}

func agentTaskRuntimeProjectionValues(run agentmodel.AgentTaskRun) []any {
	projection := newAgentTaskRuntimeProjection(run)
	values := []any{
		projection.revision, projection.attempt, agentTaskValueSnapshotVersion, projection.taskVersion, projection.nodeInstanceID, projection.interactiveRunID, projection.outcome, projection.rawEvidenceRef,
		projection.maxAttempts, projection.timeoutSeconds, projection.maxToolCalls, projection.maxCostUnits, projection.toolCallCount,
		projection.cancelRequestedAt, projection.cancellationReason,
		projection.approvalProposalID, projection.approvalStatus, projection.approvalExpiresAt,
	}
	values = append(values, projection.memory.taskValues()...)
	values = append(values,
		projection.reconciliationRequired, projection.reconciliationState, projection.reconciliationExternalRunID, projection.reconciliationCheckedAt,
		projection.completedAt, projection.lastErrorCode,
	)
	return values
}

type agentTaskRuntimeProjection struct {
	revision, attempt, cancelRequestedAt             int64
	taskVersion, nodeInstanceID, interactiveRunID    string
	outcome, rawEvidenceRef, cancellationReason      string
	maxAttempts, timeoutSeconds, maxToolCalls        int64
	maxCostUnits, toolCallCount                      int64
	approvalProposalID, approvalStatus               string
	approvalExpiresAt                                int64
	memory                                           memorySnapshotPhysicalProjection
	reconciliationRequired                           bool
	reconciliationState, reconciliationExternalRunID string
	reconciliationCheckedAt, completedAt             int64
	lastErrorCode                                    string
}

func newAgentTaskRuntimeProjection(run agentmodel.AgentTaskRun) agentTaskRuntimeProjection {
	approvalProposalID, approvalStatus, approvalExpiresAt := "", "", int64(0)
	if run.Approval != nil {
		approvalProposalID = run.Approval.ProposalID
		approvalStatus = run.Approval.Status
		approvalExpiresAt = timeMillisValue(run.Approval.ExpiresAt)
	}
	memory := projectMemorySnapshot(run.MemoryContext)
	return agentTaskRuntimeProjection{
		revision: run.Revision, attempt: int64(run.Attempt), taskVersion: run.TaskVersion, nodeInstanceID: run.NodeInstanceID,
		interactiveRunID: run.InteractiveRunID, outcome: run.Outcome, rawEvidenceRef: run.RawEvidenceRef,
		maxAttempts: int64(run.MaxAttempts), timeoutSeconds: int64(run.TimeoutSeconds), maxToolCalls: int64(run.MaxToolCalls),
		maxCostUnits: int64(run.MaxCostUnits), toolCallCount: int64(run.ToolCallCount),
		cancelRequestedAt: timeMillis(run.CancelRequestedAt), cancellationReason: run.CancellationReason,
		approvalProposalID: approvalProposalID, approvalStatus: approvalStatus, approvalExpiresAt: approvalExpiresAt,
		memory:                 memory,
		reconciliationRequired: run.Reconciliation.Required, reconciliationState: run.Reconciliation.State,
		reconciliationExternalRunID: run.Reconciliation.ExternalRunID, reconciliationCheckedAt: timeMillis(run.Reconciliation.LastCheckedAt),
		completedAt: timeMillis(run.CompletedAt), lastErrorCode: run.LastErrorCode,
	}
}

func setAgentTaskRuntimeProjection(builder *query.UpdateBuilder, run agentmodel.AgentTaskRun) *query.UpdateBuilder {
	values := agentTaskRuntimeProjectionValues(run)
	for index, column := range agentTaskRuntimeProjectionColumns() {
		builder = builder.Set(column, values[index])
	}
	return builder
}

func (physical agentTaskPhysicalProjection) matchesTaskRuntime(run agentmodel.AgentTaskRun) bool {
	expected := newAgentTaskRuntimeProjection(run)
	return physical.taskRevision == expected.revision &&
		physical.taskAttempt == expected.attempt &&
		nullStringValue(physical.taskVersion) == expected.taskVersion &&
		nullStringValue(physical.taskNodeInstanceID) == expected.nodeInstanceID &&
		nullStringValue(physical.taskInteractiveRunID) == expected.interactiveRunID &&
		nullStringValue(physical.taskOutcome) == expected.outcome &&
		nullStringValue(physical.taskRawEvidenceRef) == expected.rawEvidenceRef &&
		physical.taskMaxAttempts == expected.maxAttempts &&
		physical.taskTimeoutSeconds == expected.timeoutSeconds &&
		physical.taskMaxToolCalls == expected.maxToolCalls &&
		physical.taskMaxCostUnits == expected.maxCostUnits &&
		physical.taskToolCallCount == expected.toolCallCount &&
		physical.taskCancelRequestedAt == expected.cancelRequestedAt &&
		nullStringValue(physical.taskCancellationReason) == expected.cancellationReason &&
		nullStringValue(physical.taskApprovalProposalID) == expected.approvalProposalID &&
		nullStringValue(physical.taskApprovalStatus) == expected.approvalStatus &&
		physical.taskApprovalExpiresAt == expected.approvalExpiresAt &&
		physical.taskMemoryProjection() == expected.memory &&
		physical.taskReconciliationRequired == expected.reconciliationRequired &&
		nullStringValue(physical.taskReconciliationState) == expected.reconciliationState &&
		nullStringValue(physical.taskReconciliationExternalRunID) == expected.reconciliationExternalRunID &&
		physical.taskReconciliationCheckedAt == expected.reconciliationCheckedAt &&
		physical.taskCompletedAt == expected.completedAt &&
		nullStringValue(physical.taskLastErrorCode) == expected.lastErrorCode
}

func nullStringValue(value sql.NullString) string {
	if !value.Valid {
		return ""
	}
	return value.String
}

func agentRunKindPredicate(kind string) query.Predicate { return query.Equal("run_kind", kind) }

func agentTaskStatusPredicate(runID string, status agentmodel.AgentTaskRunStatus) query.Predicate {
	return query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", runID), query.Equal("status", string(status)))
}

func agentTaskLeasePredicate(runID, owner string, token int64) query.Predicate {
	return query.And(
		agentTaskStatusPredicate(runID, agentmodel.AgentTaskRunRunning),
		query.Equal("lease_owner", owner),
		query.Equal("fencing_token", token),
	)
}

func agentTaskEligiblePredicate(now time.Time) query.Predicate {
	return query.Or(
		query.And(
			agentRunKindPredicate(agentRunKindTask),
			query.In("status", string(agentmodel.AgentTaskRunPending), string(agentmodel.AgentTaskRunRetryScheduled)),
			query.LessThanOrEqual("ready_at", now.UnixMilli()),
		),
		query.And(
			agentRunKindPredicate(agentRunKindTask),
			query.Equal("status", string(agentmodel.AgentTaskRunRunning)),
			query.LessThanOrEqual("lease_expires_at", now.UnixMilli()),
		),
	)
}

func agentTaskClaimUpdate(store *Store, tenantID, runID, owner string, token, priorToken int64, expires, now time.Time, activation *harnessBatchCommitItem) (string, []any, bool, error) {
	builder, err := agentTaskClaimUpdateBuilder(store, tenantID, runID, owner, token, priorToken, expires, now, activation)
	if err != nil {
		return "", nil, false, err
	}
	return store.DatabaseEngine().BuildAgentTaskClaimUpdate(builder, agentTaskProjectionColumns())
}

func agentTaskClaimUpdateBuilder(store *Store, tenantID, runID, owner string, token, priorToken int64, expires, now time.Time, activation *harnessBatchCommitItem) (*query.UpdateBuilder, error) {
	if store == nil || store.DatabaseEngine() == nil {
		return nil, fmt.Errorf("Agent Task claim database engine is unavailable")
	}
	builder := query.NewTenantUpdateBuilder(store.Renderer(), agentRunTable, tenantID).
		Set("status", string(agentmodel.AgentTaskRunRunning)).Set("lease_owner", owner).Set("fencing_token", token).
		Set("kernel_lease_owner", owner).Set("kernel_fencing_token", token).
		Set("lease_expires_at", expires.UnixMilli()).
		SetExpression("task_attempt", query.Add(query.Column("task_attempt"), query.Value(1))).
		SetExpression("task_revision", query.Add(query.Column("task_revision"), query.Value(1))).
		Set("updated_at", now.UnixMilli()).
		Where(query.And(
			query.Equal("run_id", runID), query.Equal("fencing_token", priorToken), agentTaskEligiblePredicate(now),
		))
	if activation != nil {
		for _, assignment := range harnessRunAtomicAssignments(activation.request, activation.commitDigest, activation.stateJSON) {
			builder.Set(assignment.Column, assignment.Value)
		}
	}
	return builder, nil
}

func agentTaskStatusUpdate(store *Store, run agentmodel.AgentTaskRun, payload []byte, expectedStatus agentmodel.AgentTaskRunStatus, expectedRevision int64, additional ...query.Predicate) (string, []any, error) {
	predicates := []query.Predicate{agentTaskStatusPredicate(run.ID, expectedStatus), query.Equal("task_revision", expectedRevision)}
	predicates = append(predicates, additional...)
	builder := query.NewTenantUpdateBuilder(store.Renderer(), agentRunTable, run.TenantID).
		Set("status", string(run.Status)).Set("ready_at", timeMillis(run.NextAttemptAt)).Set("kernel_retry_at", timeMillis(run.NextAttemptAt)).Set("memory_candidate_state", memoryCandidateState(run.Evidence.Memory)).Set("payload_json", payload).Set("updated_at", run.UpdatedAt.UnixMilli()).
		Where(query.And(predicates...))
	return setAgentTaskRuntimeProjection(builder, run).Build()
}

func timeMillis(value *time.Time) int64 {
	if value == nil {
		return 0
	}
	return value.UTC().UnixMilli()
}

func timeMillisValue(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UTC().UnixMilli()
}

func agentTaskExactlyOneRow(result sql.Result) (bool, error) {
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows == 1, nil
}

var _ agentpersistence.AgentTaskRunRepository = (*AgentTaskRunStore)(nil)
var _ agentpersistence.AgentTaskMemoryRepository = (*AgentTaskRunStore)(nil)
var _ enterprisetask.AdmissionRepository = (*AgentTaskRunStore)(nil)
