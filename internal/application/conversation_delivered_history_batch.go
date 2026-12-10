package application

import (
	"context"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// conversationDeliveredHistoryBatch verifies one saved History page through
// collection ports. Storage I/O is complete before per-message identity and
// source-graph checks, so a page never degenerates into Conversation/Message
// N+1 reads.
type conversationDeliveredHistoryBatch struct {
	audit *conversationSourceAudit
	owner sdk.ConversationRunReference
}

func newConversationDeliveredHistoryBatch(audit *conversationSourceAudit, owner sdk.ConversationRunReference) *conversationDeliveredHistoryBatch {
	return &conversationDeliveredHistoryBatch{audit: audit, owner: owner}
}

func (audit *conversationSourceAudit) authorizeDeliveredExecutionData(ctx context.Context, conversationID string) error {
	return audit.authorizeDeliveredExecutionDataBatch(ctx, []string{conversationID})
}

func (audit *conversationSourceAudit) authorizeDeliveredExecutionDataBatch(ctx context.Context, conversationIDs []string) error {
	queries := make([]dataaccess.ConversationRecordQuery, 0, len(conversationIDs))
	seen := make(map[string]bool, len(conversationIDs))
	for _, conversationID := range conversationIDs {
		if seen[conversationID] {
			continue
		}
		seen[conversationID] = true
		queries = append(queries, dataaccess.ConversationRecordQuery{ConversationID: conversationID, Authority: audit.a})
	}
	conversations, err := newConversationRecordBatch(audit.state.repositoryCapabilities().core.conversations).Load(ctx, queries)
	if err != nil {
		return fmt.Errorf("authorize delivered execution conversations: %w", err)
	}
	for index, conversation := range conversations {
		// This is raw historical data, even when it refers to the same
		// delegation. The provenance-only delivery exception does not authorize
		// its content.
		if err = audit.s.authorizeCollaborationConversationRecord(ctx, conversation, "execution_read", audit.a); err != nil {
			return fmt.Errorf("authorize delivered execution conversation at index %d: %w", index, err)
		}
	}
	return nil
}

func (batch *conversationDeliveredHistoryBatch) Load(ctx context.Context, references []conversationHistoryReference, scopeConversationIDs []string) ([]sdk.ConversationMessage, []sdk.ConversationRunReference, error) {
	if len(references) == 0 && len(scopeConversationIDs) == 0 {
		return []sdk.ConversationMessage{}, nil, nil
	}
	if batch == nil || batch.audit == nil || batch.audit.s == nil {
		return nil, nil, conversationFailure("unavailable", "source_read_unavailable")
	}
	audit := batch.audit
	conversationIDs := make([]string, 0, len(references)+len(scopeConversationIDs))
	seenConversations := make(map[string]bool, len(references)+len(scopeConversationIDs))
	messageQueries := make([]dataaccess.ConversationHistoryMessageQuery, len(references))
	for _, conversationID := range scopeConversationIDs {
		if !seenConversations[conversationID] {
			seenConversations[conversationID] = true
			conversationIDs = append(conversationIDs, conversationID)
		}
	}
	for index, reference := range references {
		if !seenConversations[reference.conversationID] {
			seenConversations[reference.conversationID] = true
			conversationIDs = append(conversationIDs, reference.conversationID)
		}
		messageQueries[index] = dataaccess.ConversationHistoryMessageQuery{ConversationID: reference.conversationID, MessageID: reference.messageID, Authority: audit.a}
	}
	if err := audit.authorizeDeliveredExecutionDataBatch(ctx, conversationIDs); err != nil {
		return nil, nil, err
	}
	messages, err := newConversationHistoryMessageBatch(audit.state.repositoryCapabilities().core.historyMessages).Load(ctx, messageQueries)
	if err != nil {
		return nil, nil, fmt.Errorf("read delivered History messages: %w", err)
	}
	runs := make([]sdk.ConversationRunReference, 0, len(messages))
	for index, message := range messages {
		reference := references[index]
		if message.ID != reference.messageID || message.ConversationID != reference.conversationID || message.Role != "user" && message.Role != "assistant" {
			return nil, nil, invalidPersonalReceipt()
		}
		if message.Role != "assistant" {
			continue
		}
		if message.RunID == "" || message.ConversationID == batch.owner.ConversationID && message.RunID == batch.owner.RunID {
			return nil, nil, invalidPersonalReceipt()
		}
		runs = append(runs, sdk.ConversationRunReference{ConversationID: message.ConversationID, RunID: message.RunID})
	}
	runs = mergeConversationSources(runs)
	if err = audit.preloadGraph(ctx, runs); err != nil {
		return nil, nil, fmt.Errorf("preload delivered History source graph: %w", err)
	}
	var roots []sdk.ConversationRunReference
	for index, run := range runs {
		part, readErr := audit.run(ctx, run)
		if readErr != nil {
			return nil, nil, fmt.Errorf("authorize delivered History source at index %d: %w", index, readErr)
		}
		roots = mergeConversationSources(roots, part)
	}
	return messages, roots, nil
}
