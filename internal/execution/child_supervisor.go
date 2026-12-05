package execution

import (
	"context"
	"errors"
	"fmt"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var ErrChildSupervisorInvalid = errors.New("child supervisor invalid")

// ChildSupervisor converts durable terminal child rows into one bounded
// ChildJoinSignal. It owns orchestration only: Store closes admission and
// aggregates physical facts, Kernel decides the parent state, and the delivery
// projection acknowledges every row in the same parent CommitDecision.
type ChildSupervisor struct {
	store   harnessports.ChildJoinStore
	runtime *RunRuntime
	clock   Clock
}

func NewChildSupervisor(store harnessports.ChildJoinStore, runtime *RunRuntime, clock Clock) (*ChildSupervisor, error) {
	if store == nil || runtime == nil || clock == nil {
		return nil, ErrChildSupervisorInvalid
	}
	return &ChildSupervisor{store: store, runtime: runtime, clock: clock}, nil
}

func (supervisor *ChildSupervisor) ProcessNext(ctx context.Context) (bool, error) {
	if supervisor == nil || supervisor.store == nil || supervisor.runtime == nil || supervisor.clock == nil {
		return false, ErrChildSupervisorInvalid
	}
	batch, found, err := supervisor.store.LoadPendingChildJoin(ctx)
	if err != nil {
		return false, fmt.Errorf("load pending child join: %w", err)
	}
	if !found {
		return false, nil
	}
	if !batch.Valid() {
		return false, ErrChildSupervisorInvalid
	}
	session, err := supervisor.runtime.OpenCurrent(ctx, batch.ParentNamespace, batch.ParentScopeKey, batch.ParentRunID)
	if err != nil {
		return false, fmt.Errorf("open parent Run for child join: %w", err)
	}
	state := session.State()
	running := state.Status() == harness.RunStateRunning && state.Step() == harness.StepStateRunning && state.Attempt() == harness.AttemptStateRunning && state.Wait() == harness.WaitStateNone
	waiting := state.Status() == harness.RunStateWaiting && state.Step() == harness.StepStateWaiting && state.Attempt() == harness.AttemptStateRunning && state.Wait() == harness.WaitStateChildren
	if !running && !waiting {
		return false, fmt.Errorf("parent Run %q cannot consume child results from state %s/%s: %w", batch.ParentRunID, state.Status(), state.Wait(), harness.ErrIllegalTransition)
	}
	deliveredAt := supervisor.clock.Now().UTC().UnixMilli()
	settlement := harness.ChildDeliverySettlement{
		ParentNamespace: batch.ParentNamespace, ParentScopeKey: batch.ParentScopeKey, ParentRunID: batch.ParentRunID,
		ParentRevision: state.Sequence() + 1, DeliveredAt: deliveredAt, Deliveries: append([]harness.ChildDelivery(nil), batch.Deliveries...),
	}
	if !settlement.Valid() {
		return false, ErrChildSupervisorInvalid
	}
	payload, err := harness.FreezeInputSnapshot(harness.ChildDeliveryProjectionContract, 1, settlement)
	if err != nil {
		return false, fmt.Errorf("freeze child delivery settlement: %w", err)
	}
	participants := DecisionParticipants{Projections: []harness.ProjectionMutation{{
		HandlerKey: harness.ChildDeliveryProjectionHandlerKey, IdempotencyKey: "child-delivery:" + string(payload.Digest()), Payload: payload,
	}}}
	if _, err = session.JoinChildren(ctx, batch.Policy, batch.Progress, participants); err != nil {
		return false, fmt.Errorf("commit parent child join: %w", err)
	}
	return true, nil
}
