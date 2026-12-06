package application

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// conversationMessageCitationBatch projects citations for one saved-message
// page from one collection read. The source snapshot reader owns the backend
// batch; this object only preserves message/result identity in memory.
type conversationMessageCitationBatch struct {
	runs *conversationRunSnapshotBatch
}

func newConversationMessageCitationBatch(reader dataaccess.ConversationSourceSnapshotBatchReader, authority agentsdk.ConversationAuthority) *conversationMessageCitationBatch {
	return &conversationMessageCitationBatch{runs: newConversationRunSnapshotBatch(reader, authority)}
}

func (batch *conversationMessageCitationBatch) Project(ctx context.Context, messages []agentsdk.ConversationMessage) ([]agentsdk.ConversationMessage, error) {
	out := append([]agentsdk.ConversationMessage(nil), messages...)
	references := make([]agentsdk.ConversationRunReference, 0, len(out))
	positions := make([]int, 0, len(out))
	for index := range out {
		message := &out[index]
		message.Citations = nil
		if message.Role != "assistant" || message.ConversationID == "" || message.RunID == "" {
			continue
		}
		references = append(references, agentsdk.ConversationRunReference{ConversationID: message.ConversationID, RunID: message.RunID})
		positions = append(positions, index)
	}
	if len(references) == 0 {
		return out, nil
	}
	snapshots, err := batch.runs.Load(ctx, references)
	if err != nil {
		return nil, err
	}
	for index, snapshot := range snapshots {
		message := &out[positions[index]]
		message.Citations = conversationCitations(snapshot.Run, message.Content)
	}
	return out, nil
}
