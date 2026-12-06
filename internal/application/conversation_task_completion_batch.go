package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationTaskCompletionBatch struct {
	reader dataaccess.ConversationTaskCompletionBatchReader
}

func newConversationTaskCompletionBatch(reader dataaccess.ConversationTaskCompletionBatchReader) *conversationTaskCompletionBatch {
	return &conversationTaskCompletionBatch{reader: reader}
}

func (batch *conversationTaskCompletionBatch) Load(ctx context.Context, queries []dataaccess.ConversationTaskCompletionQuery) ([]agentsdk.ConversationTaskCompletionRecord, error) {
	if len(queries) == 0 {
		return []agentsdk.ConversationTaskCompletionRecord{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, conversationFailure("unavailable", "task_completion_unavailable")
	}
	results, err := batch.reader.ConversationTaskCompletions(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task completion batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation Task completion batch returned %d results for %d queries", len(results), len(queries))
	}
	completions := make([]agentsdk.ConversationTaskCompletionRecord, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation Task completion batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation Task completion at index %d: %w", index, result.Err)
		}
		if result.Completion.Revision != queries[index].Revision {
			return nil, fmt.Errorf("Conversation Task completion batch changed revision identity at index %d", index)
		}
		completions[index] = result.Completion
	}
	return completions, nil
}
