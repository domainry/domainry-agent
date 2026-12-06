package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// conversationArtifactRecordBatch is the Application collection boundary for
// immutable Artifact revisions. It verifies cardinality, order and identity;
// the persistence adapter owns the single backend query.
type conversationArtifactRecordBatch struct {
	reader    dataaccess.ConversationArtifactRecordBatchReader
	authority agentsdk.ConversationAuthority
}

func newConversationArtifactRecordBatch(reader dataaccess.ConversationArtifactRecordBatchReader, authority agentsdk.ConversationAuthority) *conversationArtifactRecordBatch {
	return &conversationArtifactRecordBatch{reader: reader, authority: authority}
}

func (batch *conversationArtifactRecordBatch) Load(ctx context.Context, queries []dataaccess.ConversationArtifactRecordQuery) ([]persistence.ConversationArtifactRecord, error) {
	if len(queries) == 0 {
		return []persistence.ConversationArtifactRecord{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, fmt.Errorf("conversation Artifact record batch reader is unavailable")
	}
	results, err := batch.reader.ConversationArtifactRecords(ctx, queries, batch.authority)
	if err != nil {
		return nil, fmt.Errorf("read conversation Artifact record batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("conversation Artifact record batch returned %d results for %d queries", len(results), len(queries))
	}
	records := make([]persistence.ConversationArtifactRecord, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("conversation Artifact record batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read conversation Artifact record at index %d: %w", index, result.Err)
		}
		if result.Record.Artifact.ID != queries[index].ArtifactID || result.Record.Artifact.Version != queries[index].Version {
			return nil, fmt.Errorf("conversation Artifact record batch changed record identity at index %d", index)
		}
		records[index] = result.Record
	}
	return records, nil
}
