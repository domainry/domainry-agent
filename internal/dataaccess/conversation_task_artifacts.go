package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type ConversationTaskArtifactQuery struct {
	ConversationID string
	RunID          string
	Authority      agentsdk.ConversationAuthority
}

type ConversationTaskArtifactResult struct {
	Query    ConversationTaskArtifactQuery
	Items    []agentsdk.ConversationArtifact
	Complete bool
	Err      error
}

// ConversationTaskArtifactBatchReader returns at most fifty current Artifact
// heads for each Run. Implementations must bound each partition in SQL rather
// than issuing one Artifact page query per Task.
type ConversationTaskArtifactBatchReader interface {
	ConversationTaskArtifacts(context.Context, []ConversationTaskArtifactQuery) ([]ConversationTaskArtifactResult, error)
}
