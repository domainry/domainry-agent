package agent

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func (s *ConversationStore) ConversationExternalAgentTasks(ctx context.Context, agentID string, limit int, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationTask, bool, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, false, err
	}
	if limit < 1 || limit > 32 {
		return nil, false, conversationError("bad_request", "external_agent_query_invalid")
	}
	status := query.Or(
		query.Equal("status", agentsdk.ConversationTaskStatusQueued),
		query.Equal("status", agentsdk.ConversationTaskStatusRunning),
		query.And(query.Equal("status", agentsdk.ConversationTaskStatusCancelled), query.Equal("external_execution_status", "stop_requested")),
	)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(query.And(
		conversationTaskKindPredicate(conversationTaskKindTask),
		query.Equal("owner_key", conversationOwner(a)),
		query.Equal("agent_id", agentID),
		query.Equal("agent_external", 1),
		query.Equal("external_execution_present", 1),
		status,
	)).OrderBy(query.Ascending("created_at"), query.Ascending("task_id")).Limit(limit + 1).Build()
	if err != nil {
		return nil, false, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, false, err
	}
	out := make([]agentsdk.ConversationTask, 0, limit+1)
	for rows.Next() {
		row, scanErr := scanConversationTask(rows)
		if scanErr != nil {
			return nil, false, errorsJoinClose(scanErr, rows)
		}
		if row.authority != a {
			return nil, false, errorsJoinClose(conversationError("forbidden", "external_agent_identity_mismatch"), rows)
		}
		out = append(out, row.task)
	}
	if err = rows.Err(); err != nil {
		return nil, false, errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return nil, false, err
	}
	if len(out) > limit {
		return out[:limit], false, nil
	}
	return out, true, nil
}

func (s *ConversationStore) externalAgentTaskRow(ctx context.Context, tx *sql.Tx, taskID string, a agentsdk.ConversationAuthority) (conversationTaskRow, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(a), taskID)).Build()
	if err != nil {
		return conversationTaskRow{}, err
	}
	row, err := scanConversationTask(tx.QueryRowContext(ctx, q, args...))
	if err != nil {
		return row, err
	}
	if row.authority != a {
		return row, conversationError("forbidden", "external_agent_identity_mismatch")
	}
	return row, nil
}

func validExternalAgentTask(task agentsdk.ConversationTask, agentID string) bool {
	return task.DelegationID != "" && task.Agent != nil && task.Agent.ID == agentID && task.Agent.External != nil && task.ExternalExecution != nil && task.Agent.External.Protocol == task.ExternalExecution.Protocol && task.Agent.External.Version == task.ExternalExecution.Version && task.Agent.External.Capabilities == task.ExternalExecution.Capabilities
}

func (s *ConversationStore) ClaimConversationExternalAgentTask(ctx context.Context, taskID string, in agentsdk.ConversationExternalAgentClaim, a agentsdk.ConversationAuthority) (persistence.ConversationExternalAgentTaskRecord, error) {
	var out persistence.ConversationExternalAgentTaskRecord
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(a); err != nil {
			return err
		}
		key := conversationStringsHash("external-agent-claim", taskID, in.ClientID)
		if replay, err := s.collaborationReplay(ctx, tx, a, key, in, &out); err != nil || replay {
			out.Replay = replay
			return err
		}
		row, err := s.externalAgentTaskRow(ctx, tx, taskID, a)
		if err != nil {
			return err
		}
		task := row.task
		if !validExternalAgentTask(task, in.AgentID) {
			return conversationError("not_found", "external_agent_task_not_found")
		}
		if task.Status != agentsdk.ConversationTaskStatusQueued || task.ExternalExecution.Status != "waiting_claim" {
			return conversationError("conflict", "external_agent_task_claimed")
		}
		if in.Capabilities != task.ExternalExecution.Capabilities {
			return conversationError("conflict", "external_agent_capability_mismatch")
		}
		d, err := s.conversationDelegation(ctx, tx, task.DelegationID, a)
		if err != nil {
			return err
		}
		if d.TaskID != task.ID || d.ToAgentID != in.AgentID || d.Status != "accepted" {
			return conversationError("conflict", "external_agent_task_unavailable")
		}
		now := time.Now().UTC().Truncate(time.Millisecond)
		exec := task.ExternalExecution
		exec.Status, exec.ClaimClientID = "running", in.ClientID
		exec.SessionID = "exts_" + conversationStringsHash(conversationOwner(a), taskID, in.ClientID, strconv.Itoa(exec.Attempt))[:32]
		exec.ClaimedAt, exec.UpdatedAt = &now, now
		task.Status, task.UpdatedAt = agentsdk.ConversationTaskStatusRunning, now
		setConversationTaskGoalPhase(&task, now)
		q, args, err := setConversationTaskPhysical(query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable), task).Set("updated_at", now.UnixMilli()).Set("payload_json", conversationTaskPayloadParam(task)).Where(query.And(conversationTaskPredicate(conversationOwner(a), task.ID), query.Equal("status", agentsdk.ConversationTaskStatusQueued))).Build()
		if err = conversationCAS(ctx, tx, q, args, err); err != nil {
			return err
		}
		previous := d.Revision
		d.Status, d.Revision, d.UpdatedAt = "running", previous+1, now
		if err = s.saveConversationDelegation(ctx, tx, d, previous, a); err != nil {
			return err
		}
		out = persistence.ConversationExternalAgentTaskRecord{Task: task, Delegation: d}
		return s.saveCollaborationMutation(ctx, tx, a, key, in, out)
	})
	return out, err
}

func validExternalEvent(event agentsdk.ConversationExternalAgentEvent, details bool) bool {
	if event.Kind != "progress" && event.Kind != "tool" && event.Kind != "message" && event.Kind != "completed" && event.Kind != "failed" && event.Kind != "cancelled" {
		return false
	}
	if strings.TrimSpace(event.Summary) == "" || len(event.Summary) > 2048 || len(event.Detail) > 8192 || len(event.Tool) > 255 || len(event.Usage) > 8192 {
		return false
	}
	if !details && (event.Kind == "tool" || event.Detail != "" || event.Tool != "" || len(event.Usage) > 0) {
		return false
	}
	return event.Progress == nil || *event.Progress >= 0 && *event.Progress <= 1
}

func (s *ConversationStore) acknowledgeExternalMessages(ctx context.Context, tx *sql.Tx, d agentsdk.ConversationDelegation, task agentsdk.ConversationTask, in agentsdk.ConversationExternalAgentReport, a agentsdk.ConversationAuthority) error {
	if len(in.AcknowledgedMessages) > 8 {
		return conversationError("bad_request", "external_agent_messages_invalid")
	}
	if len(in.AcknowledgedMessages) == 0 {
		return nil
	}
	values := make([]any, len(in.AcknowledgedMessages))
	positions := make(map[string]int, len(in.AcknowledgedMessages))
	for index, id := range in.AcknowledgedMessages {
		if !personalMemoryKey(id) {
			return conversationError("bad_request", "external_agent_messages_invalid")
		}
		if _, duplicate := positions[id]; duplicate {
			return conversationError("bad_request", "external_agent_messages_invalid")
		}
		positions[id], values[index] = index, id
	}
	scope := query.And(
		query.Equal("owner_key", conversationOwner(a)), query.Equal("delegation_id", d.ID),
		query.Equal("conversation_id", task.ExecutionConversationID), query.Equal("delivery_status", peerMessageDeliveryPending),
	)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationAgentMessageTable).
		Columns(conversationPeerMessageColumns...).Where(query.And(scope, query.In("message_id", values...))).Build()
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	messages := make([]agentsdk.ConversationAgentMessage, len(in.AcknowledgedMessages))
	found := make([]bool, len(in.AcknowledgedMessages))
	for rows.Next() {
		message, scanErr := scanConversationPeerMessage(rows)
		if scanErr != nil {
			return errorsJoinClose(scanErr, rows)
		}
		id := message.ID
		index, expected := positions[id]
		if !expected || found[index] {
			return errorsJoinClose(conversationError("unavailable", "agent_message_projection_invalid"), rows)
		}
		messages[index] = message
		found[index] = true
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(err, rows)
	}
	if err = rows.Close(); err != nil {
		return err
	}
	for _, exists := range found {
		if !exists {
			return conversationError("conflict", "agent_message_consumed")
		}
	}
	if task.Agent == nil || task.ExternalExecution == nil {
		return conversationError("conflict", "agent_message_not_ready")
	}
	afterRunIDs := make([]any, 0, len(messages))
	afterRunSeen := make(map[string]bool, len(messages))
	for _, message := range messages {
		if !peerMessageMatchesDelegation(message, d) || message.ToAgentID != task.Agent.ID {
			return conversationError("conflict", "agent_message_not_ready")
		}
		if message.AfterRunID != "" && !afterRunSeen[message.AfterRunID] {
			afterRunSeen[message.AfterRunID] = true
			afterRunIDs = append(afterRunIDs, message.AfterRunID)
		}
	}
	if len(afterRunIDs) > 0 {
		q, args, err = query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.And(
			conversationRunScope(a, task.ExecutionConversationID), query.In("run_id", afterRunIDs...),
		)).Build()
		if err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		terminal := make(map[string]bool, len(afterRunIDs))
		for rows.Next() {
			row, scanErr := scanConversationRun(rows)
			if scanErr != nil {
				return errorsJoinClose(scanErr, rows)
			}
			terminal[row.Run.ID] = row.Run.Terminal()
		}
		if err = rows.Err(); err != nil {
			return errorsJoinClose(err, rows)
		}
		if err = rows.Close(); err != nil {
			return err
		}
		for runID := range afterRunSeen {
			if !terminal[runID] {
				return conversationError("conflict", "agent_message_not_ready")
			}
		}
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for index := range messages {
		messages[index].ConsumedAtStep, messages[index].ConsumedByRunID, messages[index].ConsumedAt = int(task.ExternalExecution.LastEventSeq), in.SessionID, &now
	}
	return s.updatePeerMessageRecords(ctx, tx, scope, messages, "")
}

func (s *ConversationStore) ReportConversationExternalAgentTask(ctx context.Context, taskID string, in agentsdk.ConversationExternalAgentReport, a agentsdk.ConversationAuthority) (persistence.ConversationExternalAgentTaskRecord, error) {
	var out persistence.ConversationExternalAgentTaskRecord
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(a); err != nil {
			return err
		}
		key := conversationStringsHash("external-agent-report", taskID, in.ClientID)
		if replay, err := s.collaborationReplay(ctx, tx, a, key, in, &out); err != nil || replay {
			out.Replay = replay
			return err
		}
		row, err := s.externalAgentTaskRow(ctx, tx, taskID, a)
		if err != nil {
			return err
		}
		task := row.task
		if !validExternalAgentTask(task, in.AgentID) {
			return conversationError("not_found", "external_agent_task_not_found")
		}
		exec := task.ExternalExecution
		if exec.SessionID != in.SessionID || exec.Status != "running" && exec.Status != "stop_requested" {
			return conversationError("conflict", "external_agent_session_invalid")
		}
		if exec.LastEventSeq != in.ExpectedLastEventSeq || len(in.Events) > 16 || len(in.Events) == 0 && len(in.AcknowledgedMessages) == 0 {
			return conversationError("conflict", "external_agent_event_cursor_invalid")
		}
		d, err := s.conversationDelegation(ctx, tx, task.DelegationID, a)
		if err != nil {
			return err
		}
		terminal := ""
		now := time.Now().UTC().Truncate(time.Millisecond)
		for i := range in.Events {
			event := in.Events[i]
			if event.Seq != in.ExpectedLastEventSeq+int64(i)+1 || !validExternalEvent(event, exec.DetailsAvailable) || terminal != "" {
				return conversationError("bad_request", "external_agent_event_invalid")
			}
			event.Attempt, event.CreatedAt = exec.Attempt, now
			if event.Kind == "completed" || event.Kind == "failed" || event.Kind == "cancelled" {
				terminal = event.Kind
			}
			exec.Events = append(exec.Events, event)
			exec.LastEventSeq = event.Seq
		}
		if len(exec.Events) > 128 {
			exec.Events, exec.EventsComplete = exec.Events[len(exec.Events)-128:], false
		}
		if err = s.acknowledgeExternalMessages(ctx, tx, d, task, in, a); err != nil {
			return err
		}
		exec.UpdatedAt = now
		if terminal == "completed" {
			if d.Status != "delivered" || d.Delivery == nil {
				return conversationError("conflict", "external_agent_delivery_required")
			}
			exec.Status, task.Status, task.CompletedAt = "completed", agentsdk.ConversationTaskStatusCompleted, &now
			task.CompletionEventSeq = exec.LastEventSeq
			task.CompletionEventID = "task_event_" + conversationStringsHash(task.ID, exec.SessionID, strconv.FormatInt(exec.LastEventSeq, 10), terminal)[:32]
		} else if terminal == "failed" {
			exec.Status, task.Status, task.ErrorCode, task.CompletedAt = "failed", agentsdk.ConversationTaskStatusFailed, "external_agent_failed", &now
			if d.Status == "running" || d.Status == "accepted" {
				previous := d.Revision
				d.Status, d.Revision, d.UpdatedAt = "failed", previous+1, now
				if err = s.saveConversationDelegation(ctx, tx, d, previous, a); err != nil {
					return err
				}
			}
		} else if terminal == "cancelled" {
			if !exec.StopRequested || task.Status != agentsdk.ConversationTaskStatusCancelled || in.EffectState != "none" && in.EffectState != "known" && in.EffectState != "unknown" {
				return conversationError("conflict", "external_agent_stop_invalid")
			}
			exec.Status, exec.StopAcknowledged, exec.EffectState = "cancelled", true, in.EffectState
		} else if in.EffectState != "" {
			return conversationError("bad_request", "external_agent_effect_state_invalid")
		}
		task.UpdatedAt = now
		setConversationTaskGoalPhase(&task, now)
		q, args, err := setConversationTaskPhysical(query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable), task).Set("updated_at", now.UnixMilli()).Set("payload_json", conversationTaskPayloadParam(task)).Where(query.And(conversationTaskPredicate(conversationOwner(a), task.ID), query.Equal("updated_at", row.task.UpdatedAt.UnixMilli()))).Build()
		if err = conversationCAS(ctx, tx, q, args, err); err != nil {
			return err
		}
		out = persistence.ConversationExternalAgentTaskRecord{Task: task, Delegation: d}
		return s.saveCollaborationMutation(ctx, tx, a, key, in, out)
	})
	return out, err
}

var _ persistence.ConversationExternalAgentRepository = (*ConversationStore)(nil)
