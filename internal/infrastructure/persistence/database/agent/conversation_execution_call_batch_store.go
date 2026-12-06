package agent

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationExecutionCallBatchLimit = 256

type conversationExecutionCallBatchKey struct {
	ownerKey       string
	conversationID string
	runID          string
	step           int
	callID         string
}

func conversationExecutionCallKey(value dataaccess.ConversationExecutionCallQuery) (conversationExecutionCallBatchKey, error) {
	if err := conversationAuthority(value.Authority); err != nil {
		return conversationExecutionCallBatchKey{}, err
	}
	if !personalMemoryKey(value.ConversationID) || !personalMemoryKey(value.RunID) || value.Step < 0 || value.Step >= 256 || !executionText(value.CallID, 256, true) {
		return conversationExecutionCallBatchKey{}, conversationError("bad_request", "execution_reference_invalid")
	}
	return conversationExecutionCallBatchKey{
		ownerKey: conversationOwner(value.Authority), conversationID: value.ConversationID,
		runID: value.RunID, step: value.Step, callID: value.CallID,
	}, nil
}

func (s *ConversationStore) ConversationExecutionCalls(ctx context.Context, requests []dataaccess.ConversationExecutionCallQuery) ([]dataaccess.ConversationExecutionCallResult, error) {
	if len(requests) > conversationExecutionCallBatchLimit {
		return nil, conversationError("bad_request", "execution_reference_limit_exceeded")
	}
	results := make([]dataaccess.ConversationExecutionCallResult, len(requests))
	keys := make([]conversationExecutionCallBatchKey, len(requests))
	valid := make([]bool, len(requests))
	predicates := make([]query.Predicate, 0, len(requests))
	seen := make(map[conversationExecutionCallBatchKey]bool, len(requests))
	for index, request := range requests {
		results[index].Query = request
		key, err := conversationExecutionCallKey(request)
		if err != nil {
			results[index].Err = err
			continue
		}
		keys[index], valid[index] = key, true
		if seen[key] {
			continue
		}
		seen[key] = true
		predicates = append(predicates, query.And(
			conversationScope(request.Authority, request.ConversationID),
			query.Equal("run_id", request.RunID),
			query.Equal("step_no", request.Step),
			query.Equal("call_key", conversationStringHash(request.CallID)),
			query.Equal("call_id", request.CallID),
		))
	}
	if len(predicates) == 0 {
		return results, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).
		Columns(conversationToolRecordColumns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation execution call batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation execution call batch: %w", err)
	}
	records := make(map[conversationExecutionCallBatchKey]dataaccess.ConversationExecutionCallResult, len(seen))
	for rows.Next() {
		physical, record, scanErr := scanConversationToolRecordWithPhysical(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation execution call batch: %w", scanErr), rows)
		}
		key := conversationExecutionCallBatchKey{ownerKey: physical.ownerKey, conversationID: physical.conversationID, runID: physical.runID, step: physical.step, callID: physical.callID}
		if !seen[key] {
			return nil, errorsJoinClose(conversationError("conflict", "tool_projection_invalid"), rows)
		}
		if _, duplicate := records[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "tool_projection_invalid"), rows)
		}
		records[key] = dataaccess.ConversationExecutionCallResult{Record: record}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation execution call batch: %w", err)
	}
	for index := range requests {
		if !valid[index] {
			continue
		}
		loaded, found := records[keys[index]]
		if !found {
			results[index].Err = conversationError("not_found", "tool_call_not_found")
			continue
		}
		results[index].Record = loaded.Record
	}
	return results, nil
}

var _ dataaccess.ConversationExecutionCallBatchReader = (*ConversationStore)(nil)
