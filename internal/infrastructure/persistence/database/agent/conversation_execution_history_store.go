package agent

import (
	"context"
	"database/sql"

	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

// ExecutionHistory validates the current owner/lease/fence once. Both queries
// read hot result/receipt rows directly; neither joins input snapshots/catalogs
// nor asks the database to parse any JSON.
func (s *ConversationStore) ExecutionHistory(ctx context.Context, claim persistence.ConversationClaim, before int) ([]persistence.ConversationExecutionStep, []persistence.ConversationToolExecution, []int, error) {
	if before < 0 || before > 256 {
		return nil, nil, nil, conversationError("bad_request", "step_invalid")
	}
	steps := []persistence.ConversationExecutionStep{}
	tools := []persistence.ConversationToolExecution{}
	terminalSteps := []int{}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.claimed(ctx, tx, claim); err != nil {
			return err
		}
		for _, table := range []string{conversationRunStepTable, conversationToolCallTable} {
			statement, args, err := s.executionHistoryStatement(claim, before, table)
			if err != nil {
				return err
			}
			rows, err := tx.QueryContext(ctx, statement, args...)
			if err != nil {
				return err
			}
			readErr := func() error {
				for rows.Next() {
					if table == conversationRunStepTable {
						physical, value, scanErr := scanConversationStepRecord(rows)
						if scanErr != nil {
							return errorsJoinClose(scanErr, rows)
						}
						steps = append(steps, persistence.ConversationExecutionStep{Number: physical.step, Result: value.Result, CreatedAt: value.CreatedAt, UpdatedAt: value.UpdatedAt})
						if value.InteractiveTerminal {
							terminalSteps = append(terminalSteps, physical.step)
						}
					} else {
						value, scanErr := scanConversationToolRecord(rows)
						if scanErr != nil {
							return errorsJoinClose(scanErr, rows)
						}
						tools = append(tools, value)
					}
				}
				return errorsJoinClose(rows.Err(), rows)
			}()
			if readErr != nil {
				return readErr
			}
		}
		return nil
	})
	if err != nil {
		return nil, nil, nil, err
	}
	return steps, tools, terminalSteps, nil
}

func (s *ConversationStore) executionHistoryStatement(claim persistence.ConversationClaim, before int, table string) (string, []any, error) {
	if table != conversationRunStepTable && table != conversationToolCallTable {
		return "", nil, conversationError("bad_request", "execution_kind_invalid")
	}
	columns := conversationStepRecordColumns
	if table == conversationToolCallTable {
		columns = conversationToolRecordColumns
	}
	return query.NewSelectBuilder(s.store.Renderer(), table).Columns(columns...).Where(query.And(
		conversationScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID), query.LessThan("step_no", before),
	)).OrderBy(query.Ascending("step_no")).Build()
}
