package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

type conversationFollowUpState struct {
	Status          string `json:"status"`
	ObservationHash string `json:"observation_hash"`
	Occurrence      int    `json:"occurrence"`
	LastTaskID      string `json:"last_task_id"`
	CreatedAt       int64  `json:"created_at"`
}

func parseConversationFollowUpReport(raw string) (agentsdk.ConversationFollowUpReport, string, error) {
	var report agentsdk.ConversationFollowUpReport
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&report) != nil {
		return report, "", conversationError("bad_request", "follow_up_report_invalid")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return report, "", conversationError("bad_request", "follow_up_report_invalid")
	}
	report.Status, report.Observation, report.Summary = strings.TrimSpace(report.Status), strings.TrimSpace(report.Observation), strings.TrimSpace(report.Summary)
	if (report.Status != agentsdk.ConversationFollowUpReportActive && report.Status != agentsdk.ConversationFollowUpReportCompleted) ||
		report.Observation == "" || report.Summary == "" || len(report.Observation) > 8192 || len(report.Summary) > 4000 ||
		!utf8.ValidString(report.Observation) || !utf8.ValidString(report.Summary) || strings.ContainsRune(report.Observation, 0) || strings.ContainsRune(report.Summary, 0) {
		return report, "", conversationError("bad_request", "follow_up_report_invalid")
	}
	observation := report.Observation
	if json.Valid([]byte(observation)) {
		var value any
		if unmarshalDurableJSON([]byte(observation), &value) == nil {
			var compact bytes.Buffer
			encoder := json.NewEncoder(&compact)
			encoder.SetEscapeHTML(false)
			if encoder.Encode(value) == nil {
				observation = strings.TrimSpace(compact.String())
			}
		}
	}
	digest := sha256.Sum256([]byte(observation))
	return report, hex.EncodeToString(digest[:]), nil
}

func (s *ConversationStore) readConversationFollowUpState(ctx context.Context, tx *sql.Tx, owner, planID string) (conversationFollowUpState, bool, error) {
	var state conversationFollowUpState
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
		Columns("status", "observation_hash", "occurrence", "last_task_id", "created_at").
		Where(conversationTaskRecordPredicate(conversationTaskKindFollowState, owner, planID)).Build()
	if err != nil {
		return state, false, err
	}
	err = tx.QueryRowContext(ctx, statement, args...).Scan(&state.Status, &state.ObservationHash, &state.Occurrence, &state.LastTaskID, &state.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return state, false, nil
	}
	return state, err == nil, err
}

func (s *ConversationStore) saveConversationFollowUpState(ctx context.Context, tx *sql.Tx, owner, runtimeID, planID string, state conversationFollowUpState, insert bool, now time.Time) error {
	if insert {
		statement, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationTaskTable).
			Columns("record_kind", "owner_key", "task_id", "runtime_id", "status", "observation_hash", "occurrence", "last_task_id", "created_at", "updated_at", "payload_json").
			Values(conversationTaskKindFollowState, owner, planID, runtimeID, state.Status, state.ObservationHash, state.Occurrence, state.LastTaskID, now.UnixMilli(), now.UnixMilli(), "{}").Build()
		return conversationExec(ctx, tx, statement, args, err)
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable).
		Set("status", state.Status).Set("observation_hash", state.ObservationHash).Set("occurrence", state.Occurrence).
		Set("last_task_id", state.LastTaskID).Set("updated_at", now.UnixMilli()).
		Where(conversationTaskRecordPredicate(conversationTaskKindFollowState, owner, planID)).Build()
	return conversationCAS(ctx, tx, statement, args, err)
}

func (s *ConversationStore) enqueueConversationFollowUpEvent(ctx context.Context, tx *sql.Tx, event agentsdk.ConversationFollowUpEvent) error {
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationTaskTable).
		Columns("record_kind", "owner_key", "task_id", "runtime_id", "status", "lease_owner", "fencing_token", "lease_expires_at", "attempt", "next_attempt_at", "payload_json", "created_at", "updated_at").
		Values(conversationTaskKindFollowEvent, conversationOwner(event.Authority), event.ID, event.Authority.RuntimeID, "pending", "", 0, 0, 0, 0, conversationJSONParam(event), event.OccurredAt.UnixMilli(), event.OccurredAt.UnixMilli()).
		OnConflictDoNothing("record_kind", "owner_key", "task_id").Build()
	return conversationExec(ctx, tx, statement, args, err)
}

func conversationFollowUpEventID(parts ...string) string {
	return "followup_" + conversationStringsHash(parts...)[:64]
}

func (s *ConversationStore) recordConversationFollowUpTerminal(ctx context.Context, tx *sql.Tx, row conversationTaskRow, run agentsdk.ConversationRun, result string, now time.Time) (agentsdk.ConversationTask, error) {
	task := row.task
	if task.FollowUp == nil || row.schedule == nil || run.Status == "cancelled" {
		return task, nil
	}
	owner := conversationOwner(row.authority)
	state, found, err := s.readConversationFollowUpState(ctx, tx, owner, row.schedule.PlanID)
	if err != nil {
		return task, err
	}
	if found && state.Status == agentsdk.ConversationFollowUpReportCompleted {
		// Completion is terminal for every later outcome. A Scheduler window that
		// was already in flight must not reopen the follow-up or report a stale
		// failure after the user has received completion.
		return task, nil
	}
	state.Occurrence++
	state.LastTaskID = task.ID
	if !found {
		state.CreatedAt = now.UnixMilli()
		state.Status = agentsdk.ConversationFollowUpReportActive
	}
	kind, summary, errorCode := "", "", run.ErrorCode
	if run.Status == "completed" {
		report, observationHash, parseErr := parseConversationFollowUpReport(result)
		if parseErr != nil {
			task.Status = agentsdk.ConversationTaskStatusFailed
			task.ErrorCode = "follow_up_report_invalid"
			kind, errorCode = agentsdk.ConversationFollowUpEventFailed, task.ErrorCode
		} else {
			summary = report.Summary
			if report.Status == agentsdk.ConversationFollowUpReportCompleted {
				kind = agentsdk.ConversationFollowUpEventCompleted
				state.Status = agentsdk.ConversationFollowUpReportCompleted
			} else if found && state.ObservationHash != "" && state.ObservationHash != observationHash {
				kind = agentsdk.ConversationFollowUpEventChanged
			}
			state.ObservationHash = observationHash
		}
	} else {
		kind = agentsdk.ConversationFollowUpEventFailed
		if errorCode == "" {
			errorCode = "task_failed"
		}
	}
	if err = s.saveConversationFollowUpState(ctx, tx, owner, row.authority.RuntimeID, row.schedule.PlanID, state, !found, now); err != nil {
		return task, err
	}
	if kind == "" {
		return task, nil
	}
	event := agentsdk.ConversationFollowUpEvent{
		ID: conversationFollowUpEventID(row.schedule.PlanID, task.ID, run.ID, kind), Kind: kind, Authority: row.authority,
		PlanID: row.schedule.PlanID, TaskID: task.ID, RunID: run.ID, Goal: task.Goal, Summary: summary,
		ErrorCode: errorCode, Occurrence: state.Occurrence, OccurredAt: now,
	}
	return task, s.enqueueConversationFollowUpEvent(ctx, tx, event)
}

func (s *ConversationStore) recordConversationFollowUpWaiting(ctx context.Context, tx *sql.Tx, run agentsdk.ConversationRun, authority agentsdk.ConversationAuthority, interaction agentsdk.ConversationInteraction, now time.Time) error {
	if run.BackgroundTask == nil || run.BackgroundTask.FollowUp == nil {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).
		Where(query.And(conversationTaskPredicate(conversationOwner(authority), run.BackgroundTask.TaskID), query.Equal("source_conversation_id", run.ConversationID))).Build()
	if err != nil {
		return err
	}
	row, err := scanConversationTask(tx.QueryRowContext(ctx, statement, args...))
	if err != nil {
		return err
	}
	if row.schedule == nil || row.task.FollowUp == nil {
		return conversationError("conflict", "follow_up_scope_changed")
	}
	state, found, err := s.readConversationFollowUpState(ctx, tx, conversationOwner(authority), row.schedule.PlanID)
	if err != nil {
		return err
	}
	if found && state.Status == agentsdk.ConversationFollowUpReportCompleted {
		return nil
	}
	occurrence := state.Occurrence + 1
	event := agentsdk.ConversationFollowUpEvent{
		ID:   conversationFollowUpEventID(row.schedule.PlanID, row.task.ID, run.ID, interaction.ID, strconv.FormatInt(interaction.Revision, 10)),
		Kind: agentsdk.ConversationFollowUpEventNeedsAction, Authority: authority, PlanID: row.schedule.PlanID,
		TaskID: row.task.ID, RunID: run.ID, Goal: row.task.Goal, Question: interaction.Question, Occurrence: occurrence, OccurredAt: now,
	}
	return s.enqueueConversationFollowUpEvent(ctx, tx, event)
}

type conversationFollowUpEventRow struct {
	OwnerKey, TaskID, RuntimeID, Status, LeaseOwner string
	Fence, LeaseExpires, Attempt, CreatedAt         int64
	Event                                           agentsdk.ConversationFollowUpEvent
}

func scanConversationFollowUpEvent(row interface{ Scan(...any) error }) (conversationFollowUpEventRow, error) {
	var result conversationFollowUpEventRow
	var payload []byte
	err := row.Scan(&result.OwnerKey, &result.TaskID, &result.RuntimeID, &result.Status, &result.LeaseOwner, &result.Fence, &result.LeaseExpires, &result.Attempt, &result.CreatedAt, &payload)
	if err != nil {
		return result, err
	}
	if err = unmarshalDurableJSON(payload, &result.Event); err != nil {
		return result, fmt.Errorf("decode Conversation Follow-up event %q: %w", result.TaskID, err)
	}
	if result.TaskID == "" || result.TaskID != result.Event.ID || result.RuntimeID != result.Event.Authority.RuntimeID ||
		result.OwnerKey != conversationOwner(result.Event.Authority) || result.CreatedAt != result.Event.OccurredAt.UnixMilli() {
		return conversationFollowUpEventRow{}, conversationError("conflict", "follow_up_event_projection_invalid")
	}
	return result, nil
}

func (s *ConversationStore) ClaimConversationFollowUpEvent(ctx context.Context, runtimeID, owner string, ttl time.Duration) (persistence.ConversationFollowUpEventClaim, bool, error) {
	var claim persistence.ConversationFollowUpEventClaim
	if runtimeID == "" || owner == "" || ttl <= 0 {
		return claim, false, conversationError("bad_request", "follow_up_claim_invalid")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		builder := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
			Columns("owner_key", "task_id", "runtime_id", "status", "lease_owner", "fencing_token", "lease_expires_at", "attempt", "created_at", "payload_json").
			Where(query.And(conversationTaskKindPredicate(conversationTaskKindFollowEvent), query.Equal("runtime_id", runtimeID), query.LessThanOrEqual("next_attempt_at", now.UnixMilli()), query.Or(
				query.Equal("status", "pending"), query.And(query.Equal("status", "publishing"), query.LessThanOrEqual("lease_expires_at", now.UnixMilli())),
			))).OrderBy(query.Ascending("created_at"), query.Ascending("task_id")).Limit(1)
		if profile := s.store.Profile(); profile != nil && profile.Capabilities().RowLock {
			var err error
			builder, err = profile.ApplyClaimLock(builder, profile.Capabilities().SkipLocked)
			if err != nil {
				return err
			}
		}
		statement, args, err := builder.Build()
		if err != nil {
			return err
		}
		row, err := scanConversationFollowUpEvent(tx.QueryRowContext(ctx, statement, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		fence := row.Fence + 1
		statement, args, err = query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable).
			Set("status", "publishing").Set("lease_owner", owner).Set("fencing_token", fence).Set("lease_expires_at", now.Add(ttl).UnixMilli()).
			Set("attempt", row.Attempt+1).Set("updated_at", now.UnixMilli()).
			Where(query.And(conversationTaskRecordPredicate(conversationTaskKindFollowEvent, row.OwnerKey, row.Event.ID), query.Equal("status", row.Status), query.Equal("fencing_token", row.Fence))).Build()
		if err = conversationCAS(ctx, tx, statement, args, err); err != nil {
			return err
		}
		claim = persistence.ConversationFollowUpEventClaim{Event: row.Event, Owner: owner, Fence: fence}
		return nil
	})
	return claim, claim.Event.ID != "", err
}

func (s *ConversationStore) transitionConversationFollowUpEvent(ctx context.Context, claim persistence.ConversationFollowUpEventClaim, complete bool) error {
	if claim.Event.ID == "" || claim.Owner == "" || claim.Fence < 1 {
		return conversationError("bad_request", "follow_up_claim_invalid")
	}
	now := time.Now().UTC()
	status, next := "pending", now.Add(time.Second).UnixMilli()
	if complete {
		status, next = "published", 0
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationTaskTable).
		Set("status", status).Set("lease_owner", "").Set("lease_expires_at", 0).Set("next_attempt_at", next).Set("updated_at", now.UnixMilli()).
		Where(query.And(conversationTaskRecordPredicate(conversationTaskKindFollowEvent, conversationOwner(claim.Event.Authority), claim.Event.ID), query.Equal("status", "publishing"), query.Equal("lease_owner", claim.Owner), query.Equal("fencing_token", claim.Fence))).Build()
	return conversationCAS(ctx, s.store.Database(), statement, args, err)
}

func (s *ConversationStore) CompleteConversationFollowUpEvent(ctx context.Context, claim persistence.ConversationFollowUpEventClaim) error {
	return s.transitionConversationFollowUpEvent(ctx, claim, true)
}

func (s *ConversationStore) ReleaseConversationFollowUpEvent(ctx context.Context, claim persistence.ConversationFollowUpEventClaim) error {
	return s.transitionConversationFollowUpEvent(ctx, claim, false)
}

var _ persistence.ConversationFollowUpEventRepository = (*ConversationStore)(nil)
