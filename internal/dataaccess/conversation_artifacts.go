package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// ConversationArtifactRecordQuery identifies one immutable Artifact revision.
// List and version pages already carry an explicit positive version, so the
// batch boundary never resolves the mutable latest-version alias.
type ConversationArtifactRecordQuery struct {
	ArtifactID string
	Version    int64
}

// ConversationArtifactRecordResult preserves request order and per-item
// failures. One missing revision must not hide successful siblings.
type ConversationArtifactRecordResult struct {
	Query  ConversationArtifactRecordQuery
	Record persistence.ConversationArtifactRecord
	Err    error
}

// ConversationArtifactRecordBatchReader loads immutable Artifact revisions in
// one backend collection read. Implementations must not call ArtifactRecord in
// a loop.
type ConversationArtifactRecordBatchReader interface {
	ConversationArtifactRecords(context.Context, []ConversationArtifactRecordQuery, agentsdk.ConversationAuthority) ([]ConversationArtifactRecordResult, error)
}
