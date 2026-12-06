package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// conversationRunSnapshotBatch is the application collection boundary for
// immutable Run snapshots. The data-access implementation performs one
// backend batch; this object verifies result cardinality, order and identity
// before callers project their own views in memory.
type conversationRunSnapshotBatch struct {
	reader    dataaccess.ConversationSourceSnapshotBatchReader
	authority agentsdk.ConversationAuthority
}

func newConversationRunSnapshotBatch(reader dataaccess.ConversationSourceSnapshotBatchReader, authority agentsdk.ConversationAuthority) *conversationRunSnapshotBatch {
	return &conversationRunSnapshotBatch{reader: reader, authority: authority}
}

func (batch *conversationRunSnapshotBatch) Load(ctx context.Context, references []agentsdk.ConversationRunReference) ([]agentpersistence.ConversationSourceSnapshot, error) {
	if len(references) == 0 {
		return []agentpersistence.ConversationSourceSnapshot{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, fmt.Errorf("Conversation Run snapshot batch reader is unavailable")
	}
	queries := make([]dataaccess.ConversationSourceSnapshotQuery, len(references))
	for index, reference := range references {
		queries[index] = dataaccess.ConversationSourceSnapshotQuery{Reference: reference, Authority: batch.authority}
	}
	results, err := batch.reader.ConversationSourceSnapshots(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Run snapshot batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation Run snapshot batch returned %d results for %d queries", len(results), len(queries))
	}
	snapshots := make([]agentpersistence.ConversationSourceSnapshot, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation Run snapshot batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation Run snapshot at index %d: %w", index, result.Err)
		}
		if result.Snapshot.Run.ID != references[index].RunID || result.Snapshot.Run.ConversationID != references[index].ConversationID {
			return nil, fmt.Errorf("Conversation Run snapshot batch changed Run identity at index %d", index)
		}
		snapshots[index] = result.Snapshot
	}
	return snapshots, nil
}
