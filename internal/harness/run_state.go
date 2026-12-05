package harness

type RunState string
type StepState string
type AttemptState string
type EffectState string
type WaitState string
type EffectKind string

const (
	RunStateQueued         RunState = "queued"
	RunStateRunning        RunState = "running"
	RunStateWaiting        RunState = "waiting"
	RunStateRetryScheduled RunState = "retry_scheduled"
	RunStateCompleted      RunState = "completed"
	RunStateFailed         RunState = "failed"
	RunStateCancelled      RunState = "cancelled"
)

const (
	StepStatePending   StepState = "pending"
	StepStateRunning   StepState = "running"
	StepStateWaiting   StepState = "waiting"
	StepStateSucceeded StepState = "succeeded"
	StepStateFailed    StepState = "failed"
	StepStateCancelled StepState = "cancelled"
)

const (
	AttemptStatePending   AttemptState = "pending"
	AttemptStateRunning   AttemptState = "running"
	AttemptStateSucceeded AttemptState = "succeeded"
	AttemptStateFailed    AttemptState = "failed"
	AttemptStateUncertain AttemptState = "uncertain"
	AttemptStateCancelled AttemptState = "cancelled"
)

const (
	EffectStatePrepared            EffectState = "prepared"
	EffectStateExecuting           EffectState = "executing"
	EffectStateSucceeded           EffectState = "succeeded"
	EffectStateFailed              EffectState = "failed"
	EffectStateUncertain           EffectState = "uncertain"
	EffectStateCancelled           EffectState = "cancelled"
	EffectStateCompensationPending EffectState = "compensation_pending"
	EffectStateCompensating        EffectState = "compensating"
	EffectStateCompensated         EffectState = "compensated"
	EffectStateCompensationFailed  EffectState = "compensation_failed"
)

const (
	WaitStateNone           WaitState = "none"
	WaitStateInteraction    WaitState = "interaction"
	WaitStateConfirmation   WaitState = "confirmation"
	WaitStateApproval       WaitState = "approval"
	WaitStateChildren       WaitState = "children"
	WaitStateReconciliation WaitState = "reconciliation"
)

const (
	EffectKindModel          EffectKind = "model"
	EffectKindTool           EffectKind = "tool"
	EffectKindInteraction    EffectKind = "interaction"
	EffectKindConfirmation   EffectKind = "confirmation"
	EffectKindReconciliation EffectKind = "reconciliation"
	EffectKindCode           EffectKind = "code"
	EffectKindMemory         EffectKind = "memory"
	EffectKindDelivery       EffectKind = "delivery"
)

func (state RunState) Valid() bool {
	switch state {
	case RunStateQueued, RunStateRunning, RunStateWaiting, RunStateRetryScheduled, RunStateCompleted, RunStateFailed, RunStateCancelled:
		return true
	default:
		return false
	}
}

func (state RunState) Terminal() bool {
	return state == RunStateCompleted || state == RunStateFailed || state == RunStateCancelled
}

// ParseRunStateProjection keeps reconstruction of the closed RunState enum in
// its owner package. Persistence adapters may validate stored text, but must
// not recreate lifecycle types or transition rules themselves.
func ParseRunStateProjection(value string) (RunState, bool) {
	state := RunState(value)
	return state, state.Valid()
}

// RunStateProjectionActive classifies a persisted projection without making
// SQL adapters reconstruct or duplicate the typed lifecycle transition rules.
func RunStateProjectionActive(value string) bool {
	switch RunState(value) {
	case RunStateQueued, RunStateRunning, RunStateWaiting, RunStateRetryScheduled:
		return true
	default:
		return false
	}
}

func (state RunState) CanTransition(next RunState) bool {
	switch state {
	case RunStateQueued:
		return next == RunStateRunning || next == RunStateCancelled
	case RunStateRunning:
		return next == RunStateWaiting || next == RunStateRetryScheduled || next == RunStateCompleted || next == RunStateFailed || next == RunStateCancelled
	case RunStateWaiting:
		return next == RunStateQueued || next == RunStateRunning || next == RunStateCompleted || next == RunStateFailed || next == RunStateCancelled
	case RunStateRetryScheduled:
		return next == RunStateQueued || next == RunStateRunning || next == RunStateFailed || next == RunStateCancelled
	case RunStateFailed, RunStateCancelled:
		return next == RunStateQueued
	default:
		return false
	}
}

func (state StepState) Valid() bool {
	switch state {
	case StepStatePending, StepStateRunning, StepStateWaiting, StepStateSucceeded, StepStateFailed, StepStateCancelled:
		return true
	default:
		return false
	}
}

func (state StepState) CanTransition(next StepState) bool {
	switch state {
	case StepStatePending:
		return next == StepStateRunning || next == StepStateCancelled
	case StepStateRunning:
		return next == StepStateWaiting || next == StepStateSucceeded || next == StepStateFailed || next == StepStateCancelled
	case StepStateWaiting:
		return next == StepStateRunning || next == StepStateSucceeded || next == StepStateFailed || next == StepStateCancelled
	default:
		return false
	}
}

func (state AttemptState) Valid() bool {
	switch state {
	case AttemptStatePending, AttemptStateRunning, AttemptStateSucceeded, AttemptStateFailed, AttemptStateUncertain, AttemptStateCancelled:
		return true
	default:
		return false
	}
}

func (state AttemptState) CanTransition(next AttemptState) bool {
	switch state {
	case AttemptStatePending:
		return next == AttemptStateRunning || next == AttemptStateCancelled
	case AttemptStateRunning:
		return next == AttemptStateSucceeded || next == AttemptStateFailed || next == AttemptStateUncertain || next == AttemptStateCancelled
	case AttemptStateUncertain:
		// Reconciliation can prove that an uncertain external effect did not
		// terminate the attempt. In that case the same attempt resumes running;
		// otherwise it settles terminally.
		return next == AttemptStateRunning || next == AttemptStateSucceeded || next == AttemptStateFailed || next == AttemptStateCancelled
	default:
		return false
	}
}

func (state EffectState) Valid() bool {
	switch state {
	case EffectStatePrepared, EffectStateExecuting, EffectStateSucceeded, EffectStateFailed, EffectStateUncertain, EffectStateCancelled,
		EffectStateCompensationPending, EffectStateCompensating, EffectStateCompensated, EffectStateCompensationFailed:
		return true
	default:
		return false
	}
}

// ParseEffectStateProjection keeps reconstruction of the closed EffectState
// enum in Harness while allowing read-model adapters to classify stored facts.
func ParseEffectStateProjection(value string) (EffectState, bool) {
	state := EffectState(value)
	return state, state.Valid()
}

func (state EffectState) CanTransition(next EffectState) bool {
	switch state {
	case EffectStatePrepared:
		return next == EffectStateExecuting || next == EffectStateCancelled
	case EffectStateExecuting:
		return next == EffectStateSucceeded || next == EffectStateFailed || next == EffectStateUncertain || next == EffectStateCancelled
	case EffectStateCompensationPending:
		return next == EffectStateCompensating || next == EffectStateCancelled
	case EffectStateCompensating:
		return next == EffectStateCompensated || next == EffectStateCompensationFailed || next == EffectStateUncertain
	case EffectStateUncertain:
		return next == EffectStateSucceeded || next == EffectStateFailed || next == EffectStateCancelled || next == EffectStateCompensated || next == EffectStateCompensationFailed
	default:
		return false
	}
}

func (state WaitState) Valid() bool {
	switch state {
	case WaitStateNone, WaitStateInteraction, WaitStateConfirmation, WaitStateApproval, WaitStateChildren, WaitStateReconciliation:
		return true
	default:
		return false
	}
}

func (kind EffectKind) Valid() bool {
	switch kind {
	case EffectKindModel, EffectKindTool, EffectKindInteraction, EffectKindConfirmation, EffectKindReconciliation, EffectKindCode, EffectKindMemory, EffectKindDelivery:
		return true
	default:
		return false
	}
}
