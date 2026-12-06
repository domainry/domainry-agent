package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type ConversationRecordQuery struct {
	ConversationID string
	Authority      agentsdk.ConversationAuthority
}

type ConversationRecordResult struct {
	Query        ConversationRecordQuery
	Conversation agentsdk.Conversation
	Err          error
}

// ConversationRecordBatchReader loads exact owner-scoped Conversation
// projections in one backend query and preserves input order.
type ConversationRecordBatchReader interface {
	ConversationRecords(context.Context, []ConversationRecordQuery) ([]ConversationRecordResult, error)
}
