package harness

import (
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrKernelStateInvalid    = errors.New("kernel state invalid")
	ErrSignalInvalid         = errors.New("kernel signal invalid")
	ErrIllegalTransition     = errors.New("illegal kernel transition")
	ErrSequenceConflict      = errors.New("kernel signal sequence conflict")
	ErrEffectNotFound        = errors.New("kernel effect not found")
	ErrEffectUnsettled       = errors.New("kernel effect is not settled")
	ErrCancellationRequested = errors.New("kernel cancellation already requested")
)

// Kernel is the deterministic decision boundary. Implementations may only use
// the supplied immutable state and signal; execution belongs to Runtime.
type Kernel interface {
	Advance(State, Signal) (Decision, error)
}

// StateMachineKernel owns generic run-state invariants. It deliberately has no
// repository, provider, clock, random source, tool registry, or product plan.
type StateMachineKernel struct{}

func NewStateMachineKernel() *StateMachineKernel { return &StateMachineKernel{} }

type SignalKind string

const (
	SignalKindStart                  SignalKind = "start"
	SignalKindDispatch               SignalKind = "dispatch"
	SignalKindDispatchStarted        SignalKind = "dispatch_started"
	SignalKindEffectStarted          SignalKind = "effect_started"
	SignalKindEffectsStarted         SignalKind = "effects_started"
	SignalKindEffectSettled          SignalKind = "effect_settled"
	SignalKindEffectsSettled         SignalKind = "effects_settled"
	SignalKindEffectsSettledComplete SignalKind = "effects_settled_complete"
	SignalKindWait                   SignalKind = "wait"
	SignalKindResume                 SignalKind = "resume"
	SignalKindRestart                SignalKind = "restart"
	SignalKindScheduleRetry          SignalKind = "schedule_retry"
	SignalKindRetryReady             SignalKind = "retry_ready"
	SignalKindProtocolCorrection     SignalKind = "protocol_correction"
	SignalKindChildJoin              SignalKind = "child_join"
	SignalKindComplete               SignalKind = "complete"
	SignalKindFail                   SignalKind = "fail"
	SignalKindRequestCancellation    SignalKind = "request_cancellation"
	SignalKindCancel                 SignalKind = "cancel"
	SignalKindTimeout                SignalKind = "timeout"
)

func (kind SignalKind) Valid() bool {
	switch kind {
	case SignalKindStart, SignalKindDispatch, SignalKindDispatchStarted, SignalKindEffectStarted, SignalKindEffectsStarted, SignalKindEffectSettled, SignalKindEffectsSettled, SignalKindEffectsSettledComplete,
		SignalKindWait, SignalKindResume, SignalKindRestart, SignalKindScheduleRetry, SignalKindRetryReady, SignalKindProtocolCorrection,
		SignalKindChildJoin, SignalKindComplete, SignalKindFail, SignalKindRequestCancellation, SignalKindCancel, SignalKindTimeout:
		return true
	default:
		return false
	}
}

type signalHeader struct {
	kind       SignalKind
	sequence   uint64
	occurredAt int64
}

func newSignalHeader(kind SignalKind, sequence uint64, occurredAt int64) signalHeader {
	return signalHeader{kind: kind, sequence: sequence, occurredAt: occurredAt}
}

func (header signalHeader) validFor(state State) error {
	if !header.kind.Valid() || header.sequence == 0 || header.occurredAt <= 0 {
		return ErrSignalInvalid
	}
	if header.sequence != state.sequence+1 {
		return ErrSequenceConflict
	}
	if header.occurredAt < state.updatedAt {
		return ErrSignalInvalid
	}
	return nil
}

// Signal is sealed so only the explicit, serializable lifecycle facts below
// can enter the state machine. IDs and observed time are supplied by signals.
type Signal interface {
	kernelSignal() signalHeader
}

type StartSignal struct {
	Sequence   uint64
	OccurredAt int64
}

func (signal StartSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindStart, signal.Sequence, signal.OccurredAt)
}

// DispatchSignal durably registers the complete Effect collection already
// produced by one execution step. It is not a queue-size threshold: a single
// request is dispatched immediately, while multiple requests from the same
// step are committed together.
type DispatchSignal struct {
	Sequence   uint64
	OccurredAt int64
	Requests   []EffectRequest
}

func (signal DispatchSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindDispatch, signal.Sequence, signal.OccurredAt)
}

// DispatchStartedSignal durably registers a prepared Effect collection as
// executing in one decision. No external action exists between the old
// Dispatch and EffectsStarted decisions, so persisting that internal hand-off
// separately only widens the database protocol without improving recovery.
type DispatchStartedSignal struct {
	Sequence   uint64
	OccurredAt int64
	Requests   []EffectRequest
}

func (signal DispatchStartedSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindDispatchStarted, signal.Sequence, signal.OccurredAt)
}

type EffectStartedSignal struct {
	Sequence   uint64
	OccurredAt int64
	EffectID   EffectID
}

// EffectsStartedSignal moves the supplied, already-dispatched collection to
// executing in one transition. Collection size never delays execution.
type EffectsStartedSignal struct {
	Sequence   uint64
	OccurredAt int64
	EffectIDs  []EffectID
}

func (signal EffectsStartedSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindEffectsStarted, signal.Sequence, signal.OccurredAt)
}

func (signal EffectStartedSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindEffectStarted, signal.Sequence, signal.OccurredAt)
}

type EffectOutcome string

const (
	EffectOutcomeSucceeded EffectOutcome = "succeeded"
	EffectOutcomeFailed    EffectOutcome = "failed"
	EffectOutcomeUncertain EffectOutcome = "uncertain"
	EffectOutcomeCancelled EffectOutcome = "cancelled"
)

func (outcome EffectOutcome) Valid() bool {
	_, valid := outcome.state()
	return valid
}

func (outcome EffectOutcome) state() (EffectState, bool) {
	switch outcome {
	case EffectOutcomeSucceeded:
		return EffectStateSucceeded, true
	case EffectOutcomeFailed:
		return EffectStateFailed, true
	case EffectOutcomeUncertain:
		return EffectStateUncertain, true
	case EffectOutcomeCancelled:
		return EffectStateCancelled, true
	default:
		return "", false
	}
}

type EffectSettledSignal struct {
	Sequence   uint64
	OccurredAt int64
	EffectID   EffectID
	Outcome    EffectOutcome
	Receipt    *EffectReceipt
	Failure    *EffectFailure
}

type EffectSettlement struct {
	EffectID EffectID
	Outcome  EffectOutcome
	Receipt  *EffectReceipt
	Failure  *EffectFailure
}

// EffectsSettledSignal records the per-Effect outcomes returned for the
// current collection. Each settlement remains addressable by stable EffectID.
type EffectsSettledSignal struct {
	Sequence    uint64
	OccurredAt  int64
	Settlements []EffectSettlement
}

// EffectsSettledCompleteSignal records a successful Effect collection and
// completes its Run in the same durable decision. There is no recoverable
// external boundary between those two internal state changes.
type EffectsSettledCompleteSignal struct {
	Sequence    uint64
	OccurredAt  int64
	Settlements []EffectSettlement
}

func (signal EffectsSettledCompleteSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindEffectsSettledComplete, signal.Sequence, signal.OccurredAt)
}

func (signal EffectsSettledSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindEffectsSettled, signal.Sequence, signal.OccurredAt)
}

func (signal EffectSettledSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindEffectSettled, signal.Sequence, signal.OccurredAt)
}

type WaitSignal struct {
	Sequence   uint64
	OccurredAt int64
	Reason     WaitState
}

func (signal WaitSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindWait, signal.Sequence, signal.OccurredAt)
}

type ResumeSignal struct {
	Sequence   uint64
	OccurredAt int64
	Reason     WaitState
}

// RestartSignal starts a new attempt after an explicitly resumed failed Run.
// Cancellation and successful completion are immutable terminal decisions. It
// is distinct from ResumeSignal, which continues the same non-terminal wait.
type RestartSignal struct {
	Sequence   uint64
	OccurredAt int64
}

func (signal RestartSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindRestart, signal.Sequence, signal.OccurredAt)
}

func (signal ResumeSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindResume, signal.Sequence, signal.OccurredAt)
}

type ScheduleRetrySignal struct {
	Sequence   uint64
	OccurredAt int64
	ReadyAt    int64
}

func (signal ScheduleRetrySignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindScheduleRetry, signal.Sequence, signal.OccurredAt)
}

type RetryReadySignal struct {
	Sequence   uint64
	OccurredAt int64
}

// ProtocolCorrectionSignal records the single server-authored format repair
// allowed for a Run. It does not retry an external Effect and does not create a
// new attempt; it only consumes the Kernel-owned protocol correction budget.
type ProtocolCorrectionSignal struct {
	Sequence   uint64
	OccurredAt int64
}

func (signal ProtocolCorrectionSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindProtocolCorrection, signal.Sequence, signal.OccurredAt)
}

func (signal RetryReadySignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindRetryReady, signal.Sequence, signal.OccurredAt)
}

type CompleteSignal struct {
	Sequence     uint64
	OccurredAt   int64
	ResolvedWait WaitState
}

// ChildJoinSignal contains only the bounded aggregate read from durable child
// rows. Individual child outcomes remain physical facts and do not grow the
// parent Kernel JSON.
type ChildJoinSignal struct {
	Sequence   uint64
	OccurredAt int64
	Policy     SupervisionPolicy
	Progress   ChildJoinProgress
}

func (signal ChildJoinSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindChildJoin, signal.Sequence, signal.OccurredAt)
}

func (signal CompleteSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindComplete, signal.Sequence, signal.OccurredAt)
}

type FailSignal struct {
	Sequence   uint64
	OccurredAt int64
	Cause      EffectFailure
}

func (signal FailSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindFail, signal.Sequence, signal.OccurredAt)
}

// RequestCancellationSignal durably records the first stop request without
// claiming that executing Effects have already stopped. A later CancelSignal
// or TimeoutSignal must carry the exact same cause and request identity.
type RequestCancellationSignal struct {
	Sequence     uint64
	OccurredAt   int64
	Cause        EffectFailure
	Cancellation CancellationCause
}

func (signal RequestCancellationSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindRequestCancellation, signal.Sequence, signal.OccurredAt)
}

type CancelSignal struct {
	Sequence     uint64
	OccurredAt   int64
	Cause        EffectFailure
	Cancellation CancellationCause
}

type TimeoutSignal struct {
	Sequence     uint64
	OccurredAt   int64
	Cause        EffectFailure
	Cancellation CancellationCause
}

func (signal TimeoutSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindTimeout, signal.Sequence, signal.OccurredAt)
}

func (signal CancelSignal) kernelSignal() signalHeader {
	return newSignalHeader(SignalKindCancel, signal.Sequence, signal.OccurredAt)
}

// EffectRequest is a frozen description of work for Runtime. Kernel records it
// as prepared but never executes it.
type EffectRequest struct {
	ID             EffectID             `json:"id"`
	IdempotencyKey string               `json:"idempotency_key"`
	Kind           EffectKind           `json:"kind"`
	HandlerKey     string               `json:"handler_key"`
	HandlerVersion string               `json:"handler_version"`
	Compensates    EffectID             `json:"compensates,omitempty"`
	Operation      *EffectOperation     `json:"operation,omitempty"`
	Schedule       *EffectSchedule      `json:"schedule,omitempty"`
	CacheIdentity  *EffectCacheIdentity `json:"cache_identity,omitempty"`
	Price          *EffectPriceSnapshot `json:"price,omitempty"`
	Reservation    BudgetUsage          `json:"budget_reservation"`
	Input          InputSnapshot        `json:"input"`
}

func (request EffectRequest) Valid() bool {
	return stableSnapshotText(string(request.ID), 255) && stableSnapshotText(request.IdempotencyKey, 255) && request.Kind.Valid() && stableSnapshotText(request.HandlerKey, 128) && stableSnapshotText(request.HandlerVersion, 64) &&
		(request.Compensates == "" || request.Compensates != request.ID && stableSnapshotText(string(request.Compensates), 255)) &&
		(request.Operation == nil || request.Operation.Valid()) && (request.Schedule == nil || request.Schedule.Valid()) && (request.CacheIdentity == nil || request.CacheIdentity.Valid()) && (request.Price == nil || request.Price.Valid()) &&
		(request.CacheIdentity == nil || request.Schedule == nil || request.Schedule.Mutability() == EffectMutabilityRead) &&
		(request.Schedule == nil || request.Schedule.conflictPredecessor != request.ID && !containsEffectID(request.Schedule.dependencies, request.ID)) && request.Reservation.Valid() && request.Input.Valid()
}

func cloneEffectRequest(request EffectRequest) EffectRequest {
	request.Operation = cloneOptionalEffectOperation(request.Operation)
	request.Schedule = cloneOptionalEffectSchedule(request.Schedule)
	request.CacheIdentity = cloneOptionalEffectCacheIdentity(request.CacheIdentity)
	request.Price = cloneOptionalEffectPrice(request.Price)
	request.Input = request.Input.Clone()
	return request
}

func containsEffectID(values []EffectID, target EffectID) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (request EffectRequest) Clone() EffectRequest { return cloneEffectRequest(request) }

func (request EffectRequest) Equal(other EffectRequest) bool {
	return reflectEffectRequest(request, other)
}

type EffectSnapshot struct {
	request       EffectRequest
	attemptNumber uint32
	state         EffectState
	receipt       *EffectReceipt
	failure       *EffectFailure
}

type effectSnapshotWire struct {
	Request       EffectRequest  `json:"request"`
	AttemptNumber uint32         `json:"attempt_number"`
	State         EffectState    `json:"state"`
	Receipt       *EffectReceipt `json:"receipt,omitempty"`
	Failure       *EffectFailure `json:"failure,omitempty"`
}

func (effect EffectSnapshot) ID() EffectID           { return effect.request.ID }
func (effect EffectSnapshot) Kind() EffectKind       { return effect.request.Kind }
func (effect EffectSnapshot) AttemptNumber() uint32  { return effect.attemptNumber }
func (effect EffectSnapshot) State() EffectState     { return effect.state }
func (effect EffectSnapshot) Request() EffectRequest { return cloneEffectRequest(effect.request) }
func (effect EffectSnapshot) Receipt() *EffectReceipt {
	return cloneOptionalEffectReceipt(effect.receipt)
}
func (effect EffectSnapshot) Result() *InputSnapshot {
	if effect.receipt == nil {
		return nil
	}
	result := effect.receipt.Result()
	return &result
}
func (effect EffectSnapshot) Failure() *EffectFailure { return cloneEffectFailure(effect.failure) }
func (effect EffectSnapshot) Equal(other EffectSnapshot) bool {
	return reflectEffectSnapshot(effect, other)
}
func (effect EffectSnapshot) terminal() bool {
	return effect.state == EffectStateSucceeded || effect.state == EffectStateFailed || effect.state == EffectStateCancelled || effect.state == EffectStateCompensated || effect.state == EffectStateCompensationFailed
}
func (effect EffectSnapshot) unsettled() bool {
	return effect.state == EffectStateExecuting || effect.state == EffectStateCompensating || effect.state == EffectStateUncertain
}
func (effect EffectSnapshot) valid() bool {
	if !effect.request.Valid() || effect.attemptNumber == 0 || !effect.state.Valid() || effect.receipt != nil && !effect.receipt.Valid() || effect.failure != nil && !effect.failure.Valid() {
		return false
	}
	switch effect.state {
	case EffectStateSucceeded, EffectStateCompensated:
		return effect.receipt != nil && effect.failure == nil
	case EffectStateFailed, EffectStateCompensationFailed:
		return validFailureForOutcome(EffectOutcomeFailed, effect.failure)
	case EffectStateCancelled:
		return validFailureForOutcome(EffectOutcomeCancelled, effect.failure)
	case EffectStateUncertain:
		return validFailureForOutcome(EffectOutcomeUncertain, effect.failure)
	default:
		return effect.receipt == nil && effect.failure == nil
	}
}

func cloneOptionalSnapshot(snapshot *InputSnapshot) *InputSnapshot {
	if snapshot == nil {
		return nil
	}
	copyValue := *snapshot
	copyValue.payload = snapshot.Payload()
	return &copyValue
}

func cloneEffectSnapshot(effect EffectSnapshot) EffectSnapshot {
	effect.request = cloneEffectRequest(effect.request)
	effect.receipt = cloneOptionalEffectReceipt(effect.receipt)
	effect.failure = cloneEffectFailure(effect.failure)
	return effect
}

// State is immutable from outside this package. Accessors return copies for
// slices and snapshots, making repeated Advance calls safe and deterministic.
type State struct {
	runID               RunID
	retryPolicy         RetryPolicy
	budgetPolicy        BudgetPolicy
	budgetUsage         BudgetUsage
	budgetReserved      BudgetUsage
	status              RunState
	step                StepState
	attempt             AttemptState
	wait                WaitState
	sequence            uint64
	attemptNumber       uint32
	protocolCorrections uint32
	retryAt             int64
	updatedAt           int64
	failure             *EffectFailure
	cancellation        *CancellationCause
	effects             []EffectSnapshot
}

type stateWire struct {
	RunID               RunID                `json:"run_id"`
	RetryPolicy         RetryPolicy          `json:"retry_policy"`
	BudgetPolicy        BudgetPolicy         `json:"budget_policy"`
	BudgetUsage         BudgetUsage          `json:"budget_usage"`
	BudgetReserved      BudgetUsage          `json:"budget_reserved"`
	Status              RunState             `json:"status"`
	Step                StepState            `json:"step"`
	Attempt             AttemptState         `json:"attempt"`
	Wait                WaitState            `json:"wait"`
	Sequence            uint64               `json:"sequence"`
	AttemptNumber       uint32               `json:"attempt_number"`
	ProtocolCorrections uint32               `json:"protocol_corrections"`
	RetryAt             int64                `json:"retry_at_unix_milli,omitempty"`
	UpdatedAt           int64                `json:"updated_at_unix_milli"`
	Failure             *EffectFailure       `json:"failure,omitempty"`
	Cancellation        *CancellationCause   `json:"cancellation,omitempty"`
	Effects             []effectSnapshotWire `json:"effects,omitempty"`
}

func NewState(runID RunID) (State, error) {
	return NewStateWithRetryPolicy(runID, NoRetryPolicy())
}

func NewStateWithRetryPolicy(runID RunID, retryPolicy RetryPolicy) (State, error) {
	return NewStateWithPolicies(runID, retryPolicy, UnlimitedBudgetPolicy())
}

func NewStateWithPolicies(runID RunID, retryPolicy RetryPolicy, budgetPolicy BudgetPolicy) (State, error) {
	state := State{runID: runID, retryPolicy: retryPolicy, budgetPolicy: budgetPolicy, status: RunStateQueued, step: StepStatePending, attempt: AttemptStatePending, wait: WaitStateNone}
	if err := state.Validate(); err != nil {
		return State{}, err
	}
	return state, nil
}

func (state State) RunID() RunID                { return state.runID }
func (state State) RetryPolicy() RetryPolicy    { return state.retryPolicy }
func (state State) BudgetPolicy() BudgetPolicy  { return state.budgetPolicy }
func (state State) BudgetUsage() BudgetUsage    { return state.budgetUsage }
func (state State) BudgetReserved() BudgetUsage { return state.budgetReserved }
func (state State) Status() RunState            { return state.status }
func (state State) Step() StepState             { return state.step }
func (state State) Attempt() AttemptState       { return state.attempt }
func (state State) Wait() WaitState             { return state.wait }
func (state State) Sequence() uint64            { return state.sequence }
func (state State) AttemptNumber() uint32       { return state.attemptNumber }
func (state State) ProtocolCorrections() uint32 { return state.protocolCorrections }
func (state State) RetryAtUnixMilli() int64     { return state.retryAt }
func (state State) UpdatedAtUnixMilli() int64   { return state.updatedAt }
func (state State) Failure() *EffectFailure     { return cloneEffectFailure(state.failure) }
func (state State) Cancellation() *CancellationCause {
	return cloneCancellationCause(state.cancellation)
}
func (state State) Effects() []EffectSnapshot {
	return cloneEffectSnapshots(state.effects)
}

func (state State) Equal(other State) bool {
	if state.runID != other.runID || state.retryPolicy != other.retryPolicy || state.budgetPolicy.Spec() != other.budgetPolicy.Spec() || state.budgetUsage.Spec() != other.budgetUsage.Spec() || state.budgetReserved.Spec() != other.budgetReserved.Spec() || state.status != other.status || state.step != other.step || state.attempt != other.attempt || state.wait != other.wait || state.sequence != other.sequence || state.attemptNumber != other.attemptNumber || state.protocolCorrections != other.protocolCorrections || state.retryAt != other.retryAt || state.updatedAt != other.updatedAt || !reflectEffectFailure(state.failure, other.failure) || !reflectCancellationCause(state.cancellation, other.cancellation) || len(state.effects) != len(other.effects) {
		return false
	}
	for index := range state.effects {
		if !reflectEffectSnapshot(state.effects[index], other.effects[index]) {
			return false
		}
	}
	return true
}

func (state State) Clone() State {
	state.failure = cloneEffectFailure(state.failure)
	state.cancellation = cloneCancellationCause(state.cancellation)
	state.effects = cloneEffectSnapshots(state.effects)
	return state
}

func (state State) MarshalJSON() ([]byte, error) {
	if err := state.Validate(); err != nil {
		return nil, err
	}
	wire := stateWire{
		RunID: state.runID, RetryPolicy: state.retryPolicy, BudgetPolicy: state.budgetPolicy, BudgetUsage: state.budgetUsage, BudgetReserved: state.budgetReserved, Status: state.status, Step: state.step, Attempt: state.attempt,
		Wait: state.wait, Sequence: state.sequence, AttemptNumber: state.attemptNumber, ProtocolCorrections: state.protocolCorrections, RetryAt: state.retryAt, UpdatedAt: state.updatedAt, Failure: state.Failure(), Cancellation: state.Cancellation(),
		Effects: make([]effectSnapshotWire, len(state.effects)),
	}
	for index, effect := range state.effects {
		wire.Effects[index] = effectSnapshotWire{Request: effect.Request(), AttemptNumber: effect.attemptNumber, State: effect.state, Receipt: effect.Receipt(), Failure: effect.Failure()}
	}
	return json.Marshal(wire)
}

func (state *State) UnmarshalJSON(raw []byte) error {
	if state == nil {
		return ErrKernelStateInvalid
	}
	var wire stateWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode state: %v", ErrKernelStateInvalid, err)
	}
	decoded := State{
		runID: wire.RunID, retryPolicy: wire.RetryPolicy, budgetPolicy: wire.BudgetPolicy, budgetUsage: wire.BudgetUsage, budgetReserved: wire.BudgetReserved, status: wire.Status, step: wire.Step, attempt: wire.Attempt,
		wait: wire.Wait, sequence: wire.Sequence, attemptNumber: wire.AttemptNumber, protocolCorrections: wire.ProtocolCorrections, retryAt: wire.RetryAt, updatedAt: wire.UpdatedAt, failure: cloneEffectFailure(wire.Failure), cancellation: cloneCancellationCause(wire.Cancellation),
		effects: make([]EffectSnapshot, len(wire.Effects)),
	}
	for index, effect := range wire.Effects {
		decoded.effects[index] = EffectSnapshot{request: cloneEffectRequest(effect.Request), attemptNumber: effect.AttemptNumber, state: effect.State, receipt: cloneOptionalEffectReceipt(effect.Receipt), failure: cloneEffectFailure(effect.Failure)}
	}
	if err := decoded.Validate(); err != nil {
		return err
	}
	*state = decoded
	return nil
}

func cloneEffectSnapshots(values []EffectSnapshot) []EffectSnapshot {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]EffectSnapshot, len(values))
	for index, effect := range values {
		cloned[index] = cloneEffectSnapshot(effect)
	}
	return cloned
}

func (state State) Validate() error {
	if !stableSnapshotText(string(state.runID), 255) || !state.retryPolicy.Valid() || !state.budgetPolicy.Valid() || !state.budgetUsage.Valid() || !state.budgetReserved.Valid() || !state.status.Valid() || !state.step.Valid() || !state.attempt.Valid() || !state.wait.Valid() || state.protocolCorrections > 1 {
		return ErrKernelStateInvalid
	}
	if state.sequence == 0 && (state.updatedAt != 0 || state.attemptNumber != 0 || state.status != RunStateQueued) || state.sequence > 0 && state.updatedAt <= 0 {
		return ErrKernelStateInvalid
	}
	switch state.status {
	case RunStateQueued:
		if state.step != StepStatePending || state.attempt != AttemptStatePending || state.wait != WaitStateNone || state.attemptNumber != 0 || state.protocolCorrections != 0 || state.retryAt != 0 || len(state.effects) != 0 {
			return ErrKernelStateInvalid
		}
	case RunStateRunning:
		if state.step != StepStateRunning || state.attempt != AttemptStateRunning || state.wait != WaitStateNone || state.attemptNumber == 0 || state.retryAt != 0 {
			return ErrKernelStateInvalid
		}
	case RunStateWaiting:
		if state.step != StepStateWaiting || state.attempt != AttemptStateRunning && state.attempt != AttemptStateUncertain || state.wait == WaitStateNone || state.attemptNumber == 0 || state.retryAt != 0 {
			return ErrKernelStateInvalid
		}
	case RunStateRetryScheduled:
		if state.step != StepStateRunning || state.attempt != AttemptStateFailed || state.wait != WaitStateNone || state.attemptNumber == 0 || state.retryAt <= state.updatedAt {
			return ErrKernelStateInvalid
		}
	case RunStateCompleted:
		if state.step != StepStateSucceeded || state.attempt != AttemptStateSucceeded || state.wait != WaitStateNone || state.attemptNumber == 0 || state.retryAt != 0 || state.failure != nil || state.cancellation != nil {
			return ErrKernelStateInvalid
		}
	case RunStateFailed:
		if state.step != StepStateFailed || state.attempt != AttemptStateFailed || state.wait != WaitStateNone || state.attemptNumber == 0 || state.retryAt != 0 || !validFailureForRunState(state.status, state.failure) {
			return ErrKernelStateInvalid
		}
	case RunStateCancelled:
		if state.step != StepStateCancelled || state.attempt != AttemptStateCancelled && state.attempt != AttemptStateFailed || state.wait != WaitStateNone || state.retryAt != 0 || !validFailureForRunState(state.status, state.failure) {
			return ErrKernelStateInvalid
		}
	}
	if state.cancellation == nil {
		if !state.status.Terminal() && state.failure != nil || state.status == RunStateCancelled || state.status == RunStateFailed && state.failure != nil && state.failure.Class() == FailureClassDeadline {
			return ErrKernelStateInvalid
		}
	} else if state.failure == nil || !validCancellationFailure(*state.cancellation, *state.failure) {
		return ErrKernelStateInvalid
	} else if state.status == RunStateFailed && state.failure.Class() != FailureClassDeadline || state.status == RunStateCancelled && state.failure.Class() != FailureClassCanceled || state.status == RunStateCompleted {
		return ErrKernelStateInvalid
	}
	if state.status != RunStateWaiting && state.wait != WaitStateNone {
		return ErrKernelStateInvalid
	}
	seen := make(map[EffectID]bool, len(state.effects))
	idempotencyKeys := make(map[string]EffectRequest, len(state.effects))
	byID := make(map[EffectID]EffectSnapshot, len(state.effects))
	for _, effect := range state.effects {
		previous, reused := idempotencyKeys[effect.request.IdempotencyKey]
		if !effect.valid() || seen[effect.ID()] || reused && !validEffectRetry(previous, effect.request) {
			return ErrKernelStateInvalid
		}
		seen[effect.ID()] = true
		idempotencyKeys[effect.request.IdempotencyKey] = effect.request
		byID[effect.ID()] = effect
	}
	for _, effect := range state.effects {
		if effect.request.Compensates == "" {
			if effect.state == EffectStateCompensationPending || effect.state == EffectStateCompensating || effect.state == EffectStateCompensated || effect.state == EffectStateCompensationFailed {
				return ErrKernelStateInvalid
			}
			continue
		}
		parent, found := byID[effect.request.Compensates]
		if !found || parent.state != EffectStateSucceeded || effect.state != EffectStateCompensationPending && effect.state != EffectStateCompensating && effect.state != EffectStateCompensated && effect.state != EffectStateCompensationFailed && effect.state != EffectStateUncertain && effect.state != EffectStateCancelled {
			return ErrKernelStateInvalid
		}
	}
	usage, err := budgetUsageFromEffects(state.effects)
	if err != nil || usage.Spec() != state.budgetUsage.Spec() {
		return ErrKernelStateInvalid
	}
	reserved, err := budgetReservationsFromEffects(state.effects)
	if err != nil || reserved.Spec() != state.budgetReserved.Spec() {
		return ErrKernelStateInvalid
	}
	return nil
}

type Transition struct {
	Signal     SignalKind
	Sequence   uint64
	OccurredAt int64
	Before     State
	After      State
}

func (transition Transition) Clone() Transition {
	transition.Before = transition.Before.Clone()
	transition.After = transition.After.Clone()
	return transition
}

func (transition Transition) Validate() error {
	if !transition.Signal.Valid() || transition.Sequence == 0 || transition.OccurredAt <= 0 || transition.Before.Validate() != nil || transition.After.Validate() != nil {
		return ErrIllegalTransition
	}
	if transition.Before.runID != transition.After.runID || transition.Sequence != transition.After.sequence || transition.Before.sequence+1 != transition.After.sequence || transition.OccurredAt != transition.After.updatedAt {
		return ErrIllegalTransition
	}
	if !validStateTransition(transition.Before, transition.After, transition.Signal) {
		return ErrIllegalTransition
	}
	if !validSignalShape(transition.Before, transition.After, transition.Signal) {
		return ErrIllegalTransition
	}
	return nil
}

type Decision struct {
	Transition Transition
	Effects    []EffectRequest
}

func (decision Decision) Clone() Decision {
	decision.Transition = decision.Transition.Clone()
	decision.Effects = cloneEffectRequests(decision.Effects)
	return decision
}

func (decision Decision) Validate() error {
	if err := decision.Transition.Validate(); err != nil {
		return err
	}
	dispatch := decision.Transition.Signal == SignalKindDispatch || decision.Transition.Signal == SignalKindDispatchStarted
	if !dispatch && len(decision.Effects) != 0 || dispatch && len(decision.Effects) == 0 {
		return ErrIllegalTransition
	}
	if !validEffectDelta(decision.Transition.Before.effects, decision.Transition.After.effects, decision.Transition.Signal, decision.Effects) {
		return ErrIllegalTransition
	}
	return nil
}

func (decision Decision) Digest() (Digest, error) {
	if err := decision.Validate(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(decision)
	if err != nil {
		return "", err
	}
	return NewDigest(raw), nil
}

func reflectEffectRequest(left, right EffectRequest) bool {
	if left.ID != right.ID || left.IdempotencyKey != right.IdempotencyKey || left.Kind != right.Kind || left.HandlerKey != right.HandlerKey || left.HandlerVersion != right.HandlerVersion || left.Compensates != right.Compensates || left.Reservation.Spec() != right.Reservation.Spec() || left.Input.Digest() != right.Input.Digest() || left.Input.Contract() != right.Input.Contract() || left.Input.Version() != right.Input.Version() {
		return false
	}
	if left.Schedule == nil || right.Schedule == nil {
		if left.Schedule != nil || right.Schedule != nil {
			return false
		}
	} else if !left.Schedule.Equal(*right.Schedule) {
		return false
	}
	if left.CacheIdentity == nil || right.CacheIdentity == nil {
		if left.CacheIdentity != nil || right.CacheIdentity != nil {
			return false
		}
	} else if !left.CacheIdentity.Equal(*right.CacheIdentity) {
		return false
	}
	if left.Price == nil || right.Price == nil {
		if left.Price != nil || right.Price != nil {
			return false
		}
	} else if !left.Price.Equal(*right.Price) {
		return false
	}
	if left.Operation == nil || right.Operation == nil {
		return left.Operation == nil && right.Operation == nil
	}
	return left.Operation.Equal(*right.Operation)
}

// validEffectRetry permits one external idempotency key to span durable
// attempts of the same immutable product operation. A retry gets a new
// EffectID and operation attempt, while every fact that defines the work stays
// frozen. This keeps provider deduplication stable without allowing unrelated
// Effects to alias the same key.
func validEffectRetry(previous, current EffectRequest) bool {
	if previous.Operation == nil || current.Operation == nil ||
		previous.IdempotencyKey != current.IdempotencyKey || previous.Kind != current.Kind ||
		previous.HandlerKey != current.HandlerKey || previous.HandlerVersion != current.HandlerVersion ||
		previous.Compensates != current.Compensates || previous.Reservation.Spec() != current.Reservation.Spec() ||
		previous.Input.Digest() != current.Input.Digest() || previous.Input.Contract() != current.Input.Contract() || previous.Input.Version() != current.Input.Version() {
		return false
	}
	if previous.Schedule == nil || current.Schedule == nil {
		if previous.Schedule != nil || current.Schedule != nil {
			return false
		}
	} else if previous.Schedule.Mutability() != current.Schedule.Mutability() || previous.Schedule.ConflictKey() != current.Schedule.ConflictKey() {
		return false
	}
	if previous.CacheIdentity == nil || current.CacheIdentity == nil {
		if previous.CacheIdentity != nil || current.CacheIdentity != nil {
			return false
		}
	} else if !previous.CacheIdentity.Equal(*current.CacheIdentity) {
		return false
	}
	if previous.Price == nil || current.Price == nil {
		if previous.Price != nil || current.Price != nil {
			return false
		}
	} else if !previous.Price.Equal(*current.Price) {
		return false
	}
	left, right := previous.Operation, current.Operation
	return left.Scope() == right.Scope() && left.Kind() == right.Kind() && left.RunAttempt() == right.RunAttempt() &&
		left.Step() == right.Step() && right.Attempt() > left.Attempt()
}

func reflectEffectFailure(left, right *EffectFailure) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func reflectCancellationCause(left, right *CancellationCause) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	return left.Equal(*right)
}

func reflectEffectSnapshot(left, right EffectSnapshot) bool {
	if !reflectEffectRequest(left.request, right.request) || left.attemptNumber != right.attemptNumber || left.state != right.state {
		return false
	}
	if !reflectEffectFailure(left.failure, right.failure) {
		return false
	}
	if left.receipt == nil || right.receipt == nil {
		return left.receipt == nil && right.receipt == nil
	}
	return left.receipt.Equal(*right.receipt)
}

func sameRunPosition(left, right State) bool {
	return left.status == right.status && left.step == right.step && left.attempt == right.attempt && left.wait == right.wait && left.attemptNumber == right.attemptNumber && left.retryAt == right.retryAt
}

func validSignalShape(before, after State, signal SignalKind) bool {
	switch signal {
	case SignalKindStart:
		return before.status == RunStateQueued && after.status == RunStateRunning && after.step == StepStateRunning && after.attempt == AttemptStateRunning && after.wait == WaitStateNone && after.attemptNumber == 1
	case SignalKindDispatch, SignalKindDispatchStarted, SignalKindEffectStarted, SignalKindEffectsStarted:
		return sameRunPosition(before, after) && after.status == RunStateRunning
	case SignalKindEffectSettled, SignalKindEffectsSettled:
		if sameRunPosition(before, after) {
			return before.status == RunStateRunning || before.status == RunStateWaiting
		}
		enteredReconciliation := before.status == RunStateRunning && before.step == StepStateRunning && before.attempt == AttemptStateRunning && before.wait == WaitStateNone &&
			after.status == RunStateWaiting && after.step == StepStateWaiting && after.attempt == AttemptStateUncertain && after.wait == WaitStateReconciliation && before.attemptNumber == after.attemptNumber
		leftReconciliation := before.status == RunStateWaiting && before.step == StepStateWaiting && before.attempt == AttemptStateUncertain && before.wait == WaitStateReconciliation &&
			after.status == RunStateRunning && after.step == StepStateRunning && after.attempt == AttemptStateRunning && after.wait == WaitStateNone && before.attemptNumber == after.attemptNumber
		return enteredReconciliation || leftReconciliation
	case SignalKindEffectsSettledComplete:
		return before.status == RunStateRunning && before.step == StepStateRunning && before.attempt == AttemptStateRunning && before.wait == WaitStateNone &&
			after.status == RunStateCompleted && after.step == StepStateSucceeded && after.attempt == AttemptStateSucceeded && after.wait == WaitStateNone &&
			before.attemptNumber == after.attemptNumber
	case SignalKindWait:
		ordinary := before.attempt == AttemptStateRunning && after.attempt == AttemptStateRunning && after.wait != WaitStateNone && after.wait != WaitStateReconciliation
		reconciliation := before.attempt == AttemptStateRunning && after.attempt == AttemptStateUncertain && after.wait == WaitStateReconciliation
		return before.status == RunStateRunning && after.status == RunStateWaiting && before.attemptNumber == after.attemptNumber && (ordinary || reconciliation)
	case SignalKindResume:
		ordinary := before.attempt == AttemptStateRunning && before.wait != WaitStateNone && before.wait != WaitStateReconciliation
		reconciliation := before.attempt == AttemptStateUncertain && before.wait == WaitStateReconciliation
		return before.status == RunStateWaiting && after.status == RunStateRunning && after.attempt == AttemptStateRunning && after.wait == WaitStateNone && before.attemptNumber == after.attemptNumber && (ordinary || reconciliation)
	case SignalKindRestart:
		return before.status == RunStateFailed && after.status == RunStateRunning &&
			after.step == StepStateRunning && after.attempt == AttemptStateRunning && after.wait == WaitStateNone && after.failure == nil &&
			after.attemptNumber == before.attemptNumber+1
	case SignalKindScheduleRetry:
		return before.status == RunStateRunning && after.status == RunStateRetryScheduled && before.attempt == AttemptStateRunning && after.attempt == AttemptStateFailed && before.attemptNumber == after.attemptNumber && before.retryAt == 0 && after.retryAt > after.updatedAt
	case SignalKindRetryReady:
		return before.status == RunStateRetryScheduled && after.status == RunStateRunning && before.attempt == AttemptStateFailed && after.attempt == AttemptStateRunning && after.attemptNumber == before.attemptNumber+1 && before.retryAt > 0 && after.retryAt == 0
	case SignalKindProtocolCorrection:
		return sameRunPosition(before, after) && before.status == RunStateRunning && after.protocolCorrections == before.protocolCorrections+1 && after.protocolCorrections == 1
	case SignalKindChildJoin:
		running := before.status == RunStateRunning && before.step == StepStateRunning && before.attempt == AttemptStateRunning && before.wait == WaitStateNone
		waiting := before.status == RunStateWaiting && before.step == StepStateWaiting && before.attempt == AttemptStateRunning && before.wait == WaitStateChildren
		if !running && !waiting || before.attemptNumber != after.attemptNumber {
			return false
		}
		stillWaiting := after.status == RunStateWaiting && after.step == StepStateWaiting && after.attempt == AttemptStateRunning && after.wait == WaitStateChildren
		completed := after.status == RunStateCompleted && after.step == StepStateSucceeded && after.attempt == AttemptStateSucceeded && after.wait == WaitStateNone
		failed := after.status == RunStateFailed && after.step == StepStateFailed && after.attempt == AttemptStateFailed && after.wait == WaitStateNone
		return stillWaiting || completed || failed
	case SignalKindComplete:
		return (before.status == RunStateRunning || before.status == RunStateWaiting) && after.status == RunStateCompleted && after.step == StepStateSucceeded && after.attempt == AttemptStateSucceeded && after.wait == WaitStateNone && before.attemptNumber == after.attemptNumber
	case SignalKindFail:
		return (before.status == RunStateRunning || before.status == RunStateWaiting) && after.status == RunStateFailed && after.step == StepStateFailed && after.attempt == AttemptStateFailed && before.attemptNumber == after.attemptNumber
	case SignalKindRequestCancellation:
		return sameRunPosition(before, after) && before.cancellation == nil && after.cancellation != nil && after.failure != nil
	case SignalKindCancel:
		return !before.status.Terminal() && after.status == RunStateCancelled && after.step == StepStateCancelled && before.attemptNumber == after.attemptNumber
	case SignalKindTimeout:
		return (before.status == RunStateRunning || before.status == RunStateWaiting || before.status == RunStateRetryScheduled) && after.status == RunStateFailed && after.step == StepStateFailed && after.attempt == AttemptStateFailed && before.attemptNumber == after.attemptNumber
	default:
		return false
	}
}

func validEffectDelta(before, after []EffectSnapshot, signal SignalKind, requests []EffectRequest) bool {
	beforeByID := make(map[EffectID]EffectSnapshot, len(before))
	for _, effect := range before {
		beforeByID[effect.ID()] = effect
	}
	afterByID := make(map[EffectID]EffectSnapshot, len(after))
	for _, effect := range after {
		afterByID[effect.ID()] = effect
	}
	if signal == SignalKindDispatch || signal == SignalKindDispatchStarted {
		if len(after) != len(before)+len(requests) {
			return false
		}
		for id, existing := range beforeByID {
			if candidate, found := afterByID[id]; !found || !reflectEffectSnapshot(existing, candidate) {
				return false
			}
		}
		seenKeys := make(map[string]bool, len(requests))
		for _, request := range requests {
			effect, found := afterByID[request.ID]
			expected := EffectStatePrepared
			if signal == SignalKindDispatchStarted {
				expected = EffectStateExecuting
			}
			if request.Compensates != "" {
				parent, parentFound := beforeByID[request.Compensates]
				if !parentFound || parent.state != EffectStateSucceeded {
					return false
				}
				expected = EffectStateCompensationPending
				if signal == SignalKindDispatchStarted {
					expected = EffectStateCompensating
				}
			}
			if !request.Valid() || beforeByID[request.ID].valid() || !found || effect.state != expected || effect.receipt != nil || !reflectEffectRequest(effect.request, request) || seenKeys[request.IdempotencyKey] {
				return false
			}
			seenKeys[request.IdempotencyKey] = true
		}
		return true
	}
	if len(before) != len(after) {
		return false
	}
	changed := 0
	for id, previous := range beforeByID {
		current, found := afterByID[id]
		if !found || !reflectEffectRequest(previous.request, current.request) {
			return false
		}
		if reflectEffectSnapshot(previous, current) {
			continue
		}
		changed++
		switch signal {
		case SignalKindEffectStarted, SignalKindEffectsStarted:
			validStart := previous.state == EffectStatePrepared && current.state == EffectStateExecuting || previous.state == EffectStateCompensationPending && current.state == EffectStateCompensating
			if !validStart || current.receipt != nil {
				return false
			}
		case SignalKindEffectSettled, SignalKindEffectsSettled, SignalKindEffectsSettledComplete:
			if !previous.state.CanTransition(current.state) {
				return false
			}
		case SignalKindCancel:
			if previous.state != EffectStatePrepared && previous.state != EffectStateCompensationPending && previous.state != EffectStateUncertain || current.state != EffectStateCancelled || current.receipt != nil {
				return false
			}
		case SignalKindFail:
			if previous.state != EffectStateUncertain || current.state != EffectStateFailed || current.receipt != nil {
				return false
			}
		default:
			return false
		}
	}
	switch signal {
	case SignalKindEffectStarted, SignalKindEffectSettled:
		return changed == 1
	case SignalKindEffectsStarted, SignalKindEffectsSettled, SignalKindEffectsSettledComplete:
		return changed > 0
	case SignalKindCancel, SignalKindFail:
		return true
	default:
		return changed == 0
	}
}

func (kernel *StateMachineKernel) Advance(current State, signal Signal) (Decision, error) {
	if kernel == nil || signal == nil {
		return Decision{}, ErrSignalInvalid
	}
	if err := current.Validate(); err != nil {
		return Decision{}, err
	}
	header := signal.kernelSignal()
	if err := header.validFor(current); err != nil {
		return Decision{}, err
	}
	next := current.Clone()
	requests := []EffectRequest(nil)
	var err error
	switch value := signal.(type) {
	case StartSignal:
		err = advanceStart(&next)
	case DispatchSignal:
		requests, err = advanceDispatch(&next, value.Requests)
	case DispatchStartedSignal:
		requests, err = advanceDispatchStarted(&next, value.Requests)
	case EffectStartedSignal:
		err = advanceEffectStarted(&next, value.EffectID)
	case EffectsStartedSignal:
		err = advanceEffectsStarted(&next, value.EffectIDs)
	case EffectSettledSignal:
		err = advanceEffectSettled(&next, value)
	case EffectsSettledSignal:
		err = advanceEffectsSettled(&next, value.Settlements)
	case EffectsSettledCompleteSignal:
		if err = advanceEffectsSettled(&next, value.Settlements); err == nil {
			err = advanceComplete(&next, WaitStateNone)
		}
	case WaitSignal:
		err = advanceWait(&next, value.Reason)
	case ResumeSignal:
		err = advanceResume(&next, value.Reason)
	case RestartSignal:
		err = advanceRestart(&next)
	case ScheduleRetrySignal:
		err = advanceScheduleRetry(&next, value.ReadyAt)
	case RetryReadySignal:
		err = advanceRetryReady(&next, value.OccurredAt)
	case ProtocolCorrectionSignal:
		err = advanceProtocolCorrection(&next)
	case ChildJoinSignal:
		err = advanceChildJoin(&next, value.Policy, value.Progress)
	case CompleteSignal:
		err = advanceComplete(&next, value.ResolvedWait)
	case FailSignal:
		err = advanceFail(&next, value.Cause, nil)
	case RequestCancellationSignal:
		if value.Cancellation.RequestedAtUnixMilli() > value.OccurredAt {
			err = ErrSignalInvalid
		} else {
			err = advanceRequestCancellation(&next, value.Cause, value.Cancellation)
		}
	case CancelSignal:
		if value.Cancellation.RequestedAtUnixMilli() > value.OccurredAt {
			err = ErrSignalInvalid
		} else {
			err = advanceCancel(&next, value.Cause, value.Cancellation)
		}
	case TimeoutSignal:
		if value.Cancellation.RequestedAtUnixMilli() > value.OccurredAt {
			err = ErrSignalInvalid
		} else {
			err = advanceTimeout(&next, value.Cause, value.Cancellation)
		}
	default:
		err = ErrSignalInvalid
	}
	if err != nil {
		return Decision{}, err
	}
	next.sequence, next.updatedAt = header.sequence, header.occurredAt
	if err = next.Validate(); err != nil {
		return Decision{}, fmt.Errorf("%w: %v", ErrIllegalTransition, err)
	}
	// Advance already validated both immutable endpoint States. Validate the
	// transition-specific delta directly instead of calling Decision.Validate,
	// which would hash every Effect payload in both States a second time.
	// External Decisions still use the full validation path at persistence and
	// API boundaries.
	if current.runID != next.runID ||
		current.sequence+1 != next.sequence ||
		next.sequence != header.sequence ||
		next.updatedAt != header.occurredAt ||
		!validStateTransition(current, next, header.kind) ||
		!validSignalShape(current, next, header.kind) ||
		!validEffectDelta(current.effects, next.effects, header.kind, requests) {
		return Decision{}, ErrIllegalTransition
	}
	return Decision{
		// State has no exported mutators. next already owns a deep copy of the
		// current Effect collection, so another pair of full State clones would
		// only add O(n) allocations without strengthening immutability.
		Transition: Transition{Signal: header.kind, Sequence: header.sequence, OccurredAt: header.occurredAt, Before: current, After: next},
		Effects:    requests,
	}, nil
}

func validStateTransition(before, after State, signal SignalKind) bool {
	if signal != SignalKindProtocolCorrection && before.protocolCorrections != after.protocolCorrections {
		return false
	}
	if signal == SignalKindRestart {
		return before.status == RunStateFailed && after.status == RunStateRunning &&
			after.step == StepStateRunning && after.attempt == AttemptStateRunning && after.wait == WaitStateNone &&
			after.attemptNumber == before.attemptNumber+1
	}
	if before.status != after.status && !before.status.CanTransition(after.status) {
		return false
	}
	if before.step != after.step && !before.step.CanTransition(after.step) {
		return false
	}
	if before.attempt == after.attempt {
		return true
	}
	if signal == SignalKindRetryReady {
		return before.attempt == AttemptStateFailed && after.attempt == AttemptStateRunning && after.attemptNumber == before.attemptNumber+1
	}
	return before.attempt.CanTransition(after.attempt)
}

func advanceStart(state *State) error {
	if state.status != RunStateQueued || state.step != StepStatePending || state.attempt != AttemptStatePending || state.cancellation != nil {
		return ErrIllegalTransition
	}
	state.status, state.step, state.attempt, state.attemptNumber = RunStateRunning, StepStateRunning, AttemptStateRunning, 1
	return nil
}

func advanceDispatch(state *State, requests []EffectRequest) ([]EffectRequest, error) {
	if state.status != RunStateRunning || state.step != StepStateRunning || state.attempt != AttemptStateRunning || state.cancellation != nil || len(requests) == 0 {
		return nil, ErrIllegalTransition
	}
	seen := make(map[EffectID]bool, len(state.effects)+len(requests))
	existing := make(map[EffectID]EffectSnapshot, len(state.effects))
	for _, effect := range state.effects {
		seen[effect.ID()] = true
		existing[effect.ID()] = effect
	}
	cloned := make([]EffectRequest, len(requests))
	for index, request := range requests {
		if !request.Valid() || seen[request.ID] {
			return nil, ErrSignalInvalid
		}
		stateValue := EffectStatePrepared
		if request.Compensates != "" {
			parent, found := existing[request.Compensates]
			if !found || parent.state != EffectStateSucceeded {
				return nil, ErrIllegalTransition
			}
			stateValue = EffectStateCompensationPending
		}
		seen[request.ID] = true
		cloned[index] = cloneEffectRequest(request)
		state.effects = append(state.effects, EffectSnapshot{request: cloneEffectRequest(request), attemptNumber: state.attemptNumber, state: stateValue})
	}
	if err := validateKernelEffectDAG(state.effects, cloned); err != nil {
		return nil, err
	}
	if allEffectRequestsScheduled(cloned) {
		if _, err := NewEffectDAG(cloned); err != nil {
			return nil, err
		}
	}
	reserved, err := budgetReservationsFromEffects(state.effects)
	if err != nil {
		return nil, err
	}
	if _, err = state.budgetPolicy.Reserve(state.budgetUsage, reserved); err != nil {
		return nil, err
	}
	state.budgetReserved = reserved
	return cloned, nil
}

func advanceDispatchStarted(state *State, requests []EffectRequest) ([]EffectRequest, error) {
	cloned, err := advanceDispatch(state, requests)
	if err != nil {
		return nil, err
	}
	ids := make([]EffectID, len(cloned))
	for index := range cloned {
		ids[index] = cloned[index].ID
	}
	if err = advanceEffectsStarted(state, ids); err != nil {
		return nil, err
	}
	return cloned, nil
}

func allEffectRequestsScheduled(requests []EffectRequest) bool {
	for _, request := range requests {
		if request.Schedule == nil {
			return false
		}
	}
	return len(requests) > 0
}

func validateKernelEffectDAG(effects []EffectSnapshot, dispatched []EffectRequest) error {
	byID := make(map[EffectID]EffectSnapshot, len(effects))
	dispatchedIDs := make(map[EffectID]struct{}, len(dispatched))
	for _, request := range dispatched {
		dispatchedIDs[request.ID] = struct{}{}
	}
	for _, effect := range effects {
		byID[effect.ID()] = effect
	}
	for _, request := range dispatched {
		if request.CacheIdentity != nil && (request.Schedule == nil || request.Schedule.Mutability() != EffectMutabilityRead) {
			return fmt.Errorf("%w: cacheable Effect %q has no explicit read schedule", ErrSignalInvalid, request.ID)
		}
		if request.Schedule == nil {
			continue
		}
		for _, dependencyID := range request.Schedule.Dependencies() {
			dependency, exists := byID[dependencyID]
			if !exists {
				return fmt.Errorf("%w: Effect %q dependency %q is unknown", ErrSignalInvalid, request.ID, dependencyID)
			}
			if _, inCurrentDecision := dispatchedIDs[dependencyID]; !inCurrentDecision && dependency.State() != EffectStateSucceeded && dependency.State() != EffectStateCompensated {
				return fmt.Errorf("%w: Effect %q dependency %q is not settled successfully", ErrIllegalTransition, request.ID, dependencyID)
			}
		}
		if predecessor := request.Schedule.ConflictPredecessor(); predecessor != "" {
			dependency, exists := byID[predecessor]
			if !exists {
				return fmt.Errorf("%w: Effect %q conflict predecessor %q is unknown", ErrSignalInvalid, request.ID, predecessor)
			}
			if _, inCurrentDecision := dispatchedIDs[predecessor]; !inCurrentDecision && dependency.State() != EffectStateSucceeded && dependency.State() != EffectStateCompensated {
				return fmt.Errorf("%w: Effect %q conflict predecessor %q is not settled successfully", ErrIllegalTransition, request.ID, predecessor)
			}
		}
	}

	visiting := make(map[EffectID]uint8, len(effects))
	var visit func(EffectID) error
	visit = func(id EffectID) error {
		switch visiting[id] {
		case 1:
			return fmt.Errorf("%w: Effect dependency cycle at %q", ErrSignalInvalid, id)
		case 2:
			return nil
		}
		visiting[id] = 1
		effect := byID[id]
		if schedule := effect.Request().Schedule; schedule != nil {
			for _, dependencyID := range schedule.Dependencies() {
				if err := visit(dependencyID); err != nil {
					return err
				}
			}
			if predecessor := schedule.ConflictPredecessor(); predecessor != "" {
				if err := visit(predecessor); err != nil {
					return err
				}
			}
		}
		visiting[id] = 2
		return nil
	}
	for _, request := range dispatched {
		if err := visit(request.ID); err != nil {
			return err
		}
	}
	return nil
}

func cloneEffectRequests(values []EffectRequest) []EffectRequest {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]EffectRequest, len(values))
	for index, request := range values {
		cloned[index] = cloneEffectRequest(request)
	}
	return cloned
}

func effectIndex(state *State, id EffectID) (int, error) {
	if !stableSnapshotText(string(id), 255) {
		return -1, ErrSignalInvalid
	}
	for index := range state.effects {
		if state.effects[index].ID() == id {
			return index, nil
		}
	}
	return -1, ErrEffectNotFound
}

func advanceEffectStarted(state *State, id EffectID) error {
	return advanceEffectsStarted(state, []EffectID{id})
}

func advanceEffectsStarted(state *State, ids []EffectID) error {
	if state.status != RunStateRunning || state.cancellation != nil {
		return ErrIllegalTransition
	}
	if len(ids) == 0 {
		return ErrSignalInvalid
	}
	indexes := make([]int, len(ids))
	seen := make(map[EffectID]bool, len(ids))
	for position, id := range ids {
		if seen[id] {
			return ErrSignalInvalid
		}
		seen[id] = true
		index, err := effectIndex(state, id)
		if err != nil {
			return err
		}
		next := EffectStateExecuting
		if state.effects[index].request.Compensates != "" {
			next = EffectStateCompensating
		}
		if !state.effects[index].state.CanTransition(next) {
			return ErrIllegalTransition
		}
		indexes[position] = index
	}
	for _, index := range indexes {
		if state.effects[index].request.Compensates != "" {
			state.effects[index].state = EffectStateCompensating
		} else {
			state.effects[index].state = EffectStateExecuting
		}
	}
	return nil
}

func advanceEffectSettled(state *State, signal EffectSettledSignal) error {
	return advanceEffectsSettled(state, []EffectSettlement{{EffectID: signal.EffectID, Outcome: signal.Outcome, Receipt: signal.Receipt, Failure: signal.Failure}})
}

func advanceEffectsSettled(state *State, settlements []EffectSettlement) error {
	if len(settlements) == 0 || state.status != RunStateRunning && (state.status != RunStateWaiting || state.wait != WaitStateReconciliation) {
		return ErrIllegalTransition
	}
	type update struct {
		index   int
		state   EffectState
		receipt *EffectReceipt
		failure *EffectFailure
	}
	updates := make([]update, len(settlements))
	seen := make(map[EffectID]bool, len(settlements))
	for position, settlement := range settlements {
		if seen[settlement.EffectID] {
			return ErrSignalInvalid
		}
		seen[settlement.EffectID] = true
		nextEffectState, valid := settlement.Outcome.state()
		if !valid || settlement.Receipt != nil && !settlement.Receipt.Valid() || settlement.Outcome == EffectOutcomeSucceeded && settlement.Receipt == nil || !validFailureForOutcome(settlement.Outcome, settlement.Failure) {
			return ErrSignalInvalid
		}
		index, err := effectIndex(state, settlement.EffectID)
		if err != nil {
			return err
		}
		currentEffectState := state.effects[index].state
		if currentEffectState == EffectStateUncertain && settlement.Outcome == EffectOutcomeUncertain {
			return ErrIllegalTransition
		}
		if state.effects[index].request.Compensates != "" {
			switch settlement.Outcome {
			case EffectOutcomeSucceeded:
				nextEffectState = EffectStateCompensated
			case EffectOutcomeFailed, EffectOutcomeCancelled:
				nextEffectState = EffectStateCompensationFailed
			}
		}
		if !currentEffectState.CanTransition(nextEffectState) {
			return ErrIllegalTransition
		}
		updates[position] = update{index: index, state: nextEffectState, receipt: cloneOptionalEffectReceipt(settlement.Receipt), failure: cloneEffectFailure(settlement.Failure)}
	}
	for _, value := range updates {
		state.effects[value.index].state = value.state
		state.effects[value.index].receipt = value.receipt
		state.effects[value.index].failure = value.failure
	}
	usage, err := budgetUsageFromEffects(state.effects)
	if err != nil {
		return err
	}
	state.budgetUsage = usage
	reserved, err := budgetReservationsFromEffects(state.effects)
	if err != nil {
		return err
	}
	state.budgetReserved = reserved
	if hasUncertainEffects(*state) {
		state.status, state.step, state.attempt, state.wait = RunStateWaiting, StepStateWaiting, AttemptStateUncertain, WaitStateReconciliation
	} else if state.status == RunStateWaiting {
		state.status, state.step, state.attempt, state.wait = RunStateRunning, StepStateRunning, AttemptStateRunning, WaitStateNone
	}
	return nil
}

func budgetUsageFromEffects(effects []EffectSnapshot) (BudgetUsage, error) {
	spec := BudgetUsageSpec{}
	for _, effect := range effects {
		receipt := effect.Receipt()
		if receipt == nil {
			continue
		}
		usage := receipt.Usage()
		if usage == nil {
			continue
		}
		charge, err := NewBudgetUsage(BudgetUsageSpec{
			Steps: usage.Steps(), ModelAttempts: usage.ModelAttempts(), ToolCalls: usage.ToolCalls(),
			InputTokens: usage.InputTokens(), OutputTokens: usage.OutputTokens(), CostMicros: usage.CostMicros(), CostUnits: usage.CostUnits(),
			DurationMilliseconds: usage.DurationMilliseconds(), DelegatedCostUnits: usage.DelegatedCostUnits(),
		})
		if err != nil {
			return BudgetUsage{}, err
		}
		if err = addBudgetUsageSpec(&spec, charge); err != nil {
			return BudgetUsage{}, err
		}
	}
	return NewBudgetUsage(spec)
}

func budgetReservationsFromEffects(effects []EffectSnapshot) (BudgetUsage, error) {
	spec := BudgetUsageSpec{}
	for _, effect := range effects {
		active := effect.state == EffectStatePrepared || effect.state == EffectStateExecuting || effect.state == EffectStateCompensationPending || effect.state == EffectStateCompensating || effect.state == EffectStateUncertain && effect.receipt == nil
		if !active {
			continue
		}
		if err := addBudgetUsageSpec(&spec, effect.request.Reservation); err != nil {
			return BudgetUsage{}, err
		}
	}
	return NewBudgetUsage(spec)
}

func addBudgetUsageSpec(spec *BudgetUsageSpec, charge BudgetUsage) error {
	if spec == nil || !charge.Valid() {
		return ErrBudgetUsageInvalid
	}
	var err error
	if spec.Steps, err = AddBudgetValue(spec.Steps, charge.Steps(), BudgetDimensionSteps); err != nil {
		return err
	}
	if spec.ModelAttempts, err = AddBudgetValue(spec.ModelAttempts, charge.ModelAttempts(), BudgetDimensionModelAttempts); err != nil {
		return err
	}
	if spec.ToolCalls, err = AddBudgetValue(spec.ToolCalls, charge.ToolCalls(), BudgetDimensionToolCalls); err != nil {
		return err
	}
	if spec.InputTokens, err = AddBudgetValue(spec.InputTokens, charge.InputTokens(), BudgetDimensionInputTokens); err != nil {
		return err
	}
	if spec.OutputTokens, err = AddBudgetValue(spec.OutputTokens, charge.OutputTokens(), BudgetDimensionOutputTokens); err != nil {
		return err
	}
	if spec.CostMicros, err = AddBudgetValue(spec.CostMicros, charge.CostMicros(), BudgetDimensionCostMicros); err != nil {
		return err
	}
	if spec.CostUnits, err = AddBudgetValue(spec.CostUnits, charge.CostUnits(), BudgetDimensionCostUnits); err != nil {
		return err
	}
	if spec.DurationMilliseconds, err = AddBudgetValue(spec.DurationMilliseconds, charge.DurationMilliseconds(), BudgetDimensionDurationMillis); err != nil {
		return err
	}
	if spec.DelegatedCostUnits, err = AddBudgetValue(spec.DelegatedCostUnits, charge.DelegatedCostUnits(), BudgetDimensionDelegatedCostUnits); err != nil {
		return err
	}
	return nil
}

func hasUncertainEffects(state State) bool {
	for _, effect := range state.effects {
		if effect.state == EffectStateUncertain {
			return true
		}
	}
	return false
}

func advanceWait(state *State, reason WaitState) error {
	if state.status != RunStateRunning || state.step != StepStateRunning || state.attempt != AttemptStateRunning || state.cancellation != nil || reason == WaitStateNone || !reason.Valid() {
		return ErrIllegalTransition
	}
	state.status, state.step, state.wait = RunStateWaiting, StepStateWaiting, reason
	if reason == WaitStateReconciliation {
		state.attempt = AttemptStateUncertain
	}
	return nil
}

func advanceResume(state *State, reason WaitState) error {
	if state.status != RunStateWaiting || state.step != StepStateWaiting || reason == WaitStateNone || state.wait != reason ||
		state.cancellation != nil || (reason == WaitStateReconciliation && state.attempt != AttemptStateUncertain) || (reason != WaitStateReconciliation && state.attempt != AttemptStateRunning) {
		return ErrIllegalTransition
	}
	state.status, state.step, state.attempt, state.wait = RunStateRunning, StepStateRunning, AttemptStateRunning, WaitStateNone
	return nil
}

func advanceRestart(state *State) error {
	if state.status != RunStateFailed || hasUnsettledOrPreparedEffects(*state) {
		return ErrIllegalTransition
	}
	state.status, state.step, state.attempt, state.wait = RunStateRunning, StepStateRunning, AttemptStateRunning, WaitStateNone
	state.attemptNumber++
	state.failure = nil
	state.cancellation = nil
	return nil
}

func advanceScheduleRetry(state *State, readyAt int64) error {
	if state.status != RunStateRunning || state.step != StepStateRunning || state.attempt != AttemptStateRunning || state.cancellation != nil || hasUnsettledEffects(*state) || readyAt <= state.updatedAt {
		return ErrEffectUnsettled
	}
	state.status, state.attempt, state.retryAt = RunStateRetryScheduled, AttemptStateFailed, readyAt
	return nil
}

func advanceRetryReady(state *State, occurredAt int64) error {
	if state.status != RunStateRetryScheduled || state.step != StepStateRunning || state.attempt != AttemptStateFailed || state.cancellation != nil || state.retryAt <= 0 || occurredAt < state.retryAt {
		return ErrIllegalTransition
	}
	state.status, state.attempt, state.retryAt = RunStateRunning, AttemptStateRunning, 0
	state.attemptNumber++
	return nil
}

func advanceProtocolCorrection(state *State) error {
	if state.status != RunStateRunning || state.step != StepStateRunning || state.attempt != AttemptStateRunning || state.wait != WaitStateNone || state.cancellation != nil || state.protocolCorrections != 0 || hasUnsettledEffects(*state) {
		return ErrIllegalTransition
	}
	state.protocolCorrections++
	return nil
}

func advanceChildJoin(state *State, policy SupervisionPolicy, progress ChildJoinProgress) error {
	decision, err := policy.DecideJoinProgress(progress)
	if err != nil {
		return ErrSignalInvalid
	}
	if hasUnsettledOrPreparedEffects(*state) || state.attempt != AttemptStateRunning || state.cancellation != nil {
		return ErrEffectUnsettled
	}
	running := state.status == RunStateRunning && state.step == StepStateRunning && state.wait == WaitStateNone
	waiting := state.status == RunStateWaiting && state.step == StepStateWaiting && state.wait == WaitStateChildren
	if !running && !waiting {
		return ErrIllegalTransition
	}
	switch {
	case decision.Wait:
		if running {
			state.status, state.step, state.wait = RunStateWaiting, StepStateWaiting, WaitStateChildren
		}
		return nil
	case decision.Complete:
		state.status, state.step, state.attempt, state.wait = RunStateCompleted, StepStateSucceeded, AttemptStateSucceeded, WaitStateNone
		return nil
	case decision.Failed:
		cause, causeErr := NewEffectFailure(FailureClassTerminal, "child_join_failed")
		if causeErr != nil {
			return causeErr
		}
		return advanceFail(state, cause, nil)
	default:
		return ErrSignalInvalid
	}
}

func advanceComplete(state *State, resolvedWait WaitState) error {
	// CompleteSignal's zero value is the ordinary non-waiting completion path.
	// A waiting Run must still name the exact wait that it is resolving.
	if resolvedWait == "" {
		resolvedWait = WaitStateNone
	}
	running := state.status == RunStateRunning && state.step == StepStateRunning && state.wait == WaitStateNone && resolvedWait == WaitStateNone
	waiting := state.status == RunStateWaiting && state.step == StepStateWaiting && state.wait == resolvedWait && resolvedWait != WaitStateNone && resolvedWait.Valid()
	if (!running && !waiting) || state.attempt != AttemptStateRunning || state.cancellation != nil || hasUnsettledOrPreparedEffects(*state) {
		return ErrEffectUnsettled
	}
	state.status, state.step, state.attempt, state.wait = RunStateCompleted, StepStateSucceeded, AttemptStateSucceeded, WaitStateNone
	return nil
}

func advanceFail(state *State, cause EffectFailure, cancellation *CancellationCause) error {
	if !validFailureForRunState(RunStateFailed, &cause) || cause.Class() == FailureClassDeadline && cancellation == nil || cause.Class() != FailureClassDeadline && cancellation != nil {
		return ErrSignalInvalid
	}
	if state.cancellation != nil && cancellation == nil {
		return ErrCancellationRequested
	}
	if cancellation != nil && !validCancellationFailure(*cancellation, cause) {
		return ErrSignalInvalid
	}
	if state.status != RunStateRunning && state.status != RunStateWaiting || hasExecutingOrPreparedEffects(*state) {
		return ErrEffectUnsettled
	}
	for index := range state.effects {
		if state.effects[index].state == EffectStateUncertain {
			// A terminal policy/authorization failure abandons reconciliation. The
			// product receipt remains uncertain; the Kernel records why this Run can
			// no longer inspect it.
			state.effects[index].state = EffectStateFailed
			state.effects[index].failure = cloneEffectFailure(&cause)
		}
	}
	if err := refreshBudgetAggregates(state); err != nil {
		return err
	}
	state.status, state.step, state.attempt, state.wait = RunStateFailed, StepStateFailed, AttemptStateFailed, WaitStateNone
	state.failure = cloneEffectFailure(&cause)
	state.cancellation = cloneCancellationCause(cancellation)
	return nil
}

func advanceRequestCancellation(state *State, cause EffectFailure, cancellation CancellationCause) error {
	if state.status.Terminal() || !validCancellationFailure(cancellation, cause) {
		return ErrSignalInvalid
	}
	if state.cancellation != nil {
		return ErrCancellationRequested
	}
	state.failure = cloneEffectFailure(&cause)
	state.cancellation = cloneCancellationCause(&cancellation)
	return nil
}

func advanceCancel(state *State, cause EffectFailure, cancellation CancellationCause) error {
	if !validFailureForRunState(RunStateCancelled, &cause) || !validCancellationFailure(cancellation, cause) {
		return ErrSignalInvalid
	}
	if state.cancellation != nil && (state.failure == nil || !state.failure.Equal(cause) || !state.cancellation.Equal(cancellation)) {
		return ErrIllegalTransition
	}
	if state.status.Terminal() || state.status == RunStateRetryScheduled && state.attempt != AttemptStateFailed {
		return ErrIllegalTransition
	}
	if hasExecutingEffects(*state) {
		// An executing side effect has no durable outcome yet. Runtime must settle
		// it before cancellation can become terminal.
		return ErrEffectUnsettled
	}
	for index := range state.effects {
		if state.effects[index].state == EffectStatePrepared || state.effects[index].state == EffectStateCompensationPending || state.effects[index].state == EffectStateUncertain {
			// Explicit cancellation abandons reconciliation without claiming the
			// external write failed. Product persistence retains the uncertain
			// receipt; this state records that the Run will never resume it.
			state.effects[index].state = EffectStateCancelled
			state.effects[index].failure = cloneEffectFailure(&cause)
		}
	}
	if err := refreshBudgetAggregates(state); err != nil {
		return err
	}
	if state.attempt == AttemptStatePending || state.attempt == AttemptStateRunning || state.attempt == AttemptStateUncertain {
		state.attempt = AttemptStateCancelled
	}
	state.status, state.step, state.wait = RunStateCancelled, StepStateCancelled, WaitStateNone
	state.retryAt = 0
	state.failure = cloneEffectFailure(&cause)
	state.cancellation = cloneCancellationCause(&cancellation)
	return nil
}

func refreshBudgetAggregates(state *State) error {
	if state == nil {
		return ErrKernelStateInvalid
	}
	usage, err := budgetUsageFromEffects(state.effects)
	if err != nil {
		return err
	}
	reserved, err := budgetReservationsFromEffects(state.effects)
	if err != nil {
		return err
	}
	state.budgetUsage, state.budgetReserved = usage, reserved
	return nil
}

func advanceTimeout(state *State, cause EffectFailure, cancellation CancellationCause) error {
	if cause.Class() != FailureClassDeadline || !validFailureForRunState(RunStateFailed, &cause) || !validCancellationFailure(cancellation, cause) || !cancellation.Kind().timeoutRequest() {
		return ErrSignalInvalid
	}
	if state.cancellation != nil && (state.failure == nil || !state.failure.Equal(cause) || !state.cancellation.Equal(cancellation)) {
		return ErrIllegalTransition
	}
	if state.status == RunStateRetryScheduled {
		state.status, state.step, state.retryAt = RunStateFailed, StepStateFailed, 0
		state.failure = cloneEffectFailure(&cause)
		state.cancellation = cloneCancellationCause(&cancellation)
		return nil
	}
	return advanceFail(state, cause, &cancellation)
}

func hasUnsettledEffects(state State) bool {
	for _, effect := range state.effects {
		if effect.unsettled() {
			return true
		}
	}
	return false
}

func hasExecutingEffects(state State) bool {
	for _, effect := range state.effects {
		if effect.state == EffectStateExecuting || effect.state == EffectStateCompensating {
			return true
		}
	}
	return false
}

func hasExecutingOrPreparedEffects(state State) bool {
	for _, effect := range state.effects {
		switch effect.state {
		case EffectStatePrepared, EffectStateExecuting, EffectStateCompensationPending, EffectStateCompensating:
			return true
		}
	}
	return false
}

func hasUnsettledOrPreparedEffects(state State) bool {
	for _, effect := range state.effects {
		if !effect.terminal() {
			return true
		}
	}
	return false
}

var _ Kernel = (*StateMachineKernel)(nil)
