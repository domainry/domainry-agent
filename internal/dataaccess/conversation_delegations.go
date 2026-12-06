package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type ConversationDelegationQuery struct {
	DelegationID string
	Authority    agentsdk.ConversationAuthority
}

type ConversationDelegationResult struct {
	Query      ConversationDelegationQuery
	Delegation agentsdk.ConversationDelegation
	Err        error
}

// ConversationDelegationBatchReader resolves exact current Delegation facts
// for a resource authorization collection. Results preserve input order and
// per-item denial; implementations must not loop over the point reader.
type ConversationDelegationBatchReader interface {
	ConversationDelegationBatch(context.Context, []ConversationDelegationQuery) ([]ConversationDelegationResult, error)
}
