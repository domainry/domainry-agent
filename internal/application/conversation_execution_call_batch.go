package application

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationExecutionCallBatch struct {
	reader dataaccess.ConversationExecutionCallBatchReader
}

func newConversationExecutionCallBatch(reader dataaccess.ConversationExecutionCallBatchReader) *conversationExecutionCallBatch {
	return &conversationExecutionCallBatch{reader: reader}
}

func (batch *conversationExecutionCallBatch) Load(ctx context.Context, queries []dataaccess.ConversationExecutionCallQuery) ([]persistence.ConversationToolExecution, error) {
	if len(queries) == 0 {
		return []persistence.ConversationToolExecution{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, conversationFailure("unavailable", "execution_read_unavailable")
	}
	results, err := batch.reader.ConversationExecutionCalls(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation execution call batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation execution call batch returned %d results for %d queries", len(results), len(queries))
	}
	records := make([]persistence.ConversationToolExecution, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation execution call batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation execution call at index %d: %w", index, result.Err)
		}
		if result.Record.Step != queries[index].Step || result.Record.Call.ID != queries[index].CallID {
			return nil, fmt.Errorf("Conversation execution call batch changed record identity at index %d", index)
		}
		records[index] = result.Record
	}
	return records, nil
}
