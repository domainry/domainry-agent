package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type ConversationTaskQuery struct {
	TaskID    string
	Authority agentsdk.ConversationAuthority
}

type ConversationTaskResult struct {
	Query ConversationTaskQuery
	Task  agentsdk.ConversationTask
	Err   error
}

// ConversationTaskBatchReader resolves exact Task aggregates in one backend
// query while preserving request order and per-item failures.
type ConversationTaskBatchReader interface {
	ConversationTaskBatch(context.Context, []ConversationTaskQuery) ([]ConversationTaskResult, error)
}
