package ports

import (
	"context"

	"github.com/domainry/domainry-agent/internal/harness"
)

type ContextContributionRequest struct {
	RequestID   string
	ScopeDigest harness.Digest
	Input       harness.InputSnapshot
	CapturedAt  int64
}

type ContextContributionResult struct {
	RequestID string
	Fragments []harness.ContextFragment
}

// ContextContributor is collection-first. Implementations resolve an entire
// request set in one backend operation; they must not implement ContributeMany
// by looping over a single-item I/O method.
type ContextContributor interface {
	Descriptor() harness.ContextContributorDescriptor
	ContributeMany(context.Context, []ContextContributionRequest) ([]ContextContributionResult, []error, error)
}

type ContextAuthorizationRequest struct {
	RequestID          string
	Fragment           harness.ContextFragment
	AuthorizationEpoch string
	EvaluatedAt        int64
	ValidUntil         int64
}

// ContextAuthorizer is intentionally separate from ContextContributor. A
// contributor cannot authorize its own frozen output or bypass revocation.
type ContextAuthorizer interface {
	AuthorizeMany(context.Context, []ContextAuthorizationRequest) ([]harness.ContextAdmissionEvidence, []error, error)
}
