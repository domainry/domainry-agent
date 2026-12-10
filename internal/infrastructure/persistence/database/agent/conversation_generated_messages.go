package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func conversationMessageGeneration(row conversationRunRow, step int) agentsdk.ConversationMessageGeneration {
	modelAttempt := 1
	if row.ModelPresent && row.ModelRunAttempt == row.Run.Attempt && row.ModelStep == step {
		modelAttempt = row.ModelAttempt
	}
	return agentsdk.ConversationMessageGeneration{Step: step, RunAttempt: row.Run.Attempt, ModelAttempt: modelAttempt, Status: "generating"}
}

// A plain model answer is already represented by its final execution step.
// Host-resolved output, including an interactive terminal tool result, is a
// distinct response and must not rewrite any text the model already exposed.
func conversationResultMessageStep(run agentsdk.ConversationRun, content string) int {
	if len(run.Steps) != 0 {
		last := run.Steps[len(run.Steps)-1]
		if last.Text == content {
			return last.Number
		}
	}
	return -1
}

func (s *ConversationStore) generatedMessagesOwnTail(ctx context.Context, tx *sql.Tx, row conversationRunRow) (bool, error) {
	predicate := query.And(conversationItemScope(row.Authority, row.Run.ConversationID, conversationItemMessage), query.GreaterThan("seq", max(row.Run.UserSeq, row.Run.LastInputSeq)))
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(predicate).Build()
	if err != nil {
		return false, err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		record, scanErr := scanConversationMessageRecord(rows)
		if scanErr != nil {
			return false, errorsJoinClose(scanErr, rows)
		}
		message := record.message
		if message.RunID != row.Run.ID || message.Role != "assistant" || message.Generation == nil {
			return false, errorsJoinClose(conversationError("conflict", "message_projection_drift"), rows)
		}
	}
	return true, errorsJoinClose(rows.Err(), rows)
}

// A model generation has one stable message identity. New steps/retries allocate
// new identities; only a prefix extension of this generation may change its text.
func (s *ConversationStore) generatedMessage(ctx context.Context, tx *sql.Tx, row *conversationRunRow, generation agentsdk.ConversationMessageGeneration, content string) (agentsdk.ConversationMessage, error) {
	return s.generatedMessageWithConversation(ctx, tx, row, generation, content, nil)
}

// generatedMessageWithConversation reuses a Conversation projection already
// loaded and owned by the caller's transaction. When conversation is nil the
// method retains the standalone behavior used by execution events and persists
// LastSeq itself. A caller that supplies conversation must persist it once with
// its other aggregate mutations before committing the transaction.
func (s *ConversationStore) generatedMessageWithConversation(ctx context.Context, tx *sql.Tx, row *conversationRunRow, generation agentsdk.ConversationMessageGeneration, content string, conversation *agentsdk.Conversation) (agentsdk.ConversationMessage, error) {
	id := "msg_" + conversationStringsHash(row.Run.ID, strconv.Itoa(generation.RunAttempt), strconv.Itoa(generation.Step), strconv.Itoa(generation.ModelAttempt))[:32]
	predicate := query.And(conversationItemScope(row.Authority, row.Run.ConversationID, conversationItemMessage), query.Equal("reference_id", id))
	var previous agentsdk.ConversationMessage
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(predicate).Build()
	if err != nil {
		return previous, err
	}
	record, err := scanConversationMessageRecord(tx.QueryRowContext(ctx, q, args...))
	found := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return previous, err
	}
	if found {
		previous = record.message
	}
	if content == "" {
		if !found {
			return previous, nil
		}
		content = previous.Content
	}
	if found {
		if conversation != nil && previous.Seq > conversation.LastSeq {
			return previous, conversationError("conflict", "message_projection_drift")
		}
		if previous.Generation == nil || !strings.HasPrefix(content, previous.Content) || previous.Generation.Status != "generating" && (content != previous.Content || generation.Status != previous.Generation.Status) {
			return previous, conversationError("conflict", "generated_message_conflict")
		}
		if previous.Content == content && previous.Generation.Status == generation.Status {
			return previous, nil
		}
		previous.Content, previous.Generation = content, &generation
		q, args, e := query.NewUpdateBuilder(s.store.Renderer(), conversationItemTable).Set("payload_json", conversationMessagePayloadParam(previous)).Set("message_has_content", strings.TrimSpace(previous.Content) != "").Set("search_text", conversationMessageSearchText(previous)).Where(predicate).Build()
		return previous, conversationCAS(ctx, tx, q, args, e)
	}
	persistConversation := conversation == nil
	if conversation == nil {
		loaded, loadErr := s.get(ctx, tx, row.Run.ConversationID, row.Authority)
		if loadErr != nil {
			return previous, loadErr
		}
		conversation = &loaded
	}
	m := agentsdk.ConversationMessage{ID: id, ConversationID: conversation.ID, RunID: row.Run.ID, Seq: conversation.LastSeq + 1, Role: "assistant", Content: content, Generation: &generation, CreatedAt: time.Now().UTC()}
	if row.Run.BackgroundTask != nil {
		m.BackgroundTaskID = row.Run.BackgroundTask.TaskID
	}
	if err = s.insertMessage(ctx, tx, m, row.Authority); err != nil {
		return m, err
	}
	conversation.LastSeq = m.Seq
	if !persistConversation {
		return m, nil
	}
	return m, s.save(ctx, tx, *conversation, conversation.Revision, row.Authority)
}

func (s *ConversationStore) interruptGeneratedMessages(ctx context.Context, tx *sql.Tx, row *conversationRunRow) error {
	predicate := query.And(conversationItemScope(row.Authority, row.Run.ConversationID, conversationItemMessage), query.Equal("run_id", row.Run.ID))
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns(conversationMessageRecordColumns...).Where(predicate).Build()
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	var messages []agentsdk.ConversationMessage
	for rows.Next() {
		record, scanErr := scanConversationMessageRecord(rows)
		if scanErr != nil {
			return errorsJoinClose(scanErr, rows)
		}
		message := record.message
		if message.Generation != nil && message.Generation.Status == "generating" {
			messages = append(messages, message)
		}
	}
	err = errorsJoinClose(rows.Err(), rows)
	if err != nil {
		return err
	}
	for _, message := range messages {
		generation := *message.Generation
		generation.Status = "interrupted"
		if _, err = s.generatedMessage(ctx, tx, row, generation, message.Content); err != nil {
			return err
		}
	}
	return nil
}

// This runs in the same transaction as the durable event. A refresh, failed
// request, tool invocation or later generation cannot remove already seen text.
func (s *ConversationStore) recordGeneratedMessageEvent(ctx context.Context, tx *sql.Tx, row *conversationRunRow, kind string, data map[string]any) error {
	var event struct {
		Step         int  `json:"step"`
		ModelAttempt int  `json:"model_attempt"`
		ModelResume  bool `json:"model_resume"`
	}
	payload, err := marshalDurableJSON(data)
	if err != nil {
		return fmt.Errorf("encode generated message event: %w", err)
	}
	if err := unmarshalDurableJSON(payload, &event); err != nil {
		return err
	}
	var generation agentsdk.ConversationMessageGeneration
	var content string
	switch kind {
	case "step.text.delta", "step.completed":
		step := conversationRunStep(&row.Run, event.Step)
		if step == nil || strings.TrimSpace(step.Text) == "" {
			return nil
		}
		generation, content = conversationMessageGeneration(*row, event.Step), step.Text
		if kind == "step.completed" {
			generation.Status = "completed"
		}
	case "message.delta":
		if len(row.Run.Steps) != 0 {
			last := row.Run.Steps[len(row.Run.Steps)-1]
			if strings.HasPrefix(last.Text, row.Run.DraftText) {
				return nil // this draft is already retained by the final step message
			}
		}
		generation, content = conversationMessageGeneration(*row, conversationResultMessageStep(row.Run, row.Run.DraftText)), row.Run.DraftText
	case "model.generation.failed":
		if event.Step < -1 {
			return nil // internal plans and summaries are not public responses
		}
		generation = conversationMessageGeneration(*row, event.Step)
		generation.ModelAttempt, generation.Status = event.ModelAttempt, "interrupted"
	case "run.started":
		if event.ModelResume {
			return nil
		}
		return s.interruptGeneratedMessages(ctx, tx, row)
	case "run.failed", "run.cancelled":
		return s.interruptGeneratedMessages(ctx, tx, row)
	default:
		return nil
	}
	m, err := s.generatedMessage(ctx, tx, row, generation, content)
	if err != nil || m.ID == "" {
		return err
	}
	data["message_id"], data["message_seq"], data["model_attempt"] = m.ID, m.Seq, generation.ModelAttempt
	data["message_status"] = generation.Status
	if generation.Step >= 0 {
		step := conversationRunStep(&row.Run, generation.Step)
		step.MessageID, step.MessageSeq = m.ID, m.Seq
	} else {
		row.Run.DraftMessageID, row.Run.DraftMessageSeq = m.ID, m.Seq
	}
	return nil
}
