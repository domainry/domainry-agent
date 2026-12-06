package application

import (
	"context"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationRecordBatch struct {
	reader dataaccess.ConversationRecordBatchReader
}

func newConversationRecordBatch(reader dataaccess.ConversationRecordBatchReader) *conversationRecordBatch {
	return &conversationRecordBatch{reader: reader}
}

func (batch *conversationRecordBatch) Load(ctx context.Context, queries []dataaccess.ConversationRecordQuery) ([]sdk.Conversation, error) {
	if len(queries) == 0 {
		return []sdk.Conversation{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, conversationFailure("unavailable", "conversation_read_unavailable")
	}
	results, err := batch.reader.ConversationRecords(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation record batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation record batch returned %d results for %d queries", len(results), len(queries))
	}
	records := make([]sdk.Conversation, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation record batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation record at index %d: %w", index, result.Err)
		}
		if result.Conversation.ID != queries[index].ConversationID {
			return nil, fmt.Errorf("Conversation record batch changed Conversation identity at index %d", index)
		}
		records[index] = result.Conversation
	}
	return records, nil
}
