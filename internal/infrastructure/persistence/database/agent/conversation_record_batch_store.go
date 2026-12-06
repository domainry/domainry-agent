package agent

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationRecordBatchLimit = 256

type conversationRecordBatchKey struct {
	ownerKey       string
	conversationID string
}

func (s *ConversationStore) ConversationRecords(ctx context.Context, requests []dataaccess.ConversationRecordQuery) ([]dataaccess.ConversationRecordResult, error) {
	if len(requests) > conversationRecordBatchLimit {
		return nil, conversationError("bad_request", "conversation_query_limit_exceeded")
	}
	results := make([]dataaccess.ConversationRecordResult, len(requests))
	keys := make([]conversationRecordBatchKey, len(requests))
	valid := make([]bool, len(requests))
	seen := make(map[conversationRecordBatchKey]bool, len(requests))
	predicates := make([]query.Predicate, 0, len(requests))
	for index, request := range requests {
		results[index].Query = request
		if err := conversationAuthority(request.Authority); err != nil {
			results[index].Err = err
			continue
		}
		if !personalMemoryKey(request.ConversationID) {
			results[index].Err = conversationError("bad_request", "conversation_id_invalid")
			continue
		}
		key := conversationRecordBatchKey{ownerKey: conversationOwner(request.Authority), conversationID: request.ConversationID}
		keys[index], valid[index] = key, true
		if seen[key] {
			continue
		}
		seen[key] = true
		predicates = append(predicates, conversationScope(request.Authority, request.ConversationID))
	}
	if len(predicates) == 0 {
		return results, nil
	}
	columns := append([]string{"owner_key"}, conversationProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_conversations").
		Columns(columns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation record batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation record batch: %w", err)
	}
	records := make(map[conversationRecordBatchKey]dataaccess.ConversationRecordResult, len(seen))
	for rows.Next() {
		var owner string
		conversation, _, scanErr := scanConversationProjection(rows, &owner)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation record batch: %w", scanErr), rows)
		}
		key := conversationRecordBatchKey{ownerKey: owner, conversationID: conversation.ID}
		if !seen[key] {
			return nil, errorsJoinClose(conversationError("conflict", "conversation_projection_drift"), rows)
		}
		if _, duplicate := records[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "conversation_projection_drift"), rows)
		}
		records[key] = dataaccess.ConversationRecordResult{Conversation: conversation}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation record batch: %w", err)
	}
	for index := range requests {
		if !valid[index] {
			continue
		}
		loaded, found := records[keys[index]]
		if !found {
			results[index].Err = conversationError("not_found", "not_found")
			continue
		}
		results[index].Conversation = loaded.Conversation
	}
	return results, nil
}

var _ dataaccess.ConversationRecordBatchReader = (*ConversationStore)(nil)
