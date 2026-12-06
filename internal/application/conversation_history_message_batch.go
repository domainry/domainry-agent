package application

import (
	"context"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationHistoryMessageBatch struct {
	reader dataaccess.ConversationHistoryMessageBatchReader
}

func newConversationHistoryMessageBatch(reader dataaccess.ConversationHistoryMessageBatchReader) *conversationHistoryMessageBatch {
	return &conversationHistoryMessageBatch{reader: reader}
}

func (batch *conversationHistoryMessageBatch) Load(ctx context.Context, queries []dataaccess.ConversationHistoryMessageQuery) ([]sdk.ConversationMessage, error) {
	if len(queries) == 0 {
		return []sdk.ConversationMessage{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, conversationFailure("unavailable", "task_result_unavailable")
	}
	results, err := batch.reader.ConversationHistoryMessages(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation History message batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation History message batch returned %d results for %d queries", len(results), len(queries))
	}
	messages := make([]sdk.ConversationMessage, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation History message batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation History message at index %d: %w", index, result.Err)
		}
		if result.Message.ConversationID != queries[index].ConversationID || result.Message.ID != queries[index].MessageID {
			return nil, fmt.Errorf("Conversation History message batch changed Message identity at index %d", index)
		}
		messages[index] = result.Message
	}
	return messages, nil
}
