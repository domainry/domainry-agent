package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// ConversationTaskCompletionQuery identifies one immutable completion
// revision. Receipt replay never needs to page older revisions to resolve it.
type ConversationTaskCompletionQuery struct {
	TaskID    string
	Revision  int64
	Authority agentsdk.ConversationAuthority
}

type ConversationTaskCompletionResult struct {
	Query      ConversationTaskCompletionQuery
	Completion agentsdk.ConversationTaskCompletionRecord
	Err        error
}

type ConversationTaskCompletionBatchReader interface {
	ConversationTaskCompletions(context.Context, []ConversationTaskCompletionQuery) ([]ConversationTaskCompletionResult, error)
}
