package harness

import (
	"encoding/json"
	"errors"
)

var (
	ErrCommitInvalid    = errors.New("commit request invalid")
	ErrRevisionConflict = errors.New("commit revision conflict")
	ErrFenceRejected    = errors.New("commit fence rejected")
)

type LeaseFence struct {
	Owner string `json:"owner"`
	Token int64  `json:"token"`
}

func (fence LeaseFence) Valid() bool {
	return stableSnapshotText(fence.Owner, 255) && fence.Token > 0
}

type DomainEvent struct {
	Kind    string        `json:"kind"`
	Payload InputSnapshot `json:"payload"`
}

func (event DomainEvent) Valid() bool {
	return stableSnapshotText(event.Kind, 128) && event.Payload.Valid()
}

type ProjectionMutation struct {
	HandlerKey     string        `json:"handler_key"`
	IdempotencyKey string        `json:"idempotency_key"`
	Payload        InputSnapshot `json:"payload"`
}

func (mutation ProjectionMutation) Valid() bool {
	return stableSnapshotText(mutation.HandlerKey, 128) && stableSnapshotText(mutation.IdempotencyKey, 255) && mutation.Payload.Valid()
}

type OutboxMessage struct {
	ID      string        `json:"id"`
	Topic   string        `json:"topic"`
	Payload InputSnapshot `json:"payload"`
}

func (message OutboxMessage) Valid() bool {
	return stableSnapshotText(message.ID, 255) && stableSnapshotText(message.Topic, 128) && message.Payload.Valid()
}

type CommitRequest struct {
	RunNamespace     string               `json:"run_namespace"`
	ScopeKey         string               `json:"scope_key"`
	ExpectedRevision uint64               `json:"expected_revision"`
	Fence            LeaseFence           `json:"fence"`
	Decision         Decision             `json:"decision"`
	PreparedEffects  []PreparedEffect     `json:"prepared_effects,omitempty"`
	Events           []DomainEvent        `json:"events,omitempty"`
	Projections      []ProjectionMutation `json:"projections,omitempty"`
	Outbox           []OutboxMessage      `json:"outbox,omitempty"`
}

func (request CommitRequest) Validate() error {
	if !stableSnapshotText(request.RunNamespace, 64) || !stableSnapshotText(request.ScopeKey, 255) || !request.Fence.Valid() || request.Decision.Validate() != nil {
		return ErrCommitInvalid
	}
	transition := request.Decision.Transition
	if request.ExpectedRevision != transition.Before.Sequence() || transition.After.Sequence() != request.ExpectedRevision+1 {
		return ErrCommitInvalid
	}
	if !validPreparedEffects(request.Decision, request.PreparedEffects) {
		return ErrCommitInvalid
	}
	if !validCommitCollections(request.Events, request.Projections, request.Outbox) {
		return ErrCommitInvalid
	}
	return nil
}

func validPreparedEffects(decision Decision, prepared []PreparedEffect) bool {
	if decision.Transition.Signal != SignalKindDispatch && decision.Transition.Signal != SignalKindDispatchStarted {
		return len(prepared) == 0
	}
	if len(prepared) != len(decision.Effects) {
		return false
	}
	byID := make(map[EffectID]PreparedEffect, len(prepared))
	for _, effect := range prepared {
		request := effect.Request()
		if !effect.Valid() || byID[request.ID].Valid() {
			return false
		}
		byID[request.ID] = effect
	}
	for _, request := range decision.Effects {
		if !byID[request.ID].Matches(request) {
			return false
		}
	}
	return true
}

func validCommitCollections(events []DomainEvent, projections []ProjectionMutation, outbox []OutboxMessage) bool {
	for _, event := range events {
		if !event.Valid() {
			return false
		}
	}
	projectionKeys := make(map[string]bool, len(projections))
	for _, mutation := range projections {
		if !mutation.Valid() || projectionKeys[mutation.IdempotencyKey] {
			return false
		}
		projectionKeys[mutation.IdempotencyKey] = true
	}
	outboxIDs := make(map[string]bool, len(outbox))
	for _, message := range outbox {
		if !message.Valid() || outboxIDs[message.ID] {
			return false
		}
		outboxIDs[message.ID] = true
	}
	return true
}

func (request CommitRequest) Digest() (Digest, error) {
	if err := request.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	// The receipt covers every atomic participant. Replaying the same Decision
	// with different projections, events, or outbox messages is a conflict, not
	// an exact duplicate.
	return NewDigest(raw), nil
}

type CommitReceipt struct {
	RunID     RunID  `json:"run_id"`
	Revision  uint64 `json:"revision"`
	Digest    Digest `json:"digest"`
	Duplicate bool   `json:"duplicate"`
}

func (receipt CommitReceipt) Valid() bool {
	return stableSnapshotText(string(receipt.RunID), 255) && receipt.Revision > 0 && receipt.Digest.Valid()
}

type CommittedState struct {
	RunNamespace string     `json:"run_namespace"`
	ScopeKey     string     `json:"scope_key"`
	Revision     uint64     `json:"revision"`
	Fence        LeaseFence `json:"fence"`
	Digest       Digest     `json:"digest"`
	MemoryRead   bool       `json:"memory_read"`
	State        State      `json:"state"`
}

func (committed CommittedState) Valid() bool {
	return stableSnapshotText(committed.RunNamespace, 64) && stableSnapshotText(committed.ScopeKey, 255) && committed.Revision == committed.State.Sequence() && committed.Fence.Valid() && committed.Digest.Valid() && committed.State.Validate() == nil
}
