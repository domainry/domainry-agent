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
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-orm/query"
)

type taskStateProjectionHandler struct{ store *AgentTaskRunStore }

func (taskStateProjectionHandler) HandlerKey() string {
	return enterprisetask.StateProjectionHandlerKey
}

func (handler taskStateProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || handler.store.store == nil || len(mutations) == 0 || len(mutations) > 500 {
		return fmt.Errorf("Task state projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("Task state projection requires the Harness SQL transaction")
	}
	projections := make([]enterprisetask.StateProjection, len(mutations))
	seen := make(map[string]bool, len(mutations))
	for index, mutation := range mutations {
		if mutation.HandlerKey != enterprisetask.StateProjectionHandlerKey || mutation.Payload.Contract() != enterprisetask.StateProjectionContract || mutation.Payload.Version() != 1 {
			return fmt.Errorf("Task state projection contract is invalid")
		}
		if err := json.Unmarshal(mutation.Payload.Payload(), &projections[index]); err != nil {
			return fmt.Errorf("decode Task state projection at index %d: %w", index, err)
		}
		key := taskProjectionKey(projections[index].Run.TenantID, projections[index].Run.ID)
		if !projections[index].Valid() || seen[key] {
			return fmt.Errorf("Task state projection is invalid")
		}
		seen[key] = true
	}
	currents, err := handler.loadCurrentBatch(ctx, tx, projections)
	if err != nil {
		return err
	}
	projected := make([]agentmodel.AgentTaskRun, len(projections))
	payloads := make([][]byte, len(projections))
	matches := make([]query.Predicate, len(projections))
	caseMatches := make([]query.Predicate, len(projections))
	runtimeValues := make([][]any, len(projections))
	for index, projection := range projections {
		current := currents[taskProjectionKey(projection.Run.TenantID, projection.Run.ID)]
		projected[index], err = mergeTaskProjection(current, projection.Run)
		if err != nil {
			return err
		}
		payloads[index], err = marshalAgentTaskValueSnapshot(projected[index])
		if err != nil {
			return fmt.Errorf("encode projected Agent Task Run %q: %w", projected[index].ID, err)
		}
		matches[index] = query.And(taskProjectionFencePredicate(projection), query.Equal("task_revision", current.Revision))
		caseMatches[index] = taskProjectionIdentityPredicate(projection)
		runtimeValues[index] = agentTaskRuntimeProjectionValues(projected[index])
	}
	if err = handler.store.persistAgentTaskMemoryCandidateReceiptsBatch(ctx, tx, currents, projected); err != nil {
		return err
	}
	builder := query.NewUpdateBuilder(handler.store.store.Renderer(), agentRunTable).
		SetExpression("status", taskProjectionCase(caseMatches, func(index int) any { return string(projected[index].Status) }, "status")).
		SetExpression("ready_at", taskProjectionCase(caseMatches, func(index int) any { return timeMillis(projected[index].NextAttemptAt) }, "ready_at")).
		SetExpression("memory_candidate_state", taskProjectionCase(caseMatches, func(index int) any { return memoryCandidateState(projected[index].Evidence.Memory) }, "memory_candidate_state")).
		SetExpression("payload_json", taskProjectionCase(caseMatches, func(index int) any { return payloads[index] }, "payload_json")).
		SetExpression("updated_at", taskProjectionCase(caseMatches, func(index int) any { return projected[index].UpdatedAt.UnixMilli() }, "updated_at"))
	for columnIndex, column := range agentTaskRuntimeProjectionColumns() {
		builder = builder.SetExpression(column, taskProjectionCase(caseMatches, func(index int) any { return runtimeValues[index][columnIndex] }, column))
	}
	statement, args, err := builder.Where(query.Or(matches...)).Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != int64(len(projections)) {
		return fmt.Errorf("update Task state projection: %w", agentError("conflict", "agent.task.terminal_fence_rejected"))
	}
	queueRuns := make([]agentmodel.AgentTaskRun, 0, len(projected))
	for index := range projected {
		current := currents[taskProjectionKey(projected[index].TenantID, projected[index].ID)]
		if agentTaskUsesReadyQueue(current.Status) || agentTaskUsesReadyQueue(projected[index].Status) {
			queueRuns = append(queueRuns, projected[index])
		}
	}
	if len(queueRuns) > 0 {
		if err = handler.store.syncAgentTaskReadyQueueBatch(ctx, tx, queueRuns); err != nil {
			return err
		}
	}
	return nil
}

func (handler taskStateProjectionHandler) loadCurrentBatch(ctx context.Context, tx *sql.Tx, projections []enterprisetask.StateProjection) (map[string]agentmodel.AgentTaskRun, error) {
	predicates := make([]query.Predicate, len(projections))
	for index, projection := range projections {
		predicates[index] = taskProjectionFencePredicate(projection)
	}
	statement, args, err := query.NewSelectBuilder(handler.store.store.Renderer(), agentRunTable).
		Columns(agentTaskProjectionColumns()...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	current := make(map[string]agentmodel.AgentTaskRun, len(projections))
	runs := make([]agentmodel.AgentTaskRun, 0, len(projections))
	for rows.Next() {
		run, _, scanErr := scanAgentTaskProjection(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		key := taskProjectionKey(run.TenantID, run.ID)
		if _, duplicate := current[key]; duplicate {
			return nil, fmt.Errorf("duplicate Task state projection %q", run.ID)
		}
		current[key] = run
		runs = append(runs, run)
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()
	if rowsErr != nil || closeErr != nil {
		return nil, errors.Join(rowsErr, closeErr)
	}
	desired := make([]agentmodel.AgentTaskRun, len(projections))
	for index := range projections {
		desired[index] = projections[index].Run
	}
	if err = handler.store.hydrateAgentTaskProjectionMemory(ctx, tx, runs, desired); err != nil {
		return nil, err
	}
	for _, run := range runs {
		current[taskProjectionKey(run.TenantID, run.ID)] = run
	}
	if len(current) != len(projections) {
		return nil, fmt.Errorf("load Task state projection batch: %w", agentError("conflict", "agent.task.terminal_fence_rejected"))
	}
	return current, nil
}

func taskProjectionCase(matches []query.Predicate, value func(int) any, fallback string) query.Expression {
	expression := query.CaseWhen(matches[0], value(0))
	for index := 1; index < len(matches); index++ {
		expression = expression.When(matches[index], value(index))
	}
	return expression.Else(query.Column(fallback))
}

func taskProjectionKey(tenantID, runID string) string {
	return tenantID + "\x00" + runID
}

func taskProjectionFencePredicate(projection enterprisetask.StateProjection) query.Predicate {
	return query.And(
		agentRunKindPredicate(agentRunKindTask),
		query.Equal("scope_key", enterprisetask.RunScopeKey(projection.Run.TenantID)),
		query.Equal("run_id", projection.Run.ID),
		query.Equal("status", string(projection.ExpectedStatus)),
		query.Equal("lease_owner", projection.LeaseOwner),
		query.Equal("fencing_token", projection.Fence),
		query.Equal("kernel_lease_owner", projection.LeaseOwner),
		query.Equal("kernel_fencing_token", projection.Fence),
	)
}

// taskProjectionIdentityPredicate keeps the CASE dispatch bounded to the
// immutable row identity. The full status, lease, fence, and revision guards
// remain in the UPDATE WHERE clause, so stale rows are rejected without
// duplicating those parameters once per projected column.
func taskProjectionIdentityPredicate(projection enterprisetask.StateProjection) query.Predicate {
	return query.And(
		agentRunKindPredicate(agentRunKindTask),
		query.Equal("scope_key", enterprisetask.RunScopeKey(projection.Run.TenantID)),
		query.Equal("run_id", projection.Run.ID),
	)
}

func mergeTaskProjection(current, desired agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error) {
	if current.ID != desired.ID || current.TenantID != desired.TenantID || current.TaskKey != desired.TaskKey || current.TaskVersion != desired.TaskVersion || current.IdempotencyKey != desired.IdempotencyKey {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("Task state projection identity changed")
	}
	desired.ToolCallCount = current.ToolCallCount
	desired.MemoryPreference = current.MemoryPreference
	desired.MemoryContext = current.MemoryContext
	desired.Evidence.Memory = mergeAgentMemoryEvidence(current.Evidence.Memory, desired.Evidence.Memory)
	if desired.Revision <= current.Revision {
		desired.Revision = current.Revision + 1
	}
	return desired, nil
}

func (s *AgentTaskRunStore) CommitDecision(ctx context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	if s == nil || s.harnessCommits == nil {
		return harness.CommitReceipt{}, errors.New("Task Harness commit store is unavailable")
	}
	if s.harnessCommitErr != nil {
		return harness.CommitReceipt{}, fmt.Errorf("initialize Task Harness commit store: %w", s.harnessCommitErr)
	}
	if request.RunNamespace != enterprisetask.RunNamespace && request.RunNamespace != enterpriseinteractive.RunNamespace {
		return harness.CommitReceipt{}, harness.ErrCommitInvalid
	}
	return s.harnessCommits.CommitDecision(ctx, request)
}

func (s *AgentTaskRunStore) CommitDecisionBatch(ctx context.Context, requests []harness.CommitRequest) ([]harness.CommitReceipt, error) {
	if s == nil || s.harnessCommits == nil {
		return nil, errors.New("Task Harness commit store is unavailable")
	}
	if s.harnessCommitErr != nil {
		return nil, fmt.Errorf("initialize Task Harness commit store: %w", s.harnessCommitErr)
	}
	for _, request := range requests {
		if request.RunNamespace != enterprisetask.RunNamespace && request.RunNamespace != enterpriseinteractive.RunNamespace {
			return nil, harness.ErrCommitInvalid
		}
	}
	return s.harnessCommits.CommitDecisionBatch(ctx, requests)
}

// TaskHarnessProjectionHandlers is compiled by Assembly once. Task and
// Interactive share the physical Run store, so their synchronous projectors
// must be registered as one immutable set before either worker starts.
func TaskHarnessProjectionHandlers(store *AgentTaskRunStore) ([]HarnessProjectionHandler, error) {
	if store == nil || store.store == nil {
		return nil, errors.New("Task projection store is unavailable")
	}
	return []HarnessProjectionHandler{
		taskStateProjectionHandler{store: store},
		interactiveStateProjectionHandler{store: store},
		interactiveTaskHandoffProjectionHandler{store: store},
	}, nil
}

func (s *AgentTaskRunStore) LoadCommittedState(ctx context.Context, namespace, scopeKey string, runID harness.RunID) (harness.CommittedState, bool, error) {
	if s == nil || s.harnessCommits == nil {
		return harness.CommittedState{}, false, errors.New("Task Harness commit store is unavailable")
	}
	if s.harnessCommitErr != nil {
		return harness.CommittedState{}, false, fmt.Errorf("initialize Task Harness commit store: %w", s.harnessCommitErr)
	}
	if namespace != enterprisetask.RunNamespace && namespace != enterpriseinteractive.RunNamespace {
		return harness.CommittedState{}, false, harness.ErrCommitInvalid
	}
	return s.harnessCommits.LoadCommittedState(ctx, namespace, scopeKey, runID)
}

func (s *AgentTaskRunStore) LoadPreparedEffects(ctx context.Context, namespace, scopeKey string, runID harness.RunID, effectIDs []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	if s == nil || s.harnessCommits == nil {
		return nil, errors.New("Task Harness commit store is unavailable")
	}
	if s.harnessCommitErr != nil {
		return nil, fmt.Errorf("initialize Task Harness commit store: %w", s.harnessCommitErr)
	}
	if namespace != enterprisetask.RunNamespace && namespace != enterpriseinteractive.RunNamespace {
		return nil, harness.ErrCommitInvalid
	}
	return s.harnessCommits.LoadPreparedEffects(ctx, namespace, scopeKey, runID, effectIDs)
}

var _ harnessports.CommitDecisionStore = (*AgentTaskRunStore)(nil)
var _ harnessports.CommitDecisionBatchStore = (*AgentTaskRunStore)(nil)
var _ harnessports.PreparedEffectStore = (*AgentTaskRunStore)(nil)
