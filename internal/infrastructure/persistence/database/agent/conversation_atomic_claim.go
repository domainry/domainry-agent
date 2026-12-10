package agent

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
)

func prepareQueuedConversationStartEvent(v *conversationRunRow, data map[string]any, occurredAt time.Time) (agentdriver.HarnessAtomicInsert, error) {
	if v == nil || v.Run.Status != "running" || v.Run.Attempt != 1 || v.ModelPresent {
		return agentdriver.HarnessAtomicInsert{}, fmt.Errorf("queued Conversation atomic start projection is invalid")
	}
	compaction, err := newConversationCompactionProjection("run.started", data, v.Run.Attempt)
	if err != nil {
		return agentdriver.HarnessAtomicInsert{}, err
	}
	if err = projectConversationExecutionEvent(&v.Run, "run.started", data); err != nil {
		return agentdriver.HarnessAtomicInsert{}, err
	}
	// A never-claimed queued Run cannot own a generated assistant message, so
	// the generic interruption probe is intentionally absent from this narrow
	// first-claim path. Retry/takeover claims keep the generic transaction.
	v.EventSeq++
	v.Run.LastEventSeq = v.EventSeq
	v.Run.UpdatedAt = occurredAt
	event := agentsdk.ConversationEvent{RunID: v.Run.ID, Seq: v.EventSeq, Type: "run.started", Data: data, CreatedAt: occurredAt}
	itemKey := conversationRunEventItemKey(v.Run.ID, event.Seq)
	columns := []string{"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "created_at", "payload_json"}
	columns = append(columns, conversationCompactionProjectionColumns...)
	values := []any{conversationOwner(v.Authority), v.Run.ConversationID, conversationItemRunEvent, itemKey, itemKey, v.Run.ID, event.Seq, occurredAt.UnixMilli(), conversationJSONParam(event)}
	values = append(values, compaction.values()...)
	return agentdriver.HarnessAtomicInsert{Table: conversationItemTable, Columns: columns, Values: values}, nil
}

func (s *ConversationStore) claimQueuedConversationAtomically(
	ctx context.Context,
	tx *sql.Tx,
	turn runReadyQueueTurn,
	v, old conversationRunRow,
	eventData map[string]any,
	now time.Time,
) (conversationRunRow, bool, bool, error) {
	if old.Run.Status != "queued" || old.Run.Attempt != 0 || old.ModelPresent || v.Run.Attempt != 1 {
		return v, false, false, nil
	}
	prepared := v
	event, err := prepareQueuedConversationStartEvent(&prepared, eventData, now.UTC())
	if err != nil {
		return v, false, true, err
	}
	update, err := s.conversationRunStateUpdateBuilder(&prepared, old, true, conversationRunPayloadProjectionOnly)
	if err != nil {
		return v, false, true, err
	}
	plan := agentdriver.ConversationAtomicClaimPlan{
		RunUpdate: update, Event: event,
		ReadyQueueTable: agentConversationReadyQueueTable, ReadyQueueScopeKey: conversationRunScopeKey(old.Authority, old.Run.ConversationID), ReadyQueueRunID: old.Run.ID,
		SchedulerScopeTable: agentRunSchedulerScopeTable, SchedulerQueueKey: turn.queueKey,
		SchedulerTenantID: conversationRunTenantKey(old.Authority), SchedulerSubjectID: conversationOwner(old.Authority),
		SchedulerSequence: turn.current, SchedulerUpdatedAt: now.UTC().UnixMilli(),
	}
	statement, args, supported, err := s.store.DatabaseEngine().BuildConversationAtomicClaim(s.store.Renderer(), plan)
	if err != nil || !supported {
		return v, false, supported, err
	}
	var applied int
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&applied); err != nil {
		if err == sql.ErrNoRows {
			return v, false, true, nil
		}
		return v, false, true, fmt.Errorf("commit queued Conversation atomic claim: %w", err)
	}
	if applied != 1 {
		return v, false, true, fmt.Errorf("queued Conversation atomic claim returned %d", applied)
	}
	return prepared, true, true, nil
}
