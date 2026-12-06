package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

const conversationResultRecordBatchChunk = 256

// conversationResultRecordBatch resolves immutable Result references through
// the exact execution-call collection port. It validates the referenced
// result digest after each bounded batch and never calls ConversationResult or
// ReadExecutionCall one item at a time.
type conversationResultRecordBatch struct {
	reader    dataaccess.ConversationExecutionCallBatchReader
	authority agentsdk.ConversationAuthority
}

func newConversationResultRecordBatch(reader dataaccess.ConversationExecutionCallBatchReader, authority agentsdk.ConversationAuthority) *conversationResultRecordBatch {
	return &conversationResultRecordBatch{reader: reader, authority: authority}
}

func (batch *conversationResultRecordBatch) Load(ctx context.Context, references []agentsdk.ConversationResultReference) ([]persistence.ConversationToolExecution, error) {
	if len(references) == 0 {
		return []persistence.ConversationToolExecution{}, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, conversationFailure("unavailable", "result_read_unavailable")
	}
	records := make([]persistence.ConversationToolExecution, len(references))
	for start := 0; start < len(references); start += conversationResultRecordBatchChunk {
		end := min(start+conversationResultRecordBatchChunk, len(references))
		queries := make([]dataaccess.ConversationExecutionCallQuery, end-start)
		for index, reference := range references[start:end] {
			queries[index] = dataaccess.ConversationExecutionCallQuery{
				ConversationID: reference.ConversationID,
				RunID:          reference.RunID,
				Step:           reference.Step,
				CallID:         reference.CallID,
				Authority:      batch.authority,
			}
		}
		loaded, err := newConversationExecutionCallBatch(batch.reader).Load(ctx, queries)
		if err != nil {
			return nil, fmt.Errorf("read Conversation result record chunk starting at index %d: %w", start, err)
		}
		for index, record := range loaded {
			reference := references[start+index]
			if record.State != "completed" || record.Result == nil {
				return nil, fmt.Errorf("read Conversation result record at index %d: %w", start+index, conversationFailure("not_found", "result_not_found"))
			}
			if mustConversationDigest(record.Result) != reference.SHA256 {
				return nil, fmt.Errorf("read Conversation result record at index %d: %w", start+index, conversationFailure("conflict", "result_reference_changed"))
			}
			records[start+index] = record
		}
	}
	return records, nil
}
