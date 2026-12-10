package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var (
	ErrRunRuntimeInvalid = errors.New("run runtime invalid")
	ErrRunLeaseInvalid   = errors.New("run lease invalid")
	ErrRunLeaseLost      = errors.New("run lease lost")
)

// Clock is injected into Runtime so observed time enters Kernel only through a
// Signal. Kernel itself remains deterministic and never reads wall time.
type Clock interface {
	Now() time.Time
}

type WallClock struct{}

func (WallClock) Now() time.Time { return time.Now().UTC() }

type RunLease struct {
	Namespace string
	ScopeKey  string
	RunID     harness.RunID
	Fence     harness.LeaseFence
}

func (lease RunLease) valid() bool {
	return stableRuntimeKey(lease.Namespace, 64) && stableRuntimeKey(lease.ScopeKey, 255) && stableRuntimeKey(string(lease.RunID), 255) && lease.Fence.Valid()
}

type DecisionParticipants struct {
	Events      []harness.DomainEvent
	Projections []harness.ProjectionMutation
	Outbox      []harness.OutboxMessage
}

// RunRuntime is the I/O orchestrator around the pure StateMachineKernel. It
// owns no product protocol: callers compile product facts into Signals,
// Effects and projection mutations before invoking a Session method.
type RunRuntime struct {
	kernel harness.Kernel
	stores harnessports.RunStores
	clock  Clock
}

func NewRunRuntime(kernel harness.Kernel, stores harnessports.RunStores, clock Clock) (*RunRuntime, error) {
	if kernel == nil || !stores.Valid() || clock == nil {
		return nil, ErrRunRuntimeInvalid
	}
	return &RunRuntime{kernel: kernel, stores: stores, clock: clock}, nil
}

func (runtime *RunRuntime) CapabilityDigest() harness.Digest {
	if runtime == nil {
		return ""
	}
	return runtime.stores.CapabilityDigest()
}

type RunSession struct {
	mu         sync.RWMutex
	runtime    *RunRuntime
	lease      RunLease
	memoryRead bool
	state      harness.State
}

func (runtime *RunRuntime) Open(ctx context.Context, lease RunLease) (*RunSession, error) {
	if runtime == nil || runtime.kernel == nil || !runtime.stores.Valid() || runtime.clock == nil || !lease.valid() {
		return nil, ErrRunLeaseInvalid
	}
	committed, found, err := runtime.stores.LoadCommittedState(ctx, lease.Namespace, lease.ScopeKey, lease.RunID)
	if err != nil {
		return nil, fmt.Errorf("load Run Kernel state: %w", err)
	}
	return runtime.OpenCommitted(lease, committed, found)
}

// OpenCommitted opens the exact state returned by an atomic claim. The caller
// must provide the same lease/fence that the database committed; every normal
// identity, revision, digest and state invariant is still validated. Recovery
// paths without this proof continue to use Open and reload durable state.
func (runtime *RunRuntime) OpenCommitted(lease RunLease, committed harness.CommittedState, found bool) (*RunSession, error) {
	if runtime == nil || runtime.kernel == nil || !runtime.stores.Valid() || runtime.clock == nil || !lease.valid() {
		return nil, ErrRunLeaseInvalid
	}
	if !found || !committed.Valid() || committed.RunNamespace != lease.Namespace || committed.ScopeKey != lease.ScopeKey || committed.State.RunID() != lease.RunID {
		return nil, ErrRunLeaseInvalid
	}
	if committed.Fence != lease.Fence {
		return nil, harness.ErrFenceRejected
	}
	return &RunSession{runtime: runtime, lease: lease, memoryRead: committed.MemoryRead, state: committed.State.Clone()}, nil
}

// OpenCurrent opens the presently committed fence for an authenticated
// external state transition such as an Interaction response. Worker execution
// must continue to use Open with its claimed lease; this method does not claim
// work and the Commit CAS still rejects any concurrent fence or revision move.
func (runtime *RunRuntime) OpenCurrent(ctx context.Context, namespace, scopeKey string, runID harness.RunID) (*RunSession, error) {
	if runtime == nil || runtime.kernel == nil || !runtime.stores.Valid() || runtime.clock == nil ||
		!stableRuntimeKey(namespace, 64) || !stableRuntimeKey(scopeKey, 255) || !stableRuntimeKey(string(runID), 255) {
		return nil, ErrRunLeaseInvalid
	}
	committed, found, err := runtime.stores.LoadCommittedState(ctx, namespace, scopeKey, runID)
	if err != nil {
		return nil, fmt.Errorf("load current Run Kernel state: %w", err)
	}
	if !found || !committed.Valid() || committed.RunNamespace != namespace || committed.ScopeKey != scopeKey || committed.State.RunID() != runID {
		return nil, ErrRunLeaseInvalid
	}
	lease := RunLease{Namespace: namespace, ScopeKey: scopeKey, RunID: runID, Fence: committed.Fence}
	if !lease.valid() {
		return nil, ErrRunLeaseInvalid
	}
	return &RunSession{runtime: runtime, lease: lease, memoryRead: committed.MemoryRead, state: committed.State.Clone()}, nil
}

// MemoryRead reports the immutable Run policy compiled at admission. It is a
// physical projection loaded with the Kernel state, not a runtime database
// profile check or a mutable product preference.
func (session *RunSession) MemoryRead() bool {
	if session == nil {
		return false
	}
	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.memoryRead
}

func (session *RunSession) State() harness.State {
	if session == nil {
		return harness.State{}
	}
	session.mu.RLock()
	defer session.mu.RUnlock()
	return session.state.Clone()
}

// Lease returns the immutable lease identity used by this Session. Product
// Effect requests freeze the lease that originally dispatched them, while a
// recovery Session owns the newly rotated fence. Recovery adapters may use
// this accessor to rebind physical writes to the current fence without
// changing any immutable Effect input or provider idempotency key.
func (session *RunSession) Lease() (RunLease, bool) {
	if session == nil {
		return RunLease{}, false
	}
	session.mu.RLock()
	defer session.mu.RUnlock()
	if !session.lease.valid() {
		return RunLease{}, false
	}
	return session.lease, true
}

// LoadPreparedEffects recovers an already-committed Effect collection without
// rerunning Prepare. Stable Index + EffectID association is validated against
// the Session snapshot before any Handler can observe the plans.
func (session *RunSession) LoadPreparedEffects(ctx context.Context, effectIDs []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	if session == nil || session.runtime == nil || len(effectIDs) == 0 || !session.lease.valid() {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	records, err := session.runtime.stores.LoadPreparedEffects(ctx, session.lease.Namespace, session.lease.ScopeKey, session.lease.RunID, append([]harness.EffectID(nil), effectIDs...))
	if err != nil {
		return nil, fmt.Errorf("load prepared Effect collection: %w", err)
	}
	if len(records) != len(effectIDs) {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	session.mu.RLock()
	state := session.state.Clone()
	session.mu.RUnlock()
	stateByID := make(map[harness.EffectID]harness.EffectRequest, len(state.Effects()))
	for _, effect := range state.Effects() {
		stateByID[effect.ID()] = effect.Request()
	}
	seen := make(map[harness.EffectID]bool, len(records))
	owned := make([]harnessports.PreparedEffectRecord, len(records))
	for _, record := range records {
		if record.Index < 0 || record.Index >= len(effectIDs) || record.EffectID != effectIDs[record.Index] || seen[record.EffectID] || !record.Prepared.Valid() {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		request, exists := stateByID[record.EffectID]
		if !exists || !record.Prepared.Matches(request) {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		seen[record.EffectID] = true
		owned[record.Index] = harnessports.PreparedEffectRecord{Index: record.Index, EffectID: record.EffectID, Prepared: record.Prepared.Clone()}
	}
	if len(seen) != len(effectIDs) {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	return owned, nil
}

func (session *RunSession) Start(ctx context.Context, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "start", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.StartSignal{Sequence: sequence, OccurredAt: occurredAt}
	})
}

func (session *RunSession) Dispatch(ctx context.Context, prepared []harness.PreparedEffect, participants DecisionParticipants) (harness.Decision, error) {
	owned := cloneRuntimePreparedEffects(prepared)
	requests := make([]harness.EffectRequest, len(owned))
	for index, effect := range owned {
		requests[index] = effect.Request()
	}
	return session.advancePrepared(ctx, "dispatch effects", participants, owned, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.DispatchSignal{Sequence: sequence, OccurredAt: occurredAt, Requests: requests}
	})
}

func (session *RunSession) DispatchStarted(ctx context.Context, prepared []harness.PreparedEffect, participants DecisionParticipants) (harness.Decision, error) {
	owned := cloneRuntimePreparedEffects(prepared)
	requests := make([]harness.EffectRequest, len(owned))
	for index, effect := range owned {
		requests[index] = effect.Request()
	}
	return session.advancePrepared(ctx, "dispatch started effects", participants, owned, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.DispatchStartedSignal{Sequence: sequence, OccurredAt: occurredAt, Requests: requests}
	})
}

func (session *RunSession) StartEffects(ctx context.Context, effectIDs []harness.EffectID, participants DecisionParticipants) (harness.Decision, error) {
	owned := append([]harness.EffectID(nil), effectIDs...)
	return session.advance(ctx, "start effects", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.EffectsStartedSignal{Sequence: sequence, OccurredAt: occurredAt, EffectIDs: owned}
	})
}

func (session *RunSession) SettleEffects(ctx context.Context, settlements []harness.EffectSettlement, participants DecisionParticipants) (harness.Decision, error) {
	owned := cloneRuntimeSettlements(settlements)
	return session.advance(ctx, "settle effects", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.EffectsSettledSignal{Sequence: sequence, OccurredAt: occurredAt, Settlements: owned}
	})
}

func (session *RunSession) SettleEffectsComplete(ctx context.Context, settlements []harness.EffectSettlement, participants DecisionParticipants) (harness.Decision, error) {
	owned := cloneRuntimeSettlements(settlements)
	return session.advance(ctx, "settle effects and complete Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.EffectsSettledCompleteSignal{Sequence: sequence, OccurredAt: occurredAt, Settlements: owned}
	})
}

func (session *RunSession) Wait(ctx context.Context, reason harness.WaitState, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "wait Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.WaitSignal{Sequence: sequence, OccurredAt: occurredAt, Reason: reason}
	})
}

func (session *RunSession) Resume(ctx context.Context, reason harness.WaitState, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "resume Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.ResumeSignal{Sequence: sequence, OccurredAt: occurredAt, Reason: reason}
	})
}

func (session *RunSession) Restart(ctx context.Context, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "restart Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.RestartSignal{Sequence: sequence, OccurredAt: occurredAt}
	})
}

func (session *RunSession) ScheduleRetry(ctx context.Context, readyAt time.Time, participants DecisionParticipants) (harness.Decision, error) {
	readyAt = readyAt.UTC()
	return session.advance(ctx, "schedule Run retry", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		// The caller computes backoff before any projection/event work that may
		// precede this commit. A very short delay can therefore already be due by
		// the time the Kernel clock is sampled. Preserve the requested not-before
		// time when it is still in the future; otherwise make the retry immediately
		// eligible after this Decision without creating an invalid State snapshot.
		actualReadyAt := readyAt.UnixMilli()
		if actualReadyAt <= occurredAt {
			actualReadyAt = occurredAt + 1
		}
		return harness.ScheduleRetrySignal{Sequence: sequence, OccurredAt: occurredAt, ReadyAt: actualReadyAt}
	})
}

func (session *RunSession) RetryReady(ctx context.Context, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "resume Run retry", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.RetryReadySignal{Sequence: sequence, OccurredAt: occurredAt}
	})
}

func (session *RunSession) RecordProtocolCorrection(ctx context.Context, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "record protocol correction", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.ProtocolCorrectionSignal{Sequence: sequence, OccurredAt: occurredAt}
	})
}

func (session *RunSession) JoinChildren(ctx context.Context, policy harness.SupervisionPolicy, progress harness.ChildJoinProgress, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "join child Runs", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.ChildJoinSignal{Sequence: sequence, OccurredAt: occurredAt, Policy: policy, Progress: progress}
	})
}

func (session *RunSession) Complete(ctx context.Context, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "complete Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.CompleteSignal{Sequence: sequence, OccurredAt: occurredAt}
	})
}

func (session *RunSession) CompleteWait(ctx context.Context, reason harness.WaitState, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "complete waiting Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.CompleteSignal{Sequence: sequence, OccurredAt: occurredAt, ResolvedWait: reason}
	})
}

func (session *RunSession) Fail(ctx context.Context, cause harness.EffectFailure, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "fail Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.FailSignal{Sequence: sequence, OccurredAt: occurredAt, Cause: cause}
	})
}

func (session *RunSession) RequestCancellation(ctx context.Context, cause harness.EffectFailure, cancellation harness.CancellationCause, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "request Run cancellation", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.RequestCancellationSignal{Sequence: sequence, OccurredAt: occurredAt, Cause: cause, Cancellation: cancellation}
	})
}

func (session *RunSession) Cancel(ctx context.Context, cause harness.EffectFailure, cancellation harness.CancellationCause, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "cancel Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.CancelSignal{Sequence: sequence, OccurredAt: occurredAt, Cause: cause, Cancellation: cancellation}
	})
}

func (session *RunSession) Timeout(ctx context.Context, cause harness.EffectFailure, cancellation harness.CancellationCause, participants DecisionParticipants) (harness.Decision, error) {
	return session.advance(ctx, "timeout Run", participants, func(sequence uint64, occurredAt int64) harness.Signal {
		return harness.TimeoutSignal{Sequence: sequence, OccurredAt: occurredAt, Cause: cause, Cancellation: cancellation}
	})
}

func (session *RunSession) advance(ctx context.Context, operation string, participants DecisionParticipants, signal func(uint64, int64) harness.Signal) (harness.Decision, error) {
	return session.advancePrepared(ctx, operation, participants, nil, signal)
}

func (session *RunSession) advancePrepared(ctx context.Context, operation string, participants DecisionParticipants, prepared []harness.PreparedEffect, signal func(uint64, int64) harness.Signal) (harness.Decision, error) {
	if session == nil || session.runtime == nil || signal == nil || !session.lease.valid() {
		return harness.Decision{}, ErrRunRuntimeInvalid
	}
	if err := ctx.Err(); err != nil {
		return harness.Decision{}, err
	}
	// One Run may execute independent external Effects concurrently, but its
	// Kernel journal is a single CAS sequence. Serialize only the short
	// decision+commit section; Handler execution remains outside this lock.
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.state.Validate() != nil {
		return harness.Decision{}, ErrRunRuntimeInvalid
	}
	sequence := session.state.Sequence() + 1
	occurredAt := session.runtime.clock.Now().UTC().UnixMilli()
	if occurredAt < session.state.UpdatedAtUnixMilli() {
		occurredAt = session.state.UpdatedAtUnixMilli()
	}
	if occurredAt <= 0 {
		return harness.Decision{}, fmt.Errorf("%s: %w", operation, ErrRunRuntimeInvalid)
	}
	decision, err := session.runtime.kernel.Advance(session.state, signal(sequence, occurredAt))
	if err != nil {
		return harness.Decision{}, fmt.Errorf("%s in Kernel: %w", operation, err)
	}
	request := harness.CommitRequest{
		RunNamespace: session.lease.Namespace,
		ScopeKey:     session.lease.ScopeKey, ExpectedRevision: session.state.Sequence(), Fence: session.lease.Fence,
		Decision: decision, PreparedEffects: cloneRuntimePreparedEffects(prepared), Events: append([]harness.DomainEvent(nil), participants.Events...),
		Projections: append([]harness.ProjectionMutation(nil), participants.Projections...), Outbox: append([]harness.OutboxMessage(nil), participants.Outbox...),
	}
	receipt, err := session.runtime.stores.CommitDecision(ctx, request)
	if err != nil {
		return harness.Decision{}, fmt.Errorf("commit %s Decision: %w", operation, err)
	}
	if !receipt.Valid() || receipt.RunID != session.lease.RunID || receipt.Revision != decision.Transition.After.Sequence() {
		return harness.Decision{}, fmt.Errorf("commit %s Decision receipt: %w", operation, ErrRunRuntimeInvalid)
	}
	session.state = decision.Transition.After.Clone()
	return decision.Clone(), nil
}

func cloneRuntimePreparedEffects(values []harness.PreparedEffect) []harness.PreparedEffect {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]harness.PreparedEffect, len(values))
	for index, value := range values {
		cloned[index] = value.Clone()
	}
	return cloned
}

func cloneRuntimeEffects(values []harness.EffectRequest) []harness.EffectRequest {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]harness.EffectRequest, len(values))
	for index, value := range values {
		cloned[index] = value.Clone()
	}
	return cloned
}

func cloneRuntimeSettlements(values []harness.EffectSettlement) []harness.EffectSettlement {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]harness.EffectSettlement, len(values))
	for index, value := range values {
		cloned[index] = value
		if value.Receipt != nil {
			receipt := value.Receipt.Clone()
			cloned[index].Receipt = &receipt
		}
		if value.Failure != nil {
			failure := *value.Failure
			cloned[index].Failure = &failure
		}
	}
	return cloned
}

func stableRuntimeKey(value string, limit int) bool {
	return value != "" && len(value) <= limit && strings.TrimSpace(value) == value
}
