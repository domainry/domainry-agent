package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// conversationMessageCitationBatch projects citations for one saved-message
// page from one collection read. The source snapshot reader owns the backend
// batch; this object only preserves message/result identity in memory.
type conversationMessageCitationBatch struct {
	reader    dataaccess.ConversationSourceSnapshotBatchReader
	authority agentsdk.ConversationAuthority
}

func newConversationMessageCitationBatch(reader dataaccess.ConversationSourceSnapshotBatchReader, authority agentsdk.ConversationAuthority) *conversationMessageCitationBatch {
	return &conversationMessageCitationBatch{reader: reader, authority: authority}
}

func (batch *conversationMessageCitationBatch) Project(ctx context.Context, messages []agentsdk.ConversationMessage) ([]agentsdk.ConversationMessage, error) {
	out := append([]agentsdk.ConversationMessage(nil), messages...)
	queries := make([]dataaccess.ConversationSourceSnapshotQuery, 0, len(out))
	positions := make([]int, 0, len(out))
	for index := range out {
		message := &out[index]
		message.Citations = nil
		if message.Role != "assistant" || message.ConversationID == "" || message.RunID == "" {
			continue
		}
		queries = append(queries, dataaccess.ConversationSourceSnapshotQuery{
			Reference: agentsdk.ConversationRunReference{ConversationID: message.ConversationID, RunID: message.RunID},
			Authority: batch.authority,
		})
		positions = append(positions, index)
	}
	if len(queries) == 0 {
		return out, nil
	}
	if batch.reader == nil {
		return nil, fmt.Errorf("Conversation message citation batch reader is unavailable")
	}
	results, err := batch.reader.ConversationSourceSnapshots(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation message citation batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation message citation batch returned %d results for %d queries", len(results), len(queries))
	}
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation message citation batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation message citation at index %d: %w", index, result.Err)
		}
		message := &out[positions[index]]
		if result.Snapshot.Run.ID != message.RunID || result.Snapshot.Run.ConversationID != message.ConversationID {
			return nil, fmt.Errorf("Conversation message citation batch changed Run identity at index %d", index)
		}
		message.Citations = conversationCitations(result.Snapshot.Run, message.Content)
	}
	return out, nil
}
