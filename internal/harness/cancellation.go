package harness

import (
	"encoding/json"
	"errors"
	"fmt"
)

var ErrCancellationCauseInvalid = errors.New("cancellation cause invalid")

// CancellationKind records the origin of a stop request. Worker shutdown and
// lease loss are deliberately represented but are not terminal cancellation
// requests: both stop the current worker while leaving the durable Run
// recoverable by its next fenced owner.
type CancellationKind string

const (
	CancellationKindUserRequest     CancellationKind = "user_request"
	CancellationKindTimeout         CancellationKind = "timeout"
	CancellationKindWorkerShutdown  CancellationKind = "worker_shutdown"
	CancellationKindLeaseLost       CancellationKind = "lease_lost"
	CancellationKindPolicyAbort     CancellationKind = "policy_abort"
	CancellationKindParentCancelled CancellationKind = "parent_cancelled"
	CancellationKindParentTimedOut  CancellationKind = "parent_timed_out"
)

func (kind CancellationKind) Valid() bool {
	switch kind {
	case CancellationKindUserRequest, CancellationKindTimeout, CancellationKindWorkerShutdown,
		CancellationKindLeaseLost, CancellationKindPolicyAbort, CancellationKindParentCancelled,
		CancellationKindParentTimedOut:
		return true
	default:
		return false
	}
}

func (kind CancellationKind) terminalRequest() bool {
	return kind.Valid() && kind != CancellationKindWorkerShutdown && kind != CancellationKindLeaseLost
}

func (kind CancellationKind) timeoutRequest() bool {
	return kind == CancellationKindTimeout || kind == CancellationKindParentTimedOut
}

type cancellationCauseWire struct {
	Kind        CancellationKind `json:"kind"`
	RequestedAt int64            `json:"requested_at_unix_milli"`
}

// CancellationCause is the immutable origin and first-observed time of a
// cancellation request. The bounded EffectFailure remains the separate
// class/code fact, so hot persistence does not duplicate either value.
type CancellationCause struct {
	kind        CancellationKind
	requestedAt int64
}

func NewCancellationCause(kind CancellationKind, requestedAtUnixMilli int64) (CancellationCause, error) {
	value := CancellationCause{kind: kind, requestedAt: requestedAtUnixMilli}
	if !value.Valid() {
		return CancellationCause{}, ErrCancellationCauseInvalid
	}
	return value, nil
}

func (cause CancellationCause) Kind() CancellationKind      { return cause.kind }
func (cause CancellationCause) RequestedAtUnixMilli() int64 { return cause.requestedAt }
func (cause CancellationCause) Valid() bool {
	return cause.kind.Valid() && cause.requestedAt > 0
}
func (cause CancellationCause) Equal(other CancellationCause) bool {
	return cause.kind == other.kind && cause.requestedAt == other.requestedAt
}

func (cause CancellationCause) MarshalJSON() ([]byte, error) {
	if !cause.Valid() {
		return nil, ErrCancellationCauseInvalid
	}
	return json.Marshal(cancellationCauseWire{Kind: cause.kind, RequestedAt: cause.requestedAt})
}

func (cause *CancellationCause) UnmarshalJSON(raw []byte) error {
	if cause == nil {
		return ErrCancellationCauseInvalid
	}
	var wire cancellationCauseWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrCancellationCauseInvalid, err)
	}
	value, err := NewCancellationCause(wire.Kind, wire.RequestedAt)
	if err != nil {
		return err
	}
	*cause = value
	return nil
}

func cloneCancellationCause(value *CancellationCause) *CancellationCause {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

// CancellationPolicy owns the closed mapping between a stop origin and the
// bounded failure fact accepted by Kernel. It is stateless and deterministic;
// persistence and Context cancellation remain Runtime responsibilities.
type CancellationPolicy struct{}

func NewCancellationPolicy() *CancellationPolicy { return &CancellationPolicy{} }

var defaultCancellationPolicy CancellationPolicy

func (*CancellationPolicy) IsWorkerInterruption(kind CancellationKind) bool {
	return kind == CancellationKindWorkerShutdown || kind == CancellationKindLeaseLost
}

func (policy *CancellationPolicy) ValidateTerminalRequest(cause CancellationCause, failure EffectFailure) error {
	if policy == nil || !cause.Valid() || !cause.kind.terminalRequest() || !failure.Valid() {
		return ErrCancellationCauseInvalid
	}
	if cause.kind.timeoutRequest() {
		// A parent timeout may cancel a child that has not started yet; once a
		// child is running the same origin becomes a deadline terminal state.
		if failure.Class() == FailureClassDeadline || cause.kind == CancellationKindParentTimedOut && failure.Class() == FailureClassCanceled {
			return nil
		}
		return ErrCancellationCauseInvalid
	}
	if failure.Class() != FailureClassCanceled {
		return ErrCancellationCauseInvalid
	}
	return nil
}

func validCancellationFailure(cause CancellationCause, failure EffectFailure) bool {
	return defaultCancellationPolicy.ValidateTerminalRequest(cause, failure) == nil
}
