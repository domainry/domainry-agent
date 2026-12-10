package agent

import (
	"context"
	"encoding/json"
	"fmt"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

func setHarnessAtomicAssignment(assignments []agentdriver.HarnessAtomicAssignment, column string, value any) []agentdriver.HarnessAtomicAssignment {
	for index := range assignments {
		if assignments[index].Column == column {
			assignments[index].Value = value
			return assignments
		}
	}
	return append(assignments, agentdriver.HarnessAtomicAssignment{Column: column, Value: value})
}

func harnessRunAtomicAssignments(request harness.CommitRequest, digest harness.Digest, stateJSON []byte) []agentdriver.HarnessAtomicAssignment {
	after := request.Decision.Transition.After
	var failureClass, failureCode any
	if failure := after.Failure(); failure != nil {
		failureClass, failureCode = string(failure.Class()), failure.Code()
	}
	var cancellationKind, cancellationRequestedAt any
	if cancellation := after.Cancellation(); cancellation != nil {
		cancellationKind, cancellationRequestedAt = string(cancellation.Kind()), cancellation.RequestedAtUnixMilli()
	}
	assignments := []agentdriver.HarnessAtomicAssignment{
		{Column: "kernel_commit_digest", Value: string(digest)},
		{Column: "kernel_revision", Value: int64(after.Sequence())},
		{Column: "kernel_state_json", Value: stateJSON},
		{Column: "kernel_status", Value: string(after.Status())},
		{Column: "kernel_step_state", Value: string(after.Step())},
		{Column: "kernel_attempt_state", Value: string(after.Attempt())},
		{Column: "kernel_wait_state", Value: string(after.Wait())},
		{Column: "kernel_attempt_number", Value: int64(after.AttemptNumber())},
		{Column: "kernel_protocol_corrections", Value: int64(after.ProtocolCorrections())},
		{Column: "kernel_failure_class", Value: failureClass},
		{Column: "kernel_failure_code", Value: failureCode},
		{Column: "kernel_cancellation_kind", Value: cancellationKind},
		{Column: "kernel_cancellation_requested_at", Value: cancellationRequestedAt},
		{Column: "kernel_updated_at", Value: after.UpdatedAtUnixMilli()},
		{Column: "kernel_retry_at", Value: after.RetryAtUnixMilli()},
		{Column: "ready_at", Value: after.RetryAtUnixMilli()},
	}
	usage := after.BudgetUsage()
	assignments = append(assignments,
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_steps", Value: usage.Steps()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_model_attempts", Value: usage.ModelAttempts()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_tool_calls", Value: usage.ToolCalls()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_input_tokens", Value: usage.InputTokens()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_output_tokens", Value: usage.OutputTokens()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_cost_micros", Value: usage.CostMicros()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_cost_units", Value: usage.CostUnits()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_duration_ms", Value: usage.DurationMilliseconds()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_usage_delegated_cost_units", Value: usage.DelegatedCostUnits()},
	)
	reserved := after.BudgetReserved()
	assignments = append(assignments,
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_steps", Value: reserved.Steps()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_model_attempts", Value: reserved.ModelAttempts()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_tool_calls", Value: reserved.ToolCalls()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_input_tokens", Value: reserved.InputTokens()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_output_tokens", Value: reserved.OutputTokens()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_cost_micros", Value: reserved.CostMicros()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_cost_units", Value: reserved.CostUnits()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_duration_ms", Value: reserved.DurationMilliseconds()},
		agentdriver.HarnessAtomicAssignment{Column: "kernel_budget_reserved_delegated_cost_units", Value: reserved.DelegatedCostUnits()},
	)
	if after.Status().Terminal() {
		assignments = append(assignments, agentdriver.HarnessAtomicAssignment{Column: "harness_child_admission_closed", Value: true})
	}
	return assignments
}

func harnessAtomicJournal(request harness.CommitRequest, item harnessBatchCommitItem) agentdriver.HarnessAtomicInsert {
	transition := request.Decision.Transition
	return agentdriver.HarnessAtomicInsert{
		Table: harnessRunJournalTable,
		Columns: []string{
			"run_namespace", "scope_key", "run_id", "sequence", "signal_kind", "decision_digest", "commit_digest", "commit_json", "occurred_at",
		},
		Values: []any{
			request.RunNamespace, request.ScopeKey, string(transition.After.RunID()), int64(transition.Sequence), string(transition.Signal),
			string(item.decisionDigest), string(item.commitDigest), item.commitJSON, transition.OccurredAt,
		},
	}
}

func harnessEffectAtomicUpdateAssignments(request harness.CommitRequest, row harnessEffectUpdate) []agentdriver.HarnessAtomicAssignment {
	assignments := []agentdriver.HarnessAtomicAssignment{
		{Column: "status", Value: string(row.nextState)},
		{Column: "failure_class", Value: row.completion.failureClass},
		{Column: "failure_code", Value: row.completion.failureCode},
		{Column: "result_json", Value: row.completion.resultJSON},
		{Column: "result_bytes", Value: row.completion.resultBytes},
		{Column: "provider_operation_id", Value: row.completion.providerOperationID},
		{Column: "provider_idempotency_receipt", Value: row.completion.providerIdempotencyReceipt},
		{Column: "external_version", Value: row.completion.externalVersion},
		{Column: "usage_json", Value: row.completion.usageJSON},
		{Column: "usage_present", Value: row.completion.usagePresent},
		{Column: "usage_steps", Value: row.completion.usageSteps},
		{Column: "usage_model_attempts", Value: row.completion.usageModelAttempts},
		{Column: "usage_input_tokens", Value: row.completion.usageInputTokens},
		{Column: "usage_output_tokens", Value: row.completion.usageOutputTokens},
		{Column: "usage_cache_read_tokens", Value: row.completion.usageCacheReadTokens},
		{Column: "usage_cache_write_tokens", Value: row.completion.usageCacheWriteTokens},
		{Column: "usage_cache_cost_present", Value: row.completion.usageCacheCostPresent},
		{Column: "usage_uncached_input_cost_micros", Value: row.completion.usageUncachedInputCost},
		{Column: "usage_actual_input_cost_micros", Value: row.completion.usageActualInputCost},
		{Column: "usage_cache_write_cost_micros", Value: row.completion.usageCacheWriteCost},
		{Column: "usage_cache_net_savings_micros", Value: row.completion.usageCacheNetSavings},
		{Column: "usage_cost_micros", Value: row.completion.usageCostMicros},
		{Column: "usage_tool_calls", Value: row.completion.usageToolCalls},
		{Column: "usage_cost_units", Value: row.completion.usageCostUnits},
		{Column: "usage_duration_milliseconds", Value: row.completion.usageDurationMilliseconds},
		{Column: "usage_delegated_cost_units", Value: row.completion.usageDelegatedCostUnits},
		{Column: "revision", Value: int64(request.Decision.Transition.After.Sequence())},
		{Column: "updated_at", Value: request.Decision.Transition.OccurredAt},
	}
	if row.startedAt != nil {
		assignments = append(assignments, agentdriver.HarnessAtomicAssignment{Column: "started_at", Value: row.startedAt})
	}
	if row.uncertainAt != nil {
		assignments = append(assignments, agentdriver.HarnessAtomicAssignment{Column: "uncertain_at", Value: row.uncertainAt})
	}
	if row.settledAt != nil {
		assignments = append(assignments, agentdriver.HarnessAtomicAssignment{Column: "settled_at", Value: row.settledAt})
	}
	return assignments
}

func ordinaryTaskTerminalAtomicProjection(request harness.CommitRequest) ([]agentdriver.HarnessAtomicAssignment, query.Predicate, bool, error) {
	if request.RunNamespace != enterprisetask.RunNamespace || len(request.Projections) != 1 {
		return nil, nil, false, nil
	}
	mutation := request.Projections[0]
	if mutation.HandlerKey != enterprisetask.StateProjectionHandlerKey || mutation.Payload.Contract() != enterprisetask.StateProjectionContract || mutation.Payload.Version() != 1 {
		return nil, nil, false, nil
	}
	var projection enterprisetask.StateProjection
	if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
		return nil, nil, true, fmt.Errorf("decode ordinary Task terminal projection: %w", err)
	}
	run := projection.Run
	if !projection.Valid() || projection.ExpectedStatus != agentmodel.AgentTaskRunRunning || !run.Status.Terminal() ||
		run.ToolCallCount != 0 || run.MemoryContext != nil || run.Evidence.Memory != nil || run.Revision < 1 ||
		projection.LeaseOwner != request.Fence.Owner || projection.Fence != request.Fence.Token ||
		run.ID != string(request.Decision.Transition.After.RunID()) || run.TenantID != request.ScopeKey {
		return nil, nil, false, nil
	}
	payload, err := marshalAgentTaskValueSnapshot(run)
	if err != nil {
		return nil, nil, true, err
	}
	assignments := []agentdriver.HarnessAtomicAssignment{
		{Column: "status", Value: string(run.Status)},
		{Column: "ready_at", Value: timeMillis(run.NextAttemptAt)},
		{Column: "memory_candidate_state", Value: memoryCandidateState(run.Evidence.Memory)},
		{Column: "payload_json", Value: payload},
		{Column: "updated_at", Value: run.UpdatedAt.UnixMilli()},
	}
	runtimeValues := agentTaskRuntimeProjectionValues(run)
	for index, column := range agentTaskRuntimeProjectionColumns() {
		assignments = append(assignments, agentdriver.HarnessAtomicAssignment{Column: column, Value: runtimeValues[index]})
	}
	predicate := query.And(
		taskProjectionFencePredicate(projection),
		query.Equal("task_revision", run.Revision-1),
		query.Equal("task_tool_call_count", int64(0)),
		query.Equal("task_memory_present", false),
	)
	return assignments, predicate, true, nil
}

func (s *HarnessCommitStore) tryCommitDecisionAtomically(ctx context.Context, request harness.CommitRequest, item harnessBatchCommitItem) (harness.CommitReceipt, bool, error) {
	if s == nil || s.store == nil || len(request.Events) != 0 || len(request.Outbox) != 0 {
		return harness.CommitReceipt{}, false, nil
	}
	signal := request.Decision.Transition.Signal
	if signal != harness.SignalKindStart && signal != harness.SignalKindDispatchStarted && signal != harness.SignalKindEffectsSettled && signal != harness.SignalKindEffectsSettledComplete {
		return harness.CommitReceipt{}, false, nil
	}
	after := request.Decision.Transition.After
	plan := agentdriver.HarnessAtomicCommitPlan{
		RunTable:       agentRunTable,
		RunAssignments: harnessRunAtomicAssignments(request, item.commitDigest, item.stateJSON),
		RunPredicate: query.And(
			query.Equal("run_kind", request.RunNamespace), query.Equal("scope_key", request.ScopeKey), query.Equal("run_id", string(after.RunID())),
			query.Equal("kernel_revision", int64(request.ExpectedRevision)), query.Equal("kernel_lease_owner", request.Fence.Owner), query.Equal("kernel_fencing_token", request.Fence.Token),
			query.IsNull("harness_relation_kind"),
		),
		Journal: harnessAtomicJournal(request, item),
	}
	if signal == harness.SignalKindStart {
		if len(request.Projections) != 0 || len(request.Decision.Transition.Before.Effects()) != 0 || len(request.Decision.Transition.After.Effects()) != 0 || len(request.PreparedEffects) != 0 {
			return harness.CommitReceipt{}, false, nil
		}
	} else if signal == harness.SignalKindDispatchStarted {
		if len(request.Projections) != 0 {
			return harness.CommitReceipt{}, false, nil
		}
		effects, effectErr := newHarnessEffectMutationBatch(request)
		if effectErr != nil {
			return harness.CommitReceipt{}, true, effectErr
		}
		if len(effects.inserts) != 1 || len(effects.updates) != 0 ||
			effects.inserts[0].request.Schedule != nil && len(effects.inserts[0].request.Schedule.Dependencies()) != 0 {
			return harness.CommitReceipt{}, false, nil
		}
		plan.EffectInsert = &agentdriver.HarnessAtomicInsert{
			Table: harnessRunEffectTable, Columns: harnessEffectInsertColumns(), Values: harnessEffectInsertValues(request, effects.inserts[0]),
		}
	} else if signal == harness.SignalKindEffectsSettled {
		if len(request.Projections) != 0 || len(request.PreparedEffects) != 0 || len(request.Decision.Transition.Before.Effects()) != 1 || len(request.Decision.Transition.After.Effects()) != 1 ||
			request.Decision.Transition.After.Status() != harness.RunStateRunning {
			return harness.CommitReceipt{}, false, nil
		}
		effects, effectErr := newHarnessEffectMutationBatch(request)
		if effectErr != nil {
			return harness.CommitReceipt{}, true, effectErr
		}
		if len(effects.inserts) != 0 || len(effects.updates) != 1 || effects.updates[0].nextState != harness.EffectStateSucceeded {
			return harness.CommitReceipt{}, false, nil
		}
		row := effects.updates[0]
		plan.EffectUpdate = &agentdriver.HarnessAtomicUpdate{
			Table:       harnessRunEffectTable,
			Assignments: harnessEffectAtomicUpdateAssignments(request, row),
			Predicate: query.And(
				query.Equal("run_namespace", request.RunNamespace), query.Equal("scope_key", request.ScopeKey), query.Equal("run_id", string(after.RunID())),
				query.Equal("effect_id", string(row.effectID)), query.Equal("status", string(row.previousState)),
			),
		}
	} else {
		if len(request.PreparedEffects) != 0 || len(request.Decision.Transition.Before.Effects()) != 1 || len(request.Decision.Transition.After.Effects()) != 1 ||
			request.Decision.Transition.After.Status() != harness.RunStateCompleted {
			return harness.CommitReceipt{}, false, nil
		}
		effects, effectErr := newHarnessEffectMutationBatch(request)
		if effectErr != nil {
			return harness.CommitReceipt{}, true, effectErr
		}
		if len(effects.inserts) != 0 || len(effects.updates) != 1 || effects.updates[0].nextState != harness.EffectStateSucceeded {
			return harness.CommitReceipt{}, false, nil
		}
		projectionAssignments, projectionPredicate, eligible, projectionErr := ordinaryTaskTerminalAtomicProjection(request)
		if projectionErr != nil {
			return harness.CommitReceipt{}, true, projectionErr
		}
		if !eligible {
			return harness.CommitReceipt{}, false, nil
		}
		for _, assignment := range projectionAssignments {
			plan.RunAssignments = setHarnessAtomicAssignment(plan.RunAssignments, assignment.Column, assignment.Value)
		}
		plan.RunPredicate = query.And(plan.RunPredicate, projectionPredicate)
		row := effects.updates[0]
		plan.EffectUpdate = &agentdriver.HarnessAtomicUpdate{
			Table:       harnessRunEffectTable,
			Assignments: harnessEffectAtomicUpdateAssignments(request, row),
			Predicate: query.And(
				query.Equal("run_namespace", request.RunNamespace), query.Equal("scope_key", request.ScopeKey), query.Equal("run_id", string(after.RunID())),
				query.Equal("effect_id", string(row.effectID)), query.Equal("status", string(row.previousState)),
			),
		}
	}
	result, err := s.store.DatabaseEngine().CommitHarnessAtomically(ctx, s.store.Database(), s.store.Renderer(), plan)
	if err != nil {
		return harness.CommitReceipt{}, true, fmt.Errorf("commit ordinary Harness transition atomically: %w", err)
	}
	if !result.Supported || !result.Applied {
		return harness.CommitReceipt{}, false, nil
	}
	return harness.CommitReceipt{RunID: after.RunID(), Revision: request.ExpectedRevision + 1, Digest: item.commitDigest}, true, nil
}
