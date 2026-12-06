package application

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

const conversationSourceSnapshotQueryBatchChunk = 256

type conversationSourceSnapshotQueryBatch struct {
	reader dataaccess.ConversationSourceSnapshotBatchReader
}

func newConversationSourceSnapshotQueryBatch(reader dataaccess.ConversationSourceSnapshotBatchReader) *conversationSourceSnapshotQueryBatch {
	return &conversationSourceSnapshotQueryBatch{reader: reader}
}

func (batch *conversationSourceSnapshotQueryBatch) Load(ctx context.Context, queries []dataaccess.ConversationSourceSnapshotQuery) ([]persistence.ConversationSourceSnapshot, error) {
	if len(queries) == 0 {
		return []persistence.ConversationSourceSnapshot{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, conversationFailure("unavailable", "source_read_unavailable")
	}
	snapshots := make([]persistence.ConversationSourceSnapshot, len(queries))
	for start := 0; start < len(queries); start += conversationSourceSnapshotQueryBatchChunk {
		end := min(start+conversationSourceSnapshotQueryBatchChunk, len(queries))
		results, err := batch.reader.ConversationSourceSnapshots(ctx, queries[start:end])
		if err != nil {
			return nil, fmt.Errorf("read Conversation source snapshot batch starting at index %d: %w", start, err)
		}
		if len(results) != end-start {
			return nil, fmt.Errorf("Conversation source snapshot batch returned %d results for %d queries", len(results), end-start)
		}
		for index, result := range results {
			queryIndex := start + index
			if result.Query != queries[queryIndex] {
				return nil, fmt.Errorf("Conversation source snapshot batch changed query identity at index %d", queryIndex)
			}
			if result.Err != nil {
				return nil, fmt.Errorf("read Conversation source snapshot at index %d: %w", queryIndex, result.Err)
			}
			if result.Snapshot.Run.ID != result.Query.Reference.RunID || result.Snapshot.Run.ConversationID != result.Query.Reference.ConversationID {
				return nil, fmt.Errorf("Conversation source snapshot batch changed Run identity at index %d", queryIndex)
			}
			snapshots[queryIndex] = result.Snapshot
		}
	}
	return snapshots, nil
}
