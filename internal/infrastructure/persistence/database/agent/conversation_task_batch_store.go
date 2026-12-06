package agent

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationTaskBatchLimit = 256

type conversationTaskBatchKey struct {
	ownerKey string
	taskID   string
}

func (s *ConversationStore) ConversationTaskBatch(ctx context.Context, requests []dataaccess.ConversationTaskQuery) ([]dataaccess.ConversationTaskResult, error) {
	if len(requests) > conversationTaskBatchLimit {
		return nil, conversationError("bad_request", "task_query_limit_exceeded")
	}
	results := make([]dataaccess.ConversationTaskResult, len(requests))
	keys := make([]conversationTaskBatchKey, len(requests))
	valid := make([]bool, len(requests))
	seen := make(map[conversationTaskBatchKey]bool, len(requests))
	predicates := make([]query.Predicate, 0, len(requests))
	for index, request := range requests {
		results[index].Query = request
		if err := conversationAuthority(request.Authority); err != nil {
			results[index].Err = err
			continue
		}
		if !personalMemoryKey(request.TaskID) {
			results[index].Err = conversationError("bad_request", "task_id_invalid")
			continue
		}
		key := conversationTaskBatchKey{ownerKey: conversationOwner(request.Authority), taskID: request.TaskID}
		keys[index], valid[index] = key, true
		if seen[key] {
			continue
		}
		seen[key] = true
		predicates = append(predicates, conversationTaskPredicate(key.ownerKey, key.taskID))
	}
	if len(predicates) == 0 {
		return results, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
		Columns(conversationTaskColumns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Task batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task batch: %w", err)
	}
	tasks := make(map[conversationTaskBatchKey]dataaccess.ConversationTaskResult, len(seen))
	for rows.Next() {
		owner, row, scanErr := scanConversationTaskWithOwner(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation Task batch: %w", scanErr), rows)
		}
		key := conversationTaskBatchKey{ownerKey: owner, taskID: row.task.ID}
		if !seen[key] {
			return nil, errorsJoinClose(conversationError("conflict", "task_projection_invalid"), rows)
		}
		if _, duplicate := tasks[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "task_projection_invalid"), rows)
		}
		tasks[key] = dataaccess.ConversationTaskResult{Task: row.task}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Task batch: %w", err)
	}
	for index := range requests {
		if !valid[index] {
			continue
		}
		loaded, found := tasks[keys[index]]
		if !found {
			results[index].Err = conversationError("not_found", "task_not_found")
			continue
		}
		results[index].Task = loaded.Task
	}
	return results, nil
}

var _ dataaccess.ConversationTaskBatchReader = (*ConversationStore)(nil)
