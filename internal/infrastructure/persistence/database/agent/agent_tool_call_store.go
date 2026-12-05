package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	ormdialect "github.com/domainry/domainry-orm/dialect"
	"github.com/domainry/domainry-orm/query"
)

var _ agentpersistence.AgentToolCallLedger = (*AgentTaskRunStore)(nil)

func (s *AgentTaskRunStore) BeginAgentToolCall(ctx context.Context, start agentpersistence.AgentToolCallStart) (string, int, error) {
	var ref string
	var count int
	err := retryAgentTaskStoreTransient(ctx, s.store.IsTransientError, func() error {
		var attemptErr error
		ref, count, attemptErr = s.beginAgentToolCallOnce(ctx, start)
		return attemptErr
	})
	return ref, count, err
}

func (s *AgentTaskRunStore) beginAgentToolCallOnce(ctx context.Context, start agentpersistence.AgentToolCallStart) (reference string, count int, returnErr error) {
	if strings.TrimSpace(start.TenantID) == "" || strings.TrimSpace(start.TaskRunID) == "" || strings.TrimSpace(start.Tool) == "" || strings.TrimSpace(start.InputHash) == "" {
		return "", 0, agentError("bad_request", "agent.task.tool_call_invalid")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return "", 0, err
	}
	defer rollbackSQLTransaction(tx, "Agent Task Tool reservation", &returnErr)
	run, err := s.loadToolLedgerForUpdate(ctx, tx, start.TenantID, start.TaskRunID, start.Owner, start.FencingToken)
	if err != nil {
		return "", 0, err
	}
	if run.Attempt <= 0 {
		return "", run.ToolCallCount, agentError("conflict", "agent.task.tool_fence_rejected")
	}
	usageStatement, usageArgs, buildErr := query.NewSelectBuilder(s.store.Renderer(), agentTaskToolCallTable).Projections(
		query.Project(query.CountAll()), query.Project(query.Coalesce(query.Sum(query.Column("cost_units")), query.Value(0))),
	).Where(query.And(
		query.Equal("scope_key", start.TenantID), query.Equal("run_id", start.TaskRunID), query.Equal("attempt_number", run.Attempt),
	)).Build()
	if buildErr != nil {
		return "", run.ToolCallCount, buildErr
	}
	var attemptCalls, usedCost int64
	if err = tx.QueryRowContext(ctx, usageStatement, usageArgs...).Scan(&attemptCalls, &usedCost); err != nil {
		return "", run.ToolCallCount, fmt.Errorf("load Agent Task Tool budget usage: %w", err)
	}
	if start.CostUnits <= 0 || start.MaxCostUnits <= 0 {
		return "", run.ToolCallCount, agentToolBudgetError("agent.task.cost_budget_exceeded")
	}
	policy, err := agentharness.NewToolBudgetPolicy(int64(start.MaxToolCalls), int64(start.MaxCostUnits))
	if err != nil {
		return "", run.ToolCallCount, fmt.Errorf("compile Agent Task Tool budget: %w", err)
	}
	used, err := agentharness.NewToolBudgetUsage(attemptCalls, usedCost)
	if err != nil {
		return "", run.ToolCallCount, fmt.Errorf("compile Agent Task Tool usage: %w", err)
	}
	charge, err := agentharness.NewToolBudgetUsage(1, int64(start.CostUnits))
	if err != nil {
		return "", run.ToolCallCount, fmt.Errorf("compile Agent Task Tool charge: %w", err)
	}
	_, err = policy.Reserve(used, charge)
	var exceeded *agentharness.BudgetExceededError
	if errors.As(err, &exceeded) && exceeded.Dimension == agentharness.BudgetDimensionToolCalls {
		return "", run.ToolCallCount, agentToolBudgetError("agent.task.tool_call_limit")
	}
	if err != nil {
		return "", run.ToolCallCount, agentToolBudgetError("agent.task.cost_budget_exceeded")
	}
	previousRevision := run.Revision
	run.ToolCallCount++
	run.Revision++
	run.UpdatedAt = time.Now().UTC()
	ref := fmt.Sprintf("agent_tool_%s_%d", run.ID, run.ToolCallCount)
	authorizationJSON, encodeErr := marshalDurableJSON(start.Authorization)
	if encodeErr != nil {
		return "", 0, fmt.Errorf("encode Agent Task Tool authorization: %w", encodeErr)
	}
	updated, encodeErr := marshalAgentTaskValueSnapshot(run)
	if encodeErr != nil {
		return "", 0, fmt.Errorf("encode Agent Task tool reservation: %w", encodeErr)
	}
	insert, insertArgs, buildErr := query.NewInsertBuilder(s.store.Renderer(), agentTaskToolCallTable).Columns(
		"scope_key", "run_id", "call_ref", "call_number", "attempt_number", "tool_key", "input_hash", "status", "authorization_json", "started_at", "cost_units",
	).Values(
		start.TenantID, start.TaskRunID, ref, run.ToolCallCount, run.Attempt, start.Tool, start.InputHash, "running", authorizationJSON, run.UpdatedAt.UnixMilli(), start.CostUnits,
	).Build()
	if buildErr != nil {
		return "", 0, buildErr
	}
	if _, err = tx.ExecContext(ctx, insert, insertArgs...); err != nil {
		return "", 0, fmt.Errorf("insert Agent Task Tool reservation: %w", err)
	}
	updateBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, start.TenantID).
		Set("payload_json", updated).Set("updated_at", run.UpdatedAt.UnixMilli()).Where(query.And(
		agentTaskLeasePredicate(start.TaskRunID, start.Owner, start.FencingToken), query.Equal("task_revision", previousRevision),
	))
	update, updateArgs, buildErr := setAgentTaskRuntimeProjection(updateBuilder, run).Build()
	if buildErr != nil {
		return "", 0, buildErr
	}
	result, err := tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return "", 0, err
	}
	oneRow, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return "", 0, rowsErr
	}
	if !oneRow {
		return "", 0, agentError("conflict", "agent.task.tool_fence_rejected")
	}
	if err := tx.Commit(); err != nil {
		return "", 0, err
	}
	return ref, run.ToolCallCount, nil
}

func (s *AgentTaskRunStore) FinishAgentToolCall(ctx context.Context, finish agentpersistence.AgentToolCallFinish) error {
	return retryAgentTaskStoreTransient(ctx, s.store.IsTransientError, func() error {
		return s.finishAgentToolCallOnce(ctx, finish)
	})
}

func (s *AgentTaskRunStore) finishAgentToolCallOnce(ctx context.Context, finish agentpersistence.AgentToolCallFinish) (returnErr error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer rollbackSQLTransaction(tx, "Agent Task Tool settlement", &returnErr)
	run, err := s.loadToolLedgerForUpdate(ctx, tx, finish.TenantID, finish.TaskRunID, finish.Owner, finish.FencingToken)
	if err != nil {
		return err
	}
	item, found, err := s.loadAgentTaskToolInvocation(ctx, tx, finish.TenantID, finish.TaskRunID, finish.CallRef)
	if err != nil {
		return err
	}
	if !found {
		return agentError("not_found", "agent.task.tool_call_not_found")
	}
	if item.FinishedAt != nil {
		return nil
	}
	now := time.Now().UTC()
	if finish.Knowledge != nil {
		if finish.Status != "executed" || (item.Tool != agentsdk.AgentToolKnowledgeSearch && item.Tool != agentsdk.AgentToolKnowledgeRead) || finish.Knowledge.Validate() != nil {
			return agentError("bad_request", "agent.task.knowledge_evidence_invalid")
		}
		operation := "search"
		if item.Tool == agentsdk.AgentToolKnowledgeRead {
			operation = "fetch"
		}
		if finish.Knowledge.Operation != operation {
			return agentError("bad_request", "agent.task.knowledge_evidence_invalid")
		}
		item.Knowledge = finish.Knowledge.Clone()
	}
	item.Status, item.ErrorCode, item.FinishedAt = finish.Status, finish.ErrorCode, &now
	item.DurationMilliseconds = now.Sub(item.StartedAt).Milliseconds()
	item.OutputHash = strings.TrimSpace(fmt.Sprint(finish.Evidence["output_hash"]))
	if strings.TrimSpace(finish.Authorization.AuthorizationRevision) != "" {
		item.Authorization = finish.Authorization
	}
	authorizationJSON, encodeErr := marshalDurableJSON(item.Authorization)
	if encodeErr != nil {
		return fmt.Errorf("encode settled Agent Task Tool authorization: %w", encodeErr)
	}
	var knowledgeJSON any
	if item.Knowledge != nil {
		knowledgeJSON, encodeErr = marshalDurableJSON(item.Knowledge)
		if encodeErr != nil {
			return fmt.Errorf("encode Agent Task Tool knowledge evidence: %w", encodeErr)
		}
	}
	previousRevision := run.Revision
	run.UpdatedAt = now
	run.Revision++
	updated, encodeErr := marshalAgentTaskValueSnapshot(run)
	if encodeErr != nil {
		return fmt.Errorf("encode Agent Task tool settlement: %w", encodeErr)
	}
	settle, settleArgs, buildErr := query.NewUpdateBuilder(s.store.Renderer(), agentTaskToolCallTable).
		Set("status", item.Status).Set("error_code", nullableHarnessText(item.ErrorCode)).Set("output_hash", nullableHarnessText(item.OutputHash)).
		Set("authorization_json", authorizationJSON).Set("knowledge_json", knowledgeJSON).Set("finished_at", now.UnixMilli()).
		Set("duration_milliseconds", item.DurationMilliseconds).Where(query.And(
		query.Equal("scope_key", finish.TenantID), query.Equal("run_id", finish.TaskRunID), query.Equal("call_ref", finish.CallRef), query.Equal("status", "running"),
	)).Build()
	if buildErr != nil {
		return buildErr
	}
	result, err := tx.ExecContext(ctx, settle, settleArgs...)
	if err != nil {
		return fmt.Errorf("settle Agent Task Tool call: %w", err)
	}
	settled, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return rowsErr
	}
	if !settled {
		return agentError("conflict", "agent.task.tool_fence_rejected")
	}
	updateBuilder := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, finish.TenantID).
		Set("payload_json", updated).Set("updated_at", now.UnixMilli()).Where(query.And(
		agentTaskLeasePredicate(finish.TaskRunID, finish.Owner, finish.FencingToken), query.Equal("task_revision", previousRevision),
	))
	update, updateArgs, buildErr := setAgentTaskRuntimeProjection(updateBuilder, run).Build()
	if buildErr != nil {
		return buildErr
	}
	result, err = tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return err
	}
	oneRow, rowsErr := agentTaskExactlyOneRow(result)
	if rowsErr != nil {
		return rowsErr
	}
	if !oneRow {
		return agentError("conflict", "agent.task.tool_fence_rejected")
	}
	return tx.Commit()
}

func (s *AgentTaskRunStore) loadToolLedgerForUpdate(ctx context.Context, tx *sql.Tx, tenantID, runID, owner string, token int64) (agentmodel.AgentTaskRun, error) {
	if s.store.Profile().Name() == ormdialect.SQLite {
		// Acquire the writer before reading the ledger. A deferred SQLite read
		// cannot wait for another writer when upgrading its snapshot to a write.
		statement, args, err := query.NewTenantUpdateBuilder(s.store.Renderer(), agentRunTable, tenantID).
			SetExpression("updated_at", query.Column("updated_at")).
			Where(agentTaskLeasePredicate(runID, owner, token)).Returning(agentTaskProjectionColumns()...).Build()
		if err != nil {
			return agentmodel.AgentTaskRun{}, err
		}
		run, _, err := scanAgentTaskProjection(tx.QueryRowContext(ctx, statement, args...))
		if err != nil {
			if err == sql.ErrNoRows {
				return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.tool_fence_rejected")
			}
			return agentmodel.AgentTaskRun{}, err
		}
		return run, nil
	} else {
		statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
			Columns(agentTaskProjectionColumns()...).
			Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", runID))).Limit(1).ForUpdate().Build()
		if err != nil {
			return agentmodel.AgentTaskRun{}, err
		}
		run, _, err := scanAgentTaskProjection(tx.QueryRowContext(ctx, statement, args...))
		if err != nil {
			return agentmodel.AgentTaskRun{}, err
		}
		if run.Status != agentmodel.AgentTaskRunRunning || run.Lease.Owner != owner || run.Lease.FencingToken != token {
			return agentmodel.AgentTaskRun{}, agentError("conflict", "agent.task.tool_fence_rejected")
		}
		return run, nil
	}
}

func retryAgentTaskStoreTransient(ctx context.Context, isTransient func(error) bool, operation func() error) error {
	var lastErr error
	for attempt := 0; attempt < 16; attempt++ {
		if err := operation(); err == nil {
			return nil
		} else if isTransient == nil || !isTransient(err) {
			return err
		} else {
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt+1) * time.Millisecond):
		}
	}
	return fmt.Errorf("agent task store transient retry exhausted: %w", lastErr)
}

// A single execution attempt cannot replenish its budget by retrying the same
// call. A later claimed task attempt receives its own budget while the durable
// ledger retains aggregate evidence across all attempts.
func agentToolBudgetError(code string) error {
	return &agentsdk.Error{Class: "conflict", Code: code, Message: code, Retryable: false}
}
