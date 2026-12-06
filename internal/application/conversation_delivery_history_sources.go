package application

import (
	"context"
	"time"
	"unicode/utf8"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func historyResultReadDefinition(key string) (sdk.ConversationToolDefinition, bool) {
	switch key {
	case "history_search", "history_read", "execution_read", "tool_result_read":
		for _, definition := range agentPersonalConversationTools() {
			if definition.Key == key {
				return definition, true
			}
		}
	}
	return sdk.ConversationToolDefinition{}, false
}

func (audit *conversationSourceAudit) deliveryHistoryToolResult(ctx context.Context, owner sdk.ConversationRunReference, record persistence.ConversationToolExecution) (bool, []sdk.ConversationRunReference, error) {
	definition, known := historyResultReadDefinition(record.Call.Name)
	if !known {
		return false, nil, nil
	}
	handled, err := audit.attestDeliveryPersonalRecord(ctx, owner, record, definition)
	if !handled || err != nil {
		return handled, nil, err
	}
	ctx, cancel := audit.s.sourceAccessContext(ctx)
	defer cancel()
	var roots []sdk.ConversationRunReference
	if definition.Key == "history_search" || definition.Key == "history_read" {
		roots, err = audit.readDeliveredHistory(ctx, owner, record)
	} else {
		roots, err = audit.readDeliveredExecution(ctx, owner, record)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return true, nil, err
	}
	// Retain the wrapper's original ledger and current read policy when its
	// output later becomes a source, including empty historical pages.
	roots = mergeConversationSources(roots, []sdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}})
	return true, roots, nil
}

type deliveredHistorySlice struct {
	ConversationID string    `json:"conversation_id"`
	MessageID      string    `json:"message_id"`
	RunID          string    `json:"run_id"`
	Seq            int64     `json:"seq"`
	Role           string    `json:"role"`
	Content        string    `json:"content"`
	Offset         int       `json:"offset"`
	NextOffset     int       `json:"next_offset"`
	Complete       bool      `json:"complete"`
	CreatedAt      time.Time `json:"created_at"`
}

func (audit *conversationSourceAudit) readDeliveredHistory(ctx context.Context, owner sdk.ConversationRunReference, record persistence.ConversationToolExecution) ([]sdk.ConversationRunReference, error) {
	ctx, audit = audit.rawExecutionSourceAudit(ctx)
	batch := newConversationDeliveredHistoryBatch(audit, owner)
	if record.Call.Name == "history_search" {
		var args sdk.ConversationHistorySearch
		var page sdk.ConversationHistorySearchResult
		if decodePersonalReceipt([]byte(record.Call.Arguments), &args) != nil || decodePersonalReceipt(record.Result.Content, &page) != nil || len(page.Items) > 20 || args.Limit > 0 && len(page.Items) > args.Limit {
			return nil, invalidPersonalReceipt()
		}
		seen := map[string]bool{}
		references := make([]conversationHistoryReference, len(page.Items))
		for index, hit := range page.Items {
			key := mustConversationDigest([]string{hit.ConversationID, hit.MessageID})
			if seen[key] || args.ConversationID != "" && args.ConversationID != hit.ConversationID {
				return nil, invalidPersonalReceipt()
			}
			seen[key] = true
			references[index] = conversationHistoryReference{conversationID: hit.ConversationID, messageID: hit.MessageID}
		}
		var scopeConversationIDs []string
		if args.ConversationID != "" {
			scopeConversationIDs = []string{args.ConversationID}
		}
		messages, roots, err := batch.Load(ctx, references, scopeConversationIDs)
		if err != nil {
			return nil, err
		}
		for index, hit := range page.Items {
			m := messages[index]
			if hit.Seq != m.Seq || hit.Role != m.Role || hit.RunID != "" && hit.RunID != m.RunID || !hit.CreatedAt.Equal(m.CreatedAt) || hit.Excerpt != truncateUTF8(m.Content, 256) {
				return nil, conversationFailure("conflict", "source_snapshot_changed")
			}
		}
		// Newer messages and pagination changes do not replace the saved page.
		return roots, nil
	}
	var args struct {
		ConversationID string `json:"conversation_id"`
		MessageID      string `json:"message_id"`
		Offset         int    `json:"offset"`
		MaxBytes       int    `json:"max_bytes"`
	}
	var saved deliveredHistorySlice
	if decodePersonalReceipt([]byte(record.Call.Arguments), &args) != nil || decodePersonalReceipt(record.Result.Content, &saved) != nil || saved.ConversationID != args.ConversationID || saved.MessageID != args.MessageID || saved.Offset != args.Offset {
		return nil, invalidPersonalReceipt()
	}
	messages, roots, err := batch.Load(ctx, []conversationHistoryReference{{conversationID: args.ConversationID, messageID: args.MessageID}}, nil)
	if err != nil {
		return nil, err
	}
	m := messages[0]
	if args.MaxBytes == 0 {
		args.MaxBytes = 4096
	}
	if args.Offset < 0 || args.Offset > len(m.Content) || args.Offset < len(m.Content) && !utf8.RuneStart(m.Content[args.Offset]) {
		return nil, invalidPersonalReceipt()
	}
	end := min(len(m.Content), args.Offset+args.MaxBytes)
	for end < len(m.Content) && !utf8.RuneStart(m.Content[end]) {
		end--
	}
	if saved.RunID != m.RunID || saved.Seq != m.Seq || saved.Role != m.Role || !saved.CreatedAt.Equal(m.CreatedAt) || saved.Content != m.Content[args.Offset:end] || saved.NextOffset != end || saved.Complete != (end == len(m.Content)) {
		return nil, conversationFailure("conflict", "source_snapshot_changed")
	}
	return roots, nil
}
