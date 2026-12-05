package harness

import "fmt"

type ChildControlKind string

const (
	ChildControlCancel  ChildControlKind = "cancel"
	ChildControlTimeout ChildControlKind = "timeout"
)

func (kind ChildControlKind) Valid() bool {
	return kind == ChildControlCancel || kind == ChildControlTimeout
}

// ChildControlRequest is the durable control-plane fact produced when a
// terminal parent can no longer accept work from an active supervised child.
// It contains only physical identities and a stable cause; product-specific
// cancellation projections are compiled by namespace adapters at delivery.
type ChildControlRequest struct {
	ParentNamespace    string           `json:"parent_namespace"`
	ParentScopeKey     string           `json:"parent_scope_key"`
	ParentRunID        RunID            `json:"parent_run_id"`
	ParentEffectID     EffectID         `json:"parent_effect_id"`
	ParentRevision     uint64           `json:"parent_revision"`
	ParentCommitDigest Digest           `json:"parent_commit_digest"`
	ChildNamespace     string           `json:"child_namespace"`
	ChildScopeKey      string           `json:"child_scope_key"`
	ChildRunID         RunID            `json:"child_run_id"`
	Kind               ChildControlKind `json:"kind"`
	Cause              EffectFailure    `json:"cause"`
	RequestedAt        int64            `json:"requested_at"`
}

func (request ChildControlRequest) Validate() error {
	if !stableSnapshotText(request.ParentNamespace, 64) || !stableSnapshotText(request.ParentScopeKey, 255) ||
		!stableSnapshotText(string(request.ParentRunID), 255) || !stableSnapshotText(string(request.ParentEffectID), 255) ||
		request.ParentRevision == 0 || !request.ParentCommitDigest.Valid() ||
		!stableSnapshotText(request.ChildNamespace, 64) || !stableSnapshotText(request.ChildScopeKey, 255) ||
		!stableSnapshotText(string(request.ChildRunID), 255) ||
		(request.ParentNamespace == request.ChildNamespace && request.ParentScopeKey == request.ChildScopeKey && request.ParentRunID == request.ChildRunID) ||
		!request.Kind.Valid() || !request.Cause.Valid() || request.RequestedAt <= 0 {
		return fmt.Errorf("%w: child control request", ErrChildSetInvalid)
	}
	if request.Kind == ChildControlCancel && request.Cause.Class() != FailureClassCanceled ||
		request.Kind == ChildControlTimeout && request.Cause.Class() != FailureClassDeadline {
		return fmt.Errorf("%w: child control cause", ErrChildSetInvalid)
	}
	return nil
}
