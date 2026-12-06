package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type ConversationHistoryMessageQuery struct {
	ConversationID string
	MessageID      string
	Authority      agentsdk.ConversationAuthority
}

type ConversationHistoryMessageResult struct {
	Query   ConversationHistoryMessageQuery
	Message agentsdk.ConversationMessage
	Err     error
}

type ConversationHistoryMessageBatchReader interface {
	ConversationHistoryMessages(context.Context, []ConversationHistoryMessageQuery) ([]ConversationHistoryMessageResult, error)
}
