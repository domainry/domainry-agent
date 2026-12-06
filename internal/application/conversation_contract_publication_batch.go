package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// conversationContractPublicationBatch is the application collection boundary
// for immutable agreement revisions and their current audience aggregates. It
// deliberately has no point-read method: callers either load the complete set
// once or fail closed when the collection port is unavailable.
type conversationContractPublicationBatch struct {
	reader dataaccess.ConversationContractPublicationBatchReader
}

type conversationContractPublication struct {
	delegation agentsdk.ConversationDelegation
	record     persistence.ConversationContractPublicationRecord
}

func newConversationContractPublicationBatch(reader dataaccess.ConversationContractPublicationBatchReader) *conversationContractPublicationBatch {
	return &conversationContractPublicationBatch{reader: reader}
}

func (batch *conversationContractPublicationBatch) Load(ctx context.Context, queries []dataaccess.ConversationContractPublicationQuery) ([]conversationContractPublication, error) {
	if len(queries) == 0 {
		return []conversationContractPublication{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, fmt.Errorf("Conversation Contract publication batch reader is unavailable")
	}
	results, err := batch.reader.ConversationContractPublications(ctx, queries)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Contract publication batch: %w", err)
	}
	if len(results) != len(queries) {
		return nil, fmt.Errorf("Conversation Contract publication batch returned %d results for %d queries", len(results), len(queries))
	}
	publications := make([]conversationContractPublication, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, fmt.Errorf("Conversation Contract publication batch changed query identity at index %d", index)
		}
		if result.Err != nil {
			return nil, fmt.Errorf("read Conversation Contract publication at index %d: %w", index, result.Err)
		}
		if result.Delegation.ID != queries[index].DelegationID || result.Record.Agreement.Revision != queries[index].Revision {
			return nil, fmt.Errorf("Conversation Contract publication batch changed record identity at index %d", index)
		}
		publications[index] = conversationContractPublication{delegation: result.Delegation, record: result.Record}
	}
	return publications, nil
}
