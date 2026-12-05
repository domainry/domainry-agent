package harness

import (
	"errors"
	"testing"
)

func TestCommitRequestBindsDecisionRevisionFenceAndAtomicParticipants(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-commit")
	decision, err := kernel.Advance(state, StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	eventPayload := kernelTestInput(t, "test.event", map[string]any{"status": "running"})
	projectionPayload := kernelTestInput(t, "test.projection", map[string]any{"active": true})
	outboxPayload := kernelTestInput(t, "test.outbox", map[string]any{"run": "run-commit"})
	request := CommitRequest{
		RunNamespace: "conversation", ScopeKey: "scope-1", ExpectedRevision: 0, Fence: LeaseFence{Owner: "worker-1", Token: 1}, Decision: decision,
		Events:      []DomainEvent{{Kind: "run.started", Payload: eventPayload}},
		Projections: []ProjectionMutation{{HandlerKey: "run_projection", IdempotencyKey: "run-commit:projection:1", Payload: projectionPayload}},
		Outbox:      []OutboxMessage{{ID: "outbox-1", Topic: "run.changed", Payload: outboxPayload}},
	}
	if err := request.Validate(); err != nil {
		t.Fatal(err)
	}
	if digest, err := request.Digest(); err != nil || !digest.Valid() {
		t.Fatalf("invalid commit digest %q: %v", digest, err)
	}
	request.ExpectedRevision = 1
	if err := request.Validate(); !errors.Is(err, ErrCommitInvalid) {
		t.Fatalf("revision mismatch accepted: %v", err)
	}
}

func TestCommitRequestRejectsDuplicateDurableReceipts(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-duplicate")
	decision, _ := kernel.Advance(state, StartSignal{Sequence: 1, OccurredAt: 10})
	payload := kernelTestInput(t, "test.commit-participant", map[string]any{"value": 1})
	request := CommitRequest{
		RunNamespace: "conversation", ScopeKey: "scope-1", Fence: LeaseFence{Owner: "worker-1", Token: 1}, Decision: decision,
		Projections: []ProjectionMutation{
			{HandlerKey: "projection", IdempotencyKey: "same", Payload: payload},
			{HandlerKey: "projection", IdempotencyKey: "same", Payload: payload},
		},
	}
	if err := request.Validate(); !errors.Is(err, ErrCommitInvalid) {
		t.Fatalf("duplicate projection receipt accepted: %v", err)
	}
}
