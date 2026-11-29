package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/execution"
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

func (s *AgentTaskRunStore) beginAgentToolCallOnce(ctx context.Context, start agentpersistence.AgentToolCallStart) (string, int, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return "", 0, err
	}
	defer func() { _ = tx.Rollback() }()
	run, err := s.loadToolLedgerForUpdate(ctx, tx, start.WorkspaceID, start.TaskRunID, start.Owner, start.FencingToken)
	if err != nil {
		return "", 0, err
	}
	if run.Attempt <= 0 {
		return "", run.ToolCallCount, agentError("conflict", "agent.task.tool_fence_rejected")
	}
	attemptCalls, usedCost := 0, 0
	for _, invocation := range run.Evidence.ToolInvocations {
		if invocation.Attempt != run.Attempt {
			continue
		}
		attemptCalls++
		usedCost, err = execution.AddCost(usedCost, invocation.CostUnits)
		if err != nil {
			return "", run.ToolCallCount, agentToolBudgetError("agent.task.cost_budget_exceeded")
		}
	}
	if start.CostUnits <= 0 || start.MaxCostUnits <= 0 {
		return "", run.ToolCallCount, agentToolBudgetError("agent.task.cost_budget_exceeded")
	}
	_, err = (execution.Budget{Calls: start.MaxToolCalls, Cost: start.MaxCostUnits}).Reserve(execution.Usage{Calls: attemptCalls, Cost: usedCost}, execution.Usage{Calls: 1, Cost: start.CostUnits})
	if err == execution.ErrCallLimit {
		return "", run.ToolCallCount, agentToolBudgetError("agent.task.tool_call_limit")
	}
	if err != nil {
		return "", run.ToolCallCount, agentToolBudgetError("agent.task.cost_budget_exceeded")
	}
	run.ToolCallCount++
	run.Revision++
	run.UpdatedAt = time.Now().UTC()
	ref := fmt.Sprintf("agent_tool_%s_%d", run.ID, run.ToolCallCount)
	run.Evidence.Authorization = append(run.Evidence.Authorization, start.Authorization)
	run.Evidence.ToolInvocationRefs = append(run.Evidence.ToolInvocationRefs, ref)
	run.Evidence.ToolInvocations = append(run.Evidence.ToolInvocations, agentmodel.AgentTaskToolInvocationEvidence{Ref: ref, Attempt: run.Attempt, Tool: start.Tool, InputHash: start.InputHash, Status: "running", Authorization: start.Authorization, StartedAt: run.UpdatedAt, CostUnits: start.CostUnits})
	updated, _ := marshalDurableJSON(run)
	update, updateArgs, buildErr := query.NewWorkspaceUpdateBuilder(s.store.Renderer(), agentRunTable, start.WorkspaceID).
		Set("payload_json", updated).Set("updated_at", run.UpdatedAt.UnixMilli()).Where(agentTaskLeasePredicate(start.TaskRunID, start.Owner, start.FencingToken)).Build()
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

func (s *AgentTaskRunStore) finishAgentToolCallOnce(ctx context.Context, finish agentpersistence.AgentToolCallFinish) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	run, err := s.loadToolLedgerForUpdate(ctx, tx, finish.WorkspaceID, finish.TaskRunID, finish.Owner, finish.FencingToken)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	found := false
	for index := range run.Evidence.ToolInvocations {
		item := &run.Evidence.ToolInvocations[index]
		if item.Ref != finish.CallRef {
			continue
		}
		if item.FinishedAt != nil {
			return nil
		}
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
			run.Evidence.Authorization = append(run.Evidence.Authorization, finish.Authorization)
		}
		found = true
		break
	}
	if !found {
		return agentError("not_found", "agent.task.tool_call_not_found")
	}
	run.UpdatedAt = now
	run.Revision++
	updated, _ := marshalDurableJSON(run)
	update, updateArgs, buildErr := query.NewWorkspaceUpdateBuilder(s.store.Renderer(), agentRunTable, finish.WorkspaceID).
		Set("payload_json", updated).Set("updated_at", now.UnixMilli()).Where(agentTaskLeasePredicate(finish.TaskRunID, finish.Owner, finish.FencingToken)).Build()
	if buildErr != nil {
		return buildErr
	}
	result, err := tx.ExecContext(ctx, update, updateArgs...)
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

func (s *AgentTaskRunStore) loadToolLedgerForUpdate(ctx context.Context, tx *sql.Tx, workspaceID, runID, owner string, token int64) (agentmodel.AgentTaskRun, error) {
	var run agentmodel.AgentTaskRun
	var payload []byte
	if s.store.Profile().Name() == ormdialect.SQLite {
		// Acquire the writer before reading the ledger. A deferred SQLite read
		// cannot wait for another writer when upgrading its snapshot to a write.
		statement, args, err := query.NewWorkspaceUpdateBuilder(s.store.Renderer(), agentRunTable, workspaceID).
			SetExpression("updated_at", query.Column("updated_at")).
			Where(agentTaskLeasePredicate(runID, owner, token)).Returning("payload_json").Build()
		if err != nil {
			return run, err
		}
		if err := tx.QueryRowContext(ctx, statement, args...).Scan(&payload); err != nil {
			if err == sql.ErrNoRows {
				return run, agentError("conflict", "agent.task.tool_fence_rejected")
			}
			return run, err
		}
	} else {
		statement, args, err := query.NewWorkspaceSelectBuilder(s.store.Renderer(), agentRunTable, workspaceID).
			Columns("payload_json", "status", "lease_owner", "fencing_token").
			Where(query.And(agentRunKindPredicate(agentRunKindTask), query.Equal("run_id", runID))).Limit(1).Build()
		if err != nil {
			return run, err
		}
		var status, actualOwner string
		var actualToken int64
		if err := tx.QueryRowContext(ctx, statement, args...).Scan(&payload, &status, &actualOwner, &actualToken); err != nil {
			return run, err
		}
		if status != string(agentmodel.AgentTaskRunRunning) || actualOwner != owner || actualToken != token {
			return run, agentError("conflict", "agent.task.tool_fence_rejected")
		}
	}
	err := unmarshalDurableJSON(payload, &run)
	return run, err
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
	return &agentsdk.Error{Class: "rate_limited", Code: code, Message: code, Retryable: false}
}
