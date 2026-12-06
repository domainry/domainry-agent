package application

import (
	"context"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationTaskBatch struct {
	reader dataaccess.ConversationTaskBatchReader
}

func newConversationTaskBatch(reader dataaccess.ConversationTaskBatchReader) *conversationTaskBatch {
	return &conversationTaskBatch{reader: reader}
}

func (batch *conversationTaskBatch) Load(ctx context.Context, queries []dataaccess.ConversationTaskQuery) ([]sdk.ConversationTask, error) {
	if len(queries) == 0 {
		return []sdk.ConversationTask{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, conversationFailure("unavailable", "tasks_unavailable")
	}
	results, err := batch.reader.ConversationTaskBatch(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation Task batch returned %d results for %d queries", len(results), len(queries))
	}
	tasks := make([]sdk.ConversationTask, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation Task batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation Task at index %d: %w", index, result.Err)
		}
		if result.Task.ID != queries[index].TaskID {
			return nil, fmt.Errorf("Conversation Task batch changed Task identity at index %d", index)
		}
		tasks[index] = result.Task
	}
	return tasks, nil
}
