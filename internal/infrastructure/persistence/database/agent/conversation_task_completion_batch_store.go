package agent

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationTaskCompletionBatchLimit = 256

type conversationTaskCompletionBatchKey struct {
	ownerKey string
	taskID   string
	revision int64
}

func (s *ConversationStore) ConversationTaskCompletions(ctx context.Context, requests []dataaccess.ConversationTaskCompletionQuery) ([]dataaccess.ConversationTaskCompletionResult, error) {
	if len(requests) > conversationTaskCompletionBatchLimit {
		return nil, conversationError("bad_request", "task_completion_query_limit_exceeded")
	}
	results := make([]dataaccess.ConversationTaskCompletionResult, len(requests))
	keys := make([]conversationTaskCompletionBatchKey, len(requests))
	valid := make([]bool, len(requests))
	seen := make(map[conversationTaskCompletionBatchKey]bool, len(requests))
	predicates := make([]query.Predicate, 0, len(requests))
	for index, request := range requests {
		results[index].Query = request
		if err := conversationAuthority(request.Authority); err != nil {
			results[index].Err = err
			continue
		}
		if !personalMemoryKey(request.TaskID) || request.Revision < 1 {
			results[index].Err = conversationError("bad_request", "task_completion_query_invalid")
			continue
		}
		key := conversationTaskCompletionBatchKey{ownerKey: conversationOwner(request.Authority), taskID: request.TaskID, revision: request.Revision}
		keys[index], valid[index] = key, true
		if seen[key] {
			continue
		}
		seen[key] = true
		predicates = append(predicates, query.And(
			query.Equal("owner_key", key.ownerKey),
			query.Equal("subject_id", key.taskID),
			query.Equal("seq", key.revision),
		))
	}
	if len(predicates) == 0 {
		return results, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Columns("owner_key", "subject_id", "seq", "payload_json").
		Where(query.And(query.Equal("item_kind", conversationItemCompletion), query.Or(predicates...))).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Task completion batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task completion batch: %w", err)
	}
	completions := make(map[conversationTaskCompletionBatchKey]dataaccess.ConversationTaskCompletionResult, len(seen))
	for rows.Next() {
		var key conversationTaskCompletionBatchKey
		var raw []byte
		if err = rows.Scan(&key.ownerKey, &key.taskID, &key.revision, &raw); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation Task completion batch: %w", err), rows)
		}
		if !seen[key] {
			return nil, errorsJoinClose(conversationError("conflict", "task_completion_projection_drift"), rows)
		}
		if _, duplicate := completions[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "task_completion_projection_drift"), rows)
		}
		var stored storedConversationTaskCompletion
		if err = unmarshalDurableJSON(raw, &stored); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("decode Conversation Task completion batch: %w", err), rows)
		}
		if stored.Task.ID != key.taskID || stored.Completion.Revision != key.revision || !validStoredTaskCompletion(stored.Completion) {
			return nil, errorsJoinClose(conversationError("conflict", "task_completion_projection_drift"), rows)
		}
		completions[key] = dataaccess.ConversationTaskCompletionResult{Completion: stored.Completion}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Task completion batch: %w", err)
	}
	for index := range requests {
		if !valid[index] {
			continue
		}
		loaded, found := completions[keys[index]]
		if !found {
			results[index].Err = conversationError("not_found", "task_completion_not_found")
			continue
		}
		results[index].Completion = loaded.Completion
	}
	return results, nil
}

var _ dataaccess.ConversationTaskCompletionBatchReader = (*ConversationStore)(nil)
