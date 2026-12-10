package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type interactiveStateProjectionHandler struct{ store *AgentTaskRunStore }
type interactiveTaskHandoffProjectionHandler struct{ store *AgentTaskRunStore }

func (interactiveStateProjectionHandler) HandlerKey() string {
	return enterpriseinteractive.StateProjectionHandlerKey
}

func (interactiveTaskHandoffProjectionHandler) HandlerKey() string {
	return enterpriseinteractive.TaskHandoffHandlerKey
}

func (handler interactiveTaskHandoffProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || handler.store.store == nil || len(mutations) != 1 {
		return fmt.Errorf("Interactive Task handoff projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("Interactive Task handoff projection requires the Harness SQL transaction")
	}
	mutation := mutations[0]
	if mutation.HandlerKey != enterpriseinteractive.TaskHandoffHandlerKey || mutation.Payload.Contract() != enterpriseinteractive.TaskHandoffContract || mutation.Payload.Version() != 1 {
		return fmt.Errorf("Interactive Task handoff projection contract is invalid")
	}
	var projection enterpriseinteractive.TaskHandoffProjection
	if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
		return fmt.Errorf("decode Interactive Task handoff projection: %w", err)
	}
	if !projection.Valid() {
		return fmt.Errorf("Interactive Task handoff projection is invalid")
	}
	current, err := handler.loadCurrent(ctx, tx, projection)
	if err != nil {
		return err
	}
	task := prepareAgentTaskAdmissionFence(projection.Task)
	taskPayload, err := marshalAgentTaskValueSnapshot(task)
	if err != nil {
		return fmt.Errorf("encode handed-off Task Run: %w", err)
	}
	harnessAdmission, err := newHarnessAdmissionRecord(harness.RunID(task.ID), &projection.TaskEnvelope)
	if err != nil {
		return err
	}
	if err = handler.store.store.prepareHarnessChildAdmission(ctx, tx, agentRunKindTask, task.TenantID, task.TenantID, task.ID, &harnessAdmission); err != nil {
		return fmt.Errorf("admit handed-off Task child Run: %w", err)
	}
	values := []any{
		agentRunKindTask, task.TenantID, task.ID, task.IdempotencyKey, task.TaskKey, task.ProcessID,
		string(task.Status), timeMillis(task.NextAttemptAt), timeMillis(task.NextAttemptAt), task.Lease.Owner, task.Lease.FencingToken, timeMillisValue(task.Lease.ExpiresAt), task.Lease.Owner, task.Lease.FencingToken,
	}
	values = append(values, agentTaskRuntimeProjectionValues(task)...)
	values = appendHarnessAdmissionValues(values, harnessAdmission, taskPayload, task.CreatedAt.UnixMilli(), task.UpdatedAt.UnixMilli())
	insert, insertArgs, err := query.NewTenantInsertBuilder(handler.store.store.Renderer(), agentRunTable, projection.Task.TenantID).
		Columns(agentTaskRunColumns()...).Values(values...).Build()
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, insert, insertArgs...); err != nil {
		return err
	}
	if err = handler.store.syncAgentTaskReadyQueue(ctx, tx, task); err != nil {
		return err
	}
	if err = RegisterAgentTaskWorkerScope(ctx, handler.store.store, tx, task.TenantID, task.UpdatedAt); err != nil {
		return err
	}
	runPayload, err := marshalInteractiveRunValueSnapshot(projection.Run)
	if err != nil {
		return fmt.Errorf("encode handed-off Interactive Run: %w", err)
	}
	updateBuilder := query.NewTenantUpdateBuilder(handler.store.store.Renderer(), agentRunTable, projection.Run.TenantID).
		Set("status", string(projection.Run.Status)).Set("process_id", projection.Run.ProcessID).Set("task_run_id", projection.Run.TaskRunID).
		Set("payload_json", runPayload).Set("updated_at", projection.Run.UpdatedAt.UnixMilli()).
		Where(query.And(
			agentRunKindPredicate(agentRunKindInteractive), query.Equal("run_id", projection.Run.ID), query.Equal("status", string(agentmodel.AgentInteractiveRunRunning)),
			query.Equal("lease_owner", projection.LeaseOwner), query.Equal("fencing_token", projection.Fence), query.Equal("kernel_lease_owner", projection.LeaseOwner), query.Equal("kernel_fencing_token", projection.Fence),
			query.Equal("interactive_revision", current.Revision),
		))
	update, updateArgs, err := setInteractiveRunRuntimeProjection(updateBuilder, projection.Run).Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return err
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return err
	}
	if !updated {
		return agentError("conflict", "agent.interactive.handoff_conflict")
	}
	return nil
}

func (handler interactiveTaskHandoffProjectionHandler) loadCurrent(ctx context.Context, tx *sql.Tx, projection enterpriseinteractive.TaskHandoffProjection) (agentmodel.AgentInteractiveRun, error) {
	statement, args, err := query.NewTenantSelectBuilder(handler.store.store.Renderer(), agentRunTable, projection.Run.TenantID).
		Columns(interactiveRunProjectionColumns()...).Where(query.And(
		agentRunKindPredicate(agentRunKindInteractive), query.Equal("scope_key", enterpriseinteractive.RunScopeKey(projection.Run.TenantID)), query.Equal("run_id", projection.Run.ID), query.Equal("status", string(agentmodel.AgentInteractiveRunRunning)),
		query.Equal("lease_owner", projection.LeaseOwner), query.Equal("fencing_token", projection.Fence), query.Equal("kernel_lease_owner", projection.LeaseOwner), query.Equal("kernel_fencing_token", projection.Fence),
	)).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, err
	}
	current, _, err := scanInteractiveRunProjection(tx.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return agentmodel.AgentInteractiveRun{}, agentError("conflict", "agent.interactive.handoff_conflict")
	} else if err != nil {
		return agentmodel.AgentInteractiveRun{}, err
	}
	if current.ID != projection.Run.ID || current.TenantID != projection.Run.TenantID || current.Status != agentmodel.AgentInteractiveRunRunning || current.Revision != projection.ExpectedRevision || current.TaskRunID != "" {
		return agentmodel.AgentInteractiveRun{}, agentError("conflict", "agent.interactive.handoff_conflict")
	}
	return current, nil
}

func (handler interactiveStateProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || handler.store.store == nil || len(mutations) != 1 {
		return fmt.Errorf("Interactive state projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("Interactive state projection requires the Harness SQL transaction")
	}
	mutation := mutations[0]
	if mutation.HandlerKey != enterpriseinteractive.StateProjectionHandlerKey || mutation.Payload.Contract() != enterpriseinteractive.StateProjectionContract || mutation.Payload.Version() != 1 {
		return fmt.Errorf("Interactive state projection contract is invalid")
	}
	var projection enterpriseinteractive.StateProjection
	if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
		return fmt.Errorf("decode Interactive state projection: %w", err)
	}
	if !projection.Valid() {
		return fmt.Errorf("Interactive state projection is invalid")
	}
	current, err := handler.loadCurrent(ctx, tx, projection)
	if err != nil {
		return err
	}
	payload, err := marshalInteractiveRunValueSnapshot(projection.Run)
	if err != nil {
		return fmt.Errorf("encode projected Interactive Run: %w", err)
	}
	updateBuilder := query.NewTenantUpdateBuilder(handler.store.store.Renderer(), agentRunTable, projection.Run.TenantID).
		Set("status", string(projection.Run.Status)).Set("process_id", projection.Run.ProcessID).Set("task_run_id", projection.Run.TaskRunID).
		Set("payload_json", payload).Set("updated_at", projection.Run.UpdatedAt.UnixMilli()).
		Where(query.And(
			agentRunKindPredicate(agentRunKindInteractive), query.Equal("run_id", projection.Run.ID), query.Equal("status", string(projection.ExpectedStatus)),
			query.Equal("lease_owner", projection.LeaseOwner), query.Equal("fencing_token", projection.Fence),
			query.Equal("kernel_lease_owner", projection.LeaseOwner), query.Equal("kernel_fencing_token", projection.Fence), query.Equal("interactive_revision", current.Revision),
		))
	statement, args, err := setInteractiveRunRuntimeProjection(updateBuilder, projection.Run).Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	updated, err := agentTaskExactlyOneRow(result)
	if err != nil {
		return err
	}
	if !updated {
		return agentError("conflict", "agent.interactive.revision_conflict")
	}
	return nil
}

func (handler interactiveStateProjectionHandler) loadCurrent(ctx context.Context, tx *sql.Tx, projection enterpriseinteractive.StateProjection) (agentmodel.AgentInteractiveRun, error) {
	statement, args, err := query.NewTenantSelectBuilder(handler.store.store.Renderer(), agentRunTable, projection.Run.TenantID).
		Columns(interactiveRunProjectionColumns()...).Where(query.And(
		agentRunKindPredicate(agentRunKindInteractive), query.Equal("scope_key", enterpriseinteractive.RunScopeKey(projection.Run.TenantID)), query.Equal("run_id", projection.Run.ID),
		query.Equal("status", string(projection.ExpectedStatus)), query.Equal("lease_owner", projection.LeaseOwner), query.Equal("fencing_token", projection.Fence),
		query.Equal("kernel_lease_owner", projection.LeaseOwner), query.Equal("kernel_fencing_token", projection.Fence),
	)).Limit(1).Build()
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, err
	}
	current, _, err := scanInteractiveRunProjection(tx.QueryRowContext(ctx, statement, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return agentmodel.AgentInteractiveRun{}, agentError("conflict", "agent.interactive.revision_conflict")
	} else if err != nil {
		return agentmodel.AgentInteractiveRun{}, err
	}
	if current.ID != projection.Run.ID || current.TenantID != projection.Run.TenantID || current.Status != projection.ExpectedStatus || current.Revision != projection.ExpectedRevision {
		return agentmodel.AgentInteractiveRun{}, agentError("conflict", "agent.interactive.revision_conflict")
	}
	return current, nil
}
