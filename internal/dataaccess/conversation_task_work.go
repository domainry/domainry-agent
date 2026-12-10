package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type ConversationTaskWorkQuery struct {
	DelegationID       string
	RootConversationID string
	Authority          agentsdk.ConversationAuthority
}

type ConversationTaskWorkResult struct {
	Query ConversationTaskWorkQuery
	Work  agentsdk.ConversationTaskWorkSummary
	Err   error
}

// ConversationTaskWorkBatchReader resolves the budget header and each
// delegation allocation with a fixed number of collection queries.
type ConversationTaskWorkBatchReader interface {
	ConversationTaskWorkBatch(context.Context, []ConversationTaskWorkQuery) ([]ConversationTaskWorkResult, error)
}
