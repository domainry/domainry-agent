package agent

import (
	"context"
	"database/sql"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

// Mark only unresolved writes. A cancellation is not proof that an external
// effect failed, and completed/pending provider receipts remain authoritative.
// The caller commits these events with the cancellation in one transaction.
func (s *ConversationStore) interruptConversationWrites(ctx context.Context, tx *sql.Tx, row *conversationRunRow) error {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).Columns(conversationToolRecordColumns...).Where(query.And(
		conversationScope(row.Authority, row.Run.ConversationID), query.Equal("run_id", row.Run.ID),
		query.Equal("state", "started"), query.Equal("effect_kind", "write"),
	)).OrderBy(query.Ascending("step_no"), query.Ascending("call_key")).Build()
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	var calls []persistence.ConversationToolExecution
	for rows.Next() {
		var call persistence.ConversationToolExecution
		call, err = scanConversationToolRecord(rows)
		if err != nil {
			return errorsJoinClose(err, rows)
		}
		calls = append(calls, call)
	}
	err = errorsJoinClose(rows.Err(), rows)
	if err != nil {
		return err
	}
	if len(calls) == 0 {
		return nil
	}
	claim := persistence.ConversationClaim{Authority: row.Authority, Run: row.Run, Owner: row.Owner, Fence: row.Fence}
	now := time.Now().UTC()
	step := calls[0].Step
	items := make([]conversationToolBatchEventItem, len(calls))
	for index := range calls {
		if calls[index].Step != step {
			return conversationError("conflict", "tool_projection_drift")
		}
		calls[index].State = "uncertain"
		calls[index].Result = &agentsdk.ConversationToolResult{Status: "uncertain", ErrorCode: "external_result_unknown"}
		calls[index].UpdatedAt = now
		items[index] = conversationToolBatchEventItem{
			CallID: calls[index].Call.ID, Tool: calls[index].Call.Name, Status: "uncertain", Effect: calls[index].Definition.Effect,
			ErrorCode: "external_result_unknown",
		}
	}
	if err = s.updateConversationToolBatch(ctx, tx, claim, step, calls); err != nil {
		return err
	}
	if err = s.event(ctx, tx, row, "tools.settled", map[string]any{"step": step, "attempt": row.Run.Attempt, "items": items}); err != nil {
		return err
	}
	return nil
}

func (s *ConversationStore) cancelledToolReceiptRow(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim, number int, callID string) (conversationRunRow, error) {
	row, err := s.runRow(ctx, tx, claim.Run.ConversationID, claim.Run.ID, claim.Authority)
	if err != nil {
		return row, err
	}
	if row.Run.Status != "cancelled" || row.Owner != "" || claim.Fence < 1 || row.Fence-1 != claim.Fence || claim.Owner == "" {
		return row, conversationError("conflict", "lease_lost")
	}
	var call persistence.ConversationToolExecution
	found, err := s.readExecutionTool(ctx, tx, claim, number, callID, &call)
	if err != nil {
		return row, err
	}
	if !found || call.LeaseOwner != claim.Owner || call.Fence != claim.Fence {
		return row, conversationError("conflict", "lease_lost")
	}
	return row, nil
}
