package dataaccess

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// ConversationSourceSnapshotQuery identifies one immutable execution ledger
// projection needed by the current authorization evaluator. Authority remains
// part of the query because the same Run locator can be evaluated through a
// different explicitly published ledger.
type ConversationSourceSnapshotQuery struct {
	Reference agentsdk.ConversationRunReference
	Authority agentsdk.ConversationAuthority
}

// ConversationSourceSnapshotResult preserves the input query and its
// per-item outcome. A missing or forbidden item must not discard successful
// siblings from the same database batch.
type ConversationSourceSnapshotResult struct {
	Query    ConversationSourceSnapshotQuery
	Snapshot persistence.ConversationSourceSnapshot
	Err      error
}

// ConversationSourceSnapshotBatchReader loads a whole source frontier. The
// result order must match queries exactly; implementations must not implement
// this by looping over the single-item repository method.
type ConversationSourceSnapshotBatchReader interface {
	ConversationSourceSnapshots(context.Context, []ConversationSourceSnapshotQuery) ([]ConversationSourceSnapshotResult, error)
}

type ConversationSourceAuthorityQuery struct {
	Reference agentsdk.ConversationRunReference
	Authority agentsdk.ConversationAuthority
}

type ConversationSourceAuthorityResult struct {
	Query     ConversationSourceAuthorityQuery
	Authority agentsdk.ConversationAuthority
	Err       error
}

// ConversationSourceAuthorityBatchReader resolves immutable ledger owners in
// one backend batch. Results preserve request order and per-item failures.
type ConversationSourceAuthorityBatchReader interface {
	ConversationSourceAuthorities(context.Context, []ConversationSourceAuthorityQuery) ([]ConversationSourceAuthorityResult, error)
}

type ConversationSourceReleaseQuery struct {
	Reference agentsdk.ConversationRunReference
	Reader    agentsdk.ConversationAuthority
}

type ConversationSourceReleaseResult struct {
	Query    ConversationSourceReleaseQuery
	Releases []persistence.ConversationSourceRelease
	Err      error
}

// ConversationSourceReleaseBatchReader resolves the current reader-visible
// publication candidates for a whole source frontier in one backend query.
// Results preserve input order and the single-item 32-release bound.
type ConversationSourceReleaseBatchReader interface {
	ConversationSourceReleasesBatch(context.Context, []ConversationSourceReleaseQuery) ([]ConversationSourceReleaseResult, error)
}

// ConversationContractPublicationQuery identifies one immutable dependency
// contract revision together with the actor whose current audience must still
// be valid. Reader is deliberately part of the query: an immutable agreement
// is not a current authorization grant.
type ConversationContractPublicationQuery struct {
	DelegationID string
	Revision     int64
	Reader       agentsdk.ConversationAuthority
}

// ConversationContractPublicationResult preserves input ordering and the
// per-item failure. Delegation is the current aggregate used for revocation
// checks; Record is the exact immutable revision used for lineage.
type ConversationContractPublicationResult struct {
	Query      ConversationContractPublicationQuery
	Delegation agentsdk.ConversationDelegation
	Record     persistence.ConversationContractPublicationRecord
	Err        error
}

// ConversationContractPublicationBatchReader resolves one dependency layer
// with a fixed number of backend queries. Implementations must not loop over
// ConversationContractPublicationRecord or ConversationDelegation.
type ConversationContractPublicationBatchReader interface {
	ConversationContractPublications(context.Context, []ConversationContractPublicationQuery) ([]ConversationContractPublicationResult, error)
}
