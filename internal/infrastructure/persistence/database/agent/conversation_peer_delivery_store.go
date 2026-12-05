package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func (s *ConversationStore) peerMessageReady(ctx context.Context, db conversationDB, m sdk.ConversationAgentMessage, a sdk.ConversationAuthority) (bool, error) {
	d, err := s.conversationDelegation(ctx, db, m.DelegationID, a)
	if err != nil {
		return false, err
	}
	if !peerMessageMatchesDelegation(m, d) {
		return false, nil
	}
	if m.AfterRunID != "" {
		row, err := s.runRow(ctx, db, m.ConversationID, m.AfterRunID, a)
		if err != nil {
			return false, err
		}
		if !row.Run.Terminal() {
			return false, nil
		}
	}
	return true, nil
}

func peerMessageMatchesDelegation(m sdk.ConversationAgentMessage, d sdk.ConversationDelegation) bool {
	if m.Superseded || d.SubjectExited || m.DelegationID != d.ID {
		return false
	}
	if m.ParticipantUserID != "" {
		grant, allowed := delegationParticipant(d, m.ParticipantUserID, "communicate")
		if !allowed || grant.Revision != m.ParticipantRevision || m.FromUserID != m.ParticipantUserID {
			return false
		}
	}
	if m.BriefVersion != d.Brief.Version || max(1, m.AgreementRevision) != d.AgreementRevision {
		return false
	}
	if m.ConversationID != d.ConversationID && m.ConversationID != d.SourceConversationID {
		return false
	}
	if m.DisagreementID != "" {
		current := false
		for _, issue := range d.Disagreements {
			current = current || issue.ID == m.DisagreementID && issue.Revision == m.DisagreementRevision
		}
		if !current {
			return false
		}
	}
	return true
}

func (s *ConversationStore) updatePeerMessageRecords(ctx context.Context, db conversationDB, scope query.Predicate, messages []sdk.ConversationAgentMessage, terminalCode string) error {
	if len(messages) == 0 {
		return nil
	}
	matches := make([]query.Predicate, len(messages))
	deliveryStatuses := make([]string, len(messages))
	consumedAt := make([]int64, len(messages))
	seen := make(map[string]struct{}, len(messages))
	for index := range messages {
		if messages[index].ID == "" {
			return conversationError("conflict", "agent_message_invalid")
		}
		if _, duplicate := seen[messages[index].ID]; duplicate {
			return conversationError("conflict", "agent_message_invalid")
		}
		seen[messages[index].ID] = struct{}{}
		var err error
		deliveryStatuses[index], err = conversationPeerMessageDelivery(messages[index], terminalCode)
		if err != nil {
			return err
		}
		if messages[index].ConsumedAt != nil {
			consumedAt[index] = messages[index].ConsumedAt.UTC().UnixMilli()
		}
		matches[index] = query.And(scope, query.Equal("message_id", messages[index].ID))
	}
	answeredBy := query.CaseWhen(matches[0], messages[0].AnsweredByID)
	superseded := query.CaseWhen(matches[0], messages[0].Superseded)
	deliveryStatus := query.CaseWhen(matches[0], deliveryStatuses[0])
	consumedRunID := query.CaseWhen(matches[0], messages[0].ConsumedByRunID)
	consumedStep := query.CaseWhen(matches[0], messages[0].ConsumedAtStep)
	consumedTime := query.CaseWhen(matches[0], consumedAt[0])
	for index := 1; index < len(matches); index++ {
		answeredBy.When(matches[index], messages[index].AnsweredByID)
		superseded.When(matches[index], messages[index].Superseded)
		deliveryStatus.When(matches[index], deliveryStatuses[index])
		consumedRunID.When(matches[index], messages[index].ConsumedByRunID)
		consumedStep.When(matches[index], messages[index].ConsumedAtStep)
		consumedTime.When(matches[index], consumedAt[index])
	}
	builder := query.NewUpdateBuilder(s.store.Renderer(), conversationAgentMessageTable).
		SetExpression("answered_by_id", answeredBy.Else(query.Column("answered_by_id"))).
		SetExpression("superseded", superseded.Else(query.Column("superseded"))).
		SetExpression("delivery_status", deliveryStatus.Else(query.Column("delivery_status"))).
		Set("terminal_code", terminalCode).
		SetExpression("consumed_run_id", consumedRunID.Else(query.Column("consumed_run_id"))).
		SetExpression("consumed_at_step", consumedStep.Else(query.Column("consumed_at_step"))).
		SetExpression("consumed_at", consumedTime.Else(query.Column("consumed_at")))
	statement, args, err := builder.Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build peer message record batch update: %w", err)
	}
	result, err := db.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("update peer message record batch: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read peer message record batch result: %w", err)
	}
	if affected != int64(len(messages)) {
		return conversationError("conflict", "revision_conflict")
	}
	return nil
}

func (s *ConversationStore) answerPeerMessages(ctx context.Context, db conversationDB, scope query.Predicate, messageIDs []string, answerID string) error {
	if len(messageIDs) == 0 || answerID == "" {
		return conversationError("conflict", "agent_message_invalid")
	}
	values := make([]any, len(messageIDs))
	seen := make(map[string]struct{}, len(messageIDs))
	for index, id := range messageIDs {
		if id == "" {
			return conversationError("conflict", "agent_message_invalid")
		}
		if _, duplicate := seen[id]; duplicate {
			return conversationError("conflict", "agent_message_invalid")
		}
		seen[id], values[index] = struct{}{}, id
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationAgentMessageTable).
		Set("answered_by_id", answerID).
		Where(query.And(scope, query.Equal("superseded", false), query.Equal("answered_by_id", ""), query.In("message_id", values...))).Build()
	if err != nil {
		return fmt.Errorf("build peer question answer batch: %w", err)
	}
	result, err := db.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("answer peer questions batch: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read peer question answer batch result: %w", err)
	}
	if affected != int64(len(messageIDs)) {
		return conversationError("conflict", "peer_question_unavailable")
	}
	return nil
}

func (s *ConversationStore) preparePeerMessageDelivery(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, m *sdk.ConversationAgentMessage, a sdk.ConversationAuthority) error {
	if m.DeliveryMode == "next_run" {
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns("run_id").Where(query.And(conversationRunScope(a, m.ConversationID), query.Or(query.Equal("status", "queued"), query.Equal("status", "running"), query.Equal("status", "waiting_user"), query.Equal("status", "waiting_confirmation"), query.Equal("status", "needs_reconciliation")))).OrderBy(query.Descending("created_at")).Limit(1).Build()
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, q, args...).Scan(&m.AfterRunID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if m.Kind != "reply" {
		return nil
	}
	p := query.And(
		delegationMessageScope(d, a), query.Equal("message_id", m.ReplyToID),
		query.Equal("kind", "question"), query.Equal("superseded", false), query.Equal("answered_by_id", ""),
		query.Equal("brief_version", d.Brief.Version), query.Equal("agreement_revision", d.AgreementRevision),
	)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationAgentMessageTable).Columns(conversationPeerMessageColumns...).Where(p).Build()
	if err != nil {
		return err
	}
	question, err := scanConversationPeerMessage(tx.QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return conversationError("conflict", "peer_question_unavailable")
	}
	if err != nil {
		return err
	}
	if m.FromAgentID != "" && question.ToAgentID != m.FromAgentID {
		return conversationError("forbidden", "peer_reply_actor_invalid")
	}
	expectedRecipient := question.FromAgentID
	if expectedRecipient == "" {
		expectedRecipient = d.FromAgentID
		if question.ToAgentID == d.FromAgentID {
			expectedRecipient = d.ToAgentID
		}
	}
	if m.ToAgentID != expectedRecipient {
		return conversationError("forbidden", "peer_reply_actor_invalid")
	}
	// Close all equivalent waits only when their sender, direction, exact
	// agreement and source/document scope match the replied-to question.
	// Operation confirmations live in the interaction store and never enter
	// this merge path.
	questionMatchKey, err := conversationPeerQuestionMatchKey(question)
	if err != nil {
		return err
	}
	q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationAgentMessageTable).Columns("message_id").Where(query.And(
		delegationMessageScope(d, a), query.Equal("question_match_key", questionMatchKey),
		query.Equal("kind", "question"), query.Equal("superseded", false), query.Equal("answered_by_id", ""),
		query.Equal("brief_version", d.Brief.Version), query.Equal("agreement_revision", d.AgreementRevision),
	)).OrderBy(query.Ascending("message_id")).Build()
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	targets := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return errorsJoinClose(err, rows)
		}
		targets = append(targets, id)
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish equivalent peer questions: %w", err)
	}
	if len(targets) == 0 {
		return conversationError("conflict", "peer_question_unavailable")
	}
	for _, target := range targets {
		m.AnsweredQuestionIDs = append(m.AnsweredQuestionIDs, target)
	}
	if err = s.answerPeerMessages(ctx, tx, delegationMessageScope(d, a), targets, m.ID); err != nil {
		return err
	}
	slices.Sort(m.AnsweredQuestionIDs)
	return nil
}

func (s *ConversationStore) supersedePeerMessages(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, a sdk.ConversationAuthority) error {
	validParticipant := query.Equal("participant_user_id", "")
	for _, participant := range d.Participants {
		grant, allowed := delegationParticipant(d, participant.UserID, "communicate")
		if allowed {
			validParticipant = query.Or(validParticipant, query.And(query.Equal("participant_user_id", participant.UserID), query.Equal("participant_revision", grant.Revision)))
		}
	}
	invalid := query.Or(
		query.NotEqual("brief_version", d.Brief.Version),
		query.NotEqual("agreement_revision", d.AgreementRevision),
		query.Not(validParticipant),
	)
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationAgentMessageTable).
		Set("superseded", true).Set("delivery_status", peerMessageDeliverySuperseded).Set("terminal_code", "delegation_revision_changed").
		Where(query.And(delegationMessageScope(d, a), query.Equal("delivery_status", peerMessageDeliveryPending), invalid)).Build()
	if err != nil {
		return fmt.Errorf("build peer message supersession: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("supersede peer messages: %w", err)
	}
	return nil
}
