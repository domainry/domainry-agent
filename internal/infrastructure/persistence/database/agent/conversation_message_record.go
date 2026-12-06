package agent

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

var conversationMessageRecordColumns = []string{
	"id", "conversation_id", "reference_id", "run_id", "seq", "message_role", "message_has_content", "created_at", "search_text", "payload_json",
}

type conversationMessageRecord struct {
	physicalID     int64
	conversationID string
	messageID      string
	runID          string
	sequence       int64
	role           string
	hasContent     bool
	createdAt      int64
	searchText     sql.NullString
	payload        []byte
	message        agentsdk.ConversationMessage
}

type conversationMessagePayload struct {
	Generation       *agentsdk.ConversationMessageGeneration `json:"generation,omitempty"`
	PeerEvent        *agentsdk.ConversationPeerEvent         `json:"peer_event,omitempty"`
	InteractionID    string                                  `json:"interaction_id,omitempty"`
	Content          string                                  `json:"content"`
	ContentBlocks    []agentsdk.ConversationContentBlock     `json:"content_blocks,omitempty"`
	References       []agentsdk.ConversationReference        `json:"references,omitempty"`
	BackgroundTaskID string                                  `json:"background_task_id,omitempty"`
}

func conversationMessagePayloadOf(message agentsdk.ConversationMessage) conversationMessagePayload {
	return conversationMessagePayload{
		Generation: message.Generation, PeerEvent: message.PeerEvent, InteractionID: message.InteractionID,
		Content: message.Content, ContentBlocks: message.ContentBlocks, References: message.References,
		BackgroundTaskID: message.BackgroundTaskID,
	}
}

func conversationMessagePayloadParam(message agentsdk.ConversationMessage) any {
	return conversationJSONParam(conversationMessagePayloadOf(message))
}

func (record *conversationMessageRecord) scanDestinations() []any {
	return []any{
		&record.physicalID, &record.conversationID, &record.messageID, &record.runID, &record.sequence,
		&record.role, &record.hasContent, &record.createdAt, &record.searchText, &record.payload,
	}
}

func (record *conversationMessageRecord) decode() error {
	var payload conversationMessagePayload
	if err := unmarshalDurableJSON(record.payload, &payload); err != nil {
		return fmt.Errorf("decode Conversation Message payload: %w", err)
	}
	record.message = agentsdk.ConversationMessage{
		Generation: payload.Generation, PeerEvent: payload.PeerEvent, InteractionID: payload.InteractionID,
		ID: record.messageID, ConversationID: record.conversationID, RunID: record.runID, Seq: record.sequence,
		Role: record.role, Content: payload.Content, ContentBlocks: payload.ContentBlocks, References: payload.References,
		BackgroundTaskID: payload.BackgroundTaskID, CreatedAt: time.UnixMilli(record.createdAt).UTC(),
	}
	wantSearchText := conversationMessageSearchText(record.message)
	storedSearchText := ""
	if record.searchText.Valid {
		storedSearchText = record.searchText.String
	}
	if record.physicalID < 1 || record.conversationID == "" || record.messageID == "" || record.sequence < 1 || record.role == "" || record.createdAt < 1 ||
		record.hasContent != (strings.TrimSpace(record.message.Content) != "") || storedSearchText != wantSearchText {
		return fmt.Errorf("conversation_message_projection_drift: message %q", record.messageID)
	}
	return nil
}

func scanConversationMessageRecord(row interface{ Scan(...any) error }, leading ...any) (conversationMessageRecord, error) {
	var record conversationMessageRecord
	destinations := append(append([]any(nil), leading...), record.scanDestinations()...)
	if err := row.Scan(destinations...); err != nil {
		return conversationMessageRecord{}, err
	}
	if err := record.decode(); err != nil {
		return conversationMessageRecord{}, err
	}
	return record, nil
}
