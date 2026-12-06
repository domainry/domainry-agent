package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

type ConversationExecutionCallQuery struct {
	ConversationID string
	RunID          string
	Step           int
	CallID         string
	Authority      agentsdk.ConversationAuthority
}

type ConversationExecutionCallResult struct {
	Query  ConversationExecutionCallQuery
	Record persistence.ConversationToolExecution
	Err    error
}

// ConversationExecutionCallBatchReader loads exact immutable Tool receipts in
// one backend query. Implementations preserve request order and per-item errors
// and must not call ReadExecutionCall in a loop.
type ConversationExecutionCallBatchReader interface {
	ConversationExecutionCalls(context.Context, []ConversationExecutionCallQuery) ([]ConversationExecutionCallResult, error)
}
