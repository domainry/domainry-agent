package application

import (
	"context"
	"fmt"

	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

const conversationRunProgressBatchLimit = dataaccess.ConversationRunProgressBatchLimit

// conversationRunProgressBatch is the application-owned collection boundary
// for ordered Run Plan transitions. It deliberately exposes no singular
// persistence method, so callers cannot accidentally reintroduce N database
// transactions while walking a plan.
type conversationRunProgressBatch struct {
	repository dataaccess.ConversationRunProgressBatchAppender
	claim      persistence.ConversationClaim
	items      []dataaccess.ConversationRunProgressAppend
}

func newConversationRunProgressBatch(service *conversationUseCaseRoles, claim persistence.ConversationClaim, capacity int) *conversationRunProgressBatch {
	if capacity < 0 {
		capacity = 0
	}
	if capacity > conversationRunProgressBatchLimit {
		capacity = conversationRunProgressBatchLimit
	}
	return &conversationRunProgressBatch{
		repository: service.repositoryCapabilities().execution.runProgressBatch,
		claim:      claim,
		items:      make([]dataaccess.ConversationRunProgressAppend, 0, capacity),
	}
}

func (batch *conversationRunProgressBatch) Add(item dataaccess.ConversationRunProgressAppend) error {
	if batch == nil || len(batch.items) >= conversationRunProgressBatchLimit {
		return conversationFailure("bad_request", "run_progress_batch_invalid")
	}
	batch.items = append(batch.items, item)
	return nil
}

func (batch *conversationRunProgressBatch) Append(ctx context.Context) error {
	if batch == nil || len(batch.items) == 0 || len(batch.items) > conversationRunProgressBatchLimit {
		return conversationFailure("bad_request", "run_progress_batch_invalid")
	}
	if batch.repository == nil {
		return conversationFailure("unavailable", "run_progress_batch_unavailable")
	}
	items := append([]dataaccess.ConversationRunProgressAppend(nil), batch.items...)
	if err := batch.repository.AppendConversationRunProgressBatch(ctx, batch.claim, items); err != nil {
		return fmt.Errorf("append Conversation Run progress batch (%d items): %w", len(items), err)
	}
	return nil
}
