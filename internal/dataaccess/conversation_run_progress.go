package dataaccess

import (
	"context"
	"time"

	persistence "github.com/domainry/domainry-agent-sdk/persistence"
)

const ConversationRunProgressBatchLimit = 64

// ConversationRunProgressAppend is one ordered state transition inside an
// atomic Run Plan progress batch. The fields are explicit because persistence
// must validate and project them without treating an opaque JSON object as the
// operational source of truth.
type ConversationRunProgressAppend struct {
	Attempt     int
	ProgressKey string
	Status      string
	Detail      string
	CallID      string
	UpdatedAt   time.Time
}

// ConversationRunProgressBatchAppender commits an ordered Run Plan transition
// set in one transaction. Implementations must not loop over the singular
// ConversationRepository.AppendEvent method.
type ConversationRunProgressBatchAppender interface {
	AppendConversationRunProgressBatch(context.Context, persistence.ConversationClaim, []ConversationRunProgressAppend) error
}
