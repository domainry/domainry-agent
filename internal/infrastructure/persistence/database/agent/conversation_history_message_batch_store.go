package agent

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationHistoryMessageBatchLimit = 256

type conversationHistoryMessageBatchKey struct {
	ownerKey       string
	conversationID string
	messageID      string
}

func (s *ConversationStore) ConversationHistoryMessages(ctx context.Context, requests []dataaccess.ConversationHistoryMessageQuery) ([]dataaccess.ConversationHistoryMessageResult, error) {
	if len(requests) > conversationHistoryMessageBatchLimit {
		return nil, conversationError("bad_request", "message_query_limit_exceeded")
	}
	results := make([]dataaccess.ConversationHistoryMessageResult, len(requests))
	keys := make([]conversationHistoryMessageBatchKey, len(requests))
	valid := make([]bool, len(requests))
	seen := make(map[conversationHistoryMessageBatchKey]bool, len(requests))
	predicates := make([]query.Predicate, 0, len(requests))
	for index, request := range requests {
		results[index].Query = request
		if err := conversationAuthority(request.Authority); err != nil {
			results[index].Err = err
			continue
		}
		if !personalMemoryKey(request.ConversationID) || !personalMemoryKey(request.MessageID) {
			results[index].Err = conversationError("bad_request", "message_reference_invalid")
			continue
		}
		key := conversationHistoryMessageBatchKey{ownerKey: conversationOwner(request.Authority), conversationID: request.ConversationID, messageID: request.MessageID}
		keys[index], valid[index] = key, true
		if seen[key] {
			continue
		}
		seen[key] = true
		predicates = append(predicates, query.And(
			conversationItemScope(request.Authority, request.ConversationID, conversationItemMessage),
			query.Equal("reference_id", request.MessageID),
		))
	}
	if len(predicates) == 0 {
		return results, nil
	}
	columns := append([]string{"owner_key"}, conversationMessageRecordColumns...)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Columns(columns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation History message batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation History message batch: %w", err)
	}
	messages := make(map[conversationHistoryMessageBatchKey]dataaccess.ConversationHistoryMessageResult, len(seen))
	for rows.Next() {
		var owner string
		record, scanErr := scanConversationMessageRecord(rows, &owner)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation History message batch: %w", scanErr), rows)
		}
		key := conversationHistoryMessageBatchKey{ownerKey: owner, conversationID: record.conversationID, messageID: record.messageID}
		if !seen[key] {
			return nil, errorsJoinClose(conversationError("conflict", "message_projection_drift"), rows)
		}
		if _, duplicate := messages[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "message_projection_drift"), rows)
		}
		messages[key] = dataaccess.ConversationHistoryMessageResult{Message: record.message}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation History message batch: %w", err)
	}
	for index := range requests {
		if !valid[index] {
			continue
		}
		loaded, found := messages[keys[index]]
		if !found {
			results[index].Err = conversationError("not_found", "message_not_found")
			continue
		}
		results[index].Message = loaded.Message
	}
	return results, nil
}

var _ dataaccess.ConversationHistoryMessageBatchReader = (*ConversationStore)(nil)
