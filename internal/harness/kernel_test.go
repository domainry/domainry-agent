package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
)

func kernelTestInput(t *testing.T, contract string, value any) InputSnapshot {
	t.Helper()
	snapshot, err := FreezeInputSnapshot(contract, 1, value)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func kernelTestEffectReceipt(t *testing.T, result InputSnapshot) *EffectReceipt {
	t.Helper()
	receipt, err := NewEffectReceipt(EffectReceiptSpec{Result: result})
	if err != nil {
		t.Fatal(err)
	}
	return &receipt
}

func kernelTestCancellation(t *testing.T, kind CancellationKind, requestedAt int64) CancellationCause {
	t.Helper()
	cause, err := NewCancellationCause(kind, requestedAt)
	if err != nil {
		t.Fatal(err)
	}
	return cause
}

func advanceKernel(t *testing.T, kernel Kernel, state State, signal Signal) State {
	t.Helper()
	decision, err := kernel.Advance(state, signal)
	if err != nil {
		t.Fatal(err)
	}
	return decision.Transition.After
}

func TestStateMachineKernelIsDeterministicAndDoesNotMutateInputs(t *testing.T) {
	kernel := NewStateMachineKernel()
	initial, err := NewState("run-1")
	if err != nil {
		t.Fatal(err)
	}
	started := advanceKernel(t, kernel, initial, StartSignal{Sequence: 1, OccurredAt: 100})
	request := EffectRequest{ID: "effect-1", IdempotencyKey: "run-1:model:1", Kind: EffectKindModel, HandlerKey: "model", HandlerVersion: "1", Input: kernelTestInput(t, "test.model-input", map[string]any{"message": "hello"})}
	signal := DispatchSignal{Sequence: 2, OccurredAt: 110, Requests: []EffectRequest{request}}
	first, firstErr := kernel.Advance(started, signal)
	second, secondErr := kernel.Advance(started, signal)
	if firstErr != nil || secondErr != nil {
		t.Fatalf("advance failed: first=%v second=%v", firstErr, secondErr)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("same state + signal produced different decisions:\nfirst=%#v\nsecond=%#v", first, second)
	}
	if started.Sequence() != 1 || len(started.Effects()) != 0 {
		t.Fatal("Advance mutated the input state")
	}
	first.Effects[0].Input.payload[0] = '['
	if !first.Transition.After.Effects()[0].Request().Input.Valid() || !request.Input.Valid() {
		t.Fatal("decision exposed mutable frozen effect input")
	}
}

func TestStateMachineKernelRunsLifecycleEntirelyInMemory(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, err := NewState("run-memory")
	if err != nil {
		t.Fatal(err)
	}
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	request := EffectRequest{ID: "model-1", IdempotencyKey: "run-memory:model:1", Kind: EffectKindModel, HandlerKey: "model", HandlerVersion: "1", Input: kernelTestInput(t, "test.input", map[string]any{"turn": 1})}
	decision, err := kernel.Advance(state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{request}})
	if err != nil || len(decision.Effects) != 1 || decision.Effects[0].ID != request.ID {
		t.Fatalf("dispatch decision invalid: decision=%+v err=%v", decision, err)
	}
	state = decision.Transition.After
	if effects := state.Effects(); len(effects) != 1 || effects[0].AttemptNumber() != state.AttemptNumber() {
		t.Fatalf("Effect lost its Kernel attempt coordinate: %+v", effects)
	}
	state = advanceKernel(t, kernel, state, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: request.ID})
	result := kernelTestInput(t, "test.output", map[string]any{"answer": "done"})
	state = advanceKernel(t, kernel, state, EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: request.ID, Outcome: EffectOutcomeSucceeded, Receipt: kernelTestEffectReceipt(t, result)})
	state = advanceKernel(t, kernel, state, CompleteSignal{Sequence: 5, OccurredAt: 50})
	if state.Status() != RunStateCompleted || state.Step() != StepStateSucceeded || state.Attempt() != AttemptStateSucceeded || state.Sequence() != 5 {
		t.Fatalf("unexpected terminal state: status=%s step=%s attempt=%s sequence=%d", state.Status(), state.Step(), state.Attempt(), state.Sequence())
	}
}

func TestStateMachineKernelUsesBoundedChildJoinProgress(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, err := NewState("parent-run")
	if err != nil {
		t.Fatal(err)
	}
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	policy, err := NewSupervisionPolicy(JoinPolicyCollectAll, 8, 4, 2, 40)
	if err != nil {
		t.Fatal(err)
	}
	state = advanceKernel(t, kernel, state, ChildJoinSignal{
		Sequence: 2, OccurredAt: 20, Policy: policy,
		Progress: ChildJoinProgress{Expected: 2, Settled: 1, Succeeded: 1},
	})
	if state.Status() != RunStateWaiting || state.Wait() != WaitStateChildren || state.Attempt() != AttemptStateRunning {
		t.Fatalf("waiting state=%+v", state)
	}
	state = advanceKernel(t, kernel, state, ChildJoinSignal{
		Sequence: 3, OccurredAt: 30, Policy: policy,
		Progress: ChildJoinProgress{Expected: 2, Settled: 2, Succeeded: 2},
	})
	if state.Status() != RunStateCompleted || state.Wait() != WaitStateNone || state.Attempt() != AttemptStateSucceeded {
		t.Fatalf("completed state=%+v", state)
	}

	failed, err := NewState("fail-fast-parent")
	if err != nil {
		t.Fatal(err)
	}
	failed = advanceKernel(t, kernel, failed, StartSignal{Sequence: 1, OccurredAt: 10})
	failFast, _ := NewSupervisionPolicy(JoinPolicyFailFast, 8, 4, 2, 40)
	failed = advanceKernel(t, kernel, failed, ChildJoinSignal{
		Sequence: 2, OccurredAt: 20, Policy: failFast,
		Progress: ChildJoinProgress{Expected: 2, Settled: 1, Failed: 1},
	})
	if failed.Status() != RunStateFailed || failed.Failure() == nil || failed.Failure().Code() != "child_join_failed" {
		t.Fatalf("failed state=%+v", failed)
	}
}

func TestStateMachineKernelCompletesOnlyTheExactWait(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-wait-complete")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	state = advanceKernel(t, kernel, state, WaitSignal{Sequence: 2, OccurredAt: 20, Reason: WaitStateApproval})
	if _, err := kernel.Advance(state, CompleteSignal{Sequence: 3, OccurredAt: 30}); !errors.Is(err, ErrEffectUnsettled) {
		t.Fatalf("waiting Run completed without naming its wait: %v", err)
	}
	if _, err := kernel.Advance(state, CompleteSignal{Sequence: 3, OccurredAt: 30, ResolvedWait: WaitStateInteraction}); !errors.Is(err, ErrEffectUnsettled) {
		t.Fatalf("waiting Run completed through the wrong wait: %v", err)
	}
	state = advanceKernel(t, kernel, state, CompleteSignal{Sequence: 3, OccurredAt: 30, ResolvedWait: WaitStateApproval})
	if state.Status() != RunStateCompleted || state.Wait() != WaitStateNone || state.Sequence() != 3 {
		t.Fatalf("exact wait did not complete atomically: status=%s wait=%s sequence=%d", state.Status(), state.Wait(), state.Sequence())
	}
}

func TestStateMachineKernelRecordsCompensationAsANewEffect(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-compensation")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	original := EffectRequest{ID: "write-1", IdempotencyKey: "run-compensation:write:1", Kind: EffectKindTool, HandlerKey: "write", HandlerVersion: "1", Input: kernelTestInput(t, "test.write", map[string]any{"value": 1})}
	state = advanceKernel(t, kernel, state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{original}})

	compensation := EffectRequest{ID: "compensate-1", IdempotencyKey: "run-compensation:compensate:1", Kind: EffectKindTool, HandlerKey: "write", HandlerVersion: "1", Compensates: original.ID, Input: kernelTestInput(t, "test.compensation", map[string]any{"reason": "rollback"})}
	if _, err := kernel.Advance(state, DispatchSignal{Sequence: 3, OccurredAt: 30, Requests: []EffectRequest{compensation}}); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("compensation before confirmed success was accepted: %v", err)
	}

	state = advanceKernel(t, kernel, state, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: original.ID})
	originalReceipt := kernelTestInput(t, "test.write-receipt", map[string]any{"operation_id": "operation-1"})
	state = advanceKernel(t, kernel, state, EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: original.ID, Outcome: EffectOutcomeSucceeded, Receipt: kernelTestEffectReceipt(t, originalReceipt)})
	state = advanceKernel(t, kernel, state, DispatchSignal{Sequence: 5, OccurredAt: 50, Requests: []EffectRequest{compensation}})
	if effects := state.Effects(); len(effects) != 2 || effects[0].State() != EffectStateSucceeded || effects[1].State() != EffectStateCompensationPending {
		t.Fatalf("compensation was not independently journaled: %+v", effects)
	}
	state = advanceKernel(t, kernel, state, EffectStartedSignal{Sequence: 6, OccurredAt: 60, EffectID: compensation.ID})
	if state.Effects()[1].State() != EffectStateCompensating {
		t.Fatal("compensation did not enter its own executing state")
	}
	compensationReceipt := kernelTestInput(t, "test.compensation-receipt", map[string]any{"operation_id": "compensation-1"})
	state = advanceKernel(t, kernel, state, EffectSettledSignal{Sequence: 7, OccurredAt: 70, EffectID: compensation.ID, Outcome: EffectOutcomeSucceeded, Receipt: kernelTestEffectReceipt(t, compensationReceipt)})
	if effects := state.Effects(); effects[0].State() != EffectStateSucceeded || effects[1].State() != EffectStateCompensated {
		t.Fatalf("compensation erased the original fact: %+v", effects)
	}
	state = advanceKernel(t, kernel, state, CompleteSignal{Sequence: 8, OccurredAt: 80})
	if state.Status() != RunStateCompleted {
		t.Fatalf("settled compensation blocked completion: %s", state.Status())
	}
}

func TestStateMachineKernelMakesUncertainEffectsWaitForReconciliation(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-uncertain")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	request := EffectRequest{ID: "tool-1", IdempotencyKey: "run-uncertain:tool:1", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: kernelTestInput(t, "test.tool-input", map[string]any{"value": 1})}
	state = advanceKernel(t, kernel, state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{request}})
	state = advanceKernel(t, kernel, state, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: request.ID})
	uncertain, err := NewEffectFailure(FailureClassUncertain, "provider_outcome_unknown")
	if err != nil {
		t.Fatal(err)
	}
	state = advanceKernel(t, kernel, state, EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: request.ID, Outcome: EffectOutcomeUncertain, Failure: &uncertain})
	if state.Status() != RunStateWaiting || state.Wait() != WaitStateReconciliation || state.Attempt() != AttemptStateUncertain {
		t.Fatalf("uncertain effect did not enter reconciliation: status=%s wait=%s attempt=%s", state.Status(), state.Wait(), state.Attempt())
	}
	cancelledCause, err := NewEffectFailure(FailureClassCanceled, "user_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	cancelled := advanceKernel(t, kernel, state, CancelSignal{Sequence: 5, OccurredAt: 50, Cause: cancelledCause, Cancellation: kernelTestCancellation(t, CancellationKindUserRequest, 45)})
	if cancelled.Status() != RunStateCancelled || cancelled.Effects()[0].State() != EffectStateCancelled {
		t.Fatalf("explicit cancellation did not abandon reconciliation: status=%s effect=%s", cancelled.Status(), cancelled.Effects()[0].State())
	}
	deniedCause, err := NewEffectFailure(FailureClassAuthorization, "tool_access_denied")
	if err != nil {
		t.Fatal(err)
	}
	failed := advanceKernel(t, kernel, state, FailSignal{Sequence: 5, OccurredAt: 50, Cause: deniedCause})
	if failed.Status() != RunStateFailed || failed.Effects()[0].State() != EffectStateFailed {
		t.Fatalf("terminal authorization failure did not abandon reconciliation: status=%s effect=%s", failed.Status(), failed.Effects()[0].State())
	}
	reconciled := kernelTestInput(t, "test.tool-result", map[string]any{"status": "reconciled"})
	state = advanceKernel(t, kernel, state, EffectSettledSignal{Sequence: 5, OccurredAt: 50, EffectID: request.ID, Outcome: EffectOutcomeSucceeded, Receipt: kernelTestEffectReceipt(t, reconciled)})
	if state.Status() != RunStateRunning || state.Wait() != WaitStateNone || state.Attempt() != AttemptStateRunning {
		t.Fatal("reconciled effect did not resume the same attempt")
	}
}

func TestStateMachineKernelRejectsInvalidSequenceAndTransitions(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-invalid")
	if _, err := kernel.Advance(state, CompleteSignal{Sequence: 1, OccurredAt: 10}); !errors.Is(err, ErrEffectUnsettled) && !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("queued run completed illegally: %v", err)
	}
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	if _, err := kernel.Advance(state, WaitSignal{Sequence: 3, OccurredAt: 20, Reason: WaitStateInteraction}); !errors.Is(err, ErrSequenceConflict) {
		t.Fatalf("sequence gap accepted: %v", err)
	}
	waiting := advanceKernel(t, kernel, state, WaitSignal{Sequence: 2, OccurredAt: 20, Reason: WaitStateReconciliation})
	if waiting.Status() != RunStateWaiting || waiting.Wait() != WaitStateReconciliation || waiting.Attempt() != AttemptStateUncertain {
		t.Fatalf("explicit reconciliation wait was not represented: status=%s wait=%s attempt=%s", waiting.Status(), waiting.Wait(), waiting.Attempt())
	}
	resumed := advanceKernel(t, kernel, waiting, ResumeSignal{Sequence: 3, OccurredAt: 30, Reason: WaitStateReconciliation})
	if resumed.Status() != RunStateRunning || resumed.Wait() != WaitStateNone || resumed.Attempt() != AttemptStateRunning || resumed.AttemptNumber() != state.AttemptNumber() {
		t.Fatal("explicit reconciliation did not resume the same attempt")
	}
}

func TestStateMachineKernelRetryCreatesANewAttempt(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-retry")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	state = advanceKernel(t, kernel, state, ScheduleRetrySignal{Sequence: 2, OccurredAt: 20, ReadyAt: 25})
	if state.Status() != RunStateRetryScheduled || state.Attempt() != AttemptStateFailed || state.AttemptNumber() != 1 || state.RetryAtUnixMilli() != 25 {
		t.Fatal("retry was not scheduled from the first failed attempt")
	}
	if _, err := kernel.Advance(state, RetryReadySignal{Sequence: 3, OccurredAt: 24}); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("retry resumed before its durable ready time: %v", err)
	}
	state = advanceKernel(t, kernel, state, RetryReadySignal{Sequence: 3, OccurredAt: 30})
	if state.Status() != RunStateRunning || state.Attempt() != AttemptStateRunning || state.AttemptNumber() != 2 || state.RetryAtUnixMilli() != 0 {
		t.Fatal("retry did not create a second running attempt")
	}
}

func TestStateMachineKernelRestartCreatesANewAttemptAfterExplicitResume(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-restart")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	failure, err := NewEffectFailure(FailureClassAuthorization, "execution_access_denied")
	if err != nil {
		t.Fatal(err)
	}
	state = advanceKernel(t, kernel, state, FailSignal{Sequence: 2, OccurredAt: 20, Cause: failure})
	state = advanceKernel(t, kernel, state, RestartSignal{Sequence: 3, OccurredAt: 30})
	if state.Status() != RunStateRunning || state.Step() != StepStateRunning || state.Attempt() != AttemptStateRunning || state.AttemptNumber() != 2 || state.Failure() != nil {
		t.Fatalf("restart did not create a clean second attempt: status=%s step=%s attempt=%s number=%d failure=%v", state.Status(), state.Step(), state.Attempt(), state.AttemptNumber(), state.Failure())
	}
	if _, err = kernel.Advance(state, RestartSignal{Sequence: 4, OccurredAt: 40}); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("running Run accepted duplicate restart: %v", err)
	}
}

func TestStateMachineKernelCancellationNeverHidesAnExecutingEffect(t *testing.T) {
	kernel := NewStateMachineKernel()
	cancelledCause, err := NewEffectFailure(FailureClassCanceled, "user_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	queued, _ := NewState("run-cancel-queued")
	cancelled := advanceKernel(t, kernel, queued, CancelSignal{Sequence: 1, OccurredAt: 10, Cause: cancelledCause, Cancellation: kernelTestCancellation(t, CancellationKindUserRequest, 10)})
	if cancelled.Status() != RunStateCancelled || cancelled.AttemptNumber() != 0 {
		t.Fatal("cancelling before admission invented an attempt")
	}

	state, _ := NewState("run-cancel-effect")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	request := EffectRequest{ID: "effect-cancel", IdempotencyKey: "run-cancel-effect:tool:1", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: kernelTestInput(t, "test.cancel-input", map[string]any{"value": 1})}
	state = advanceKernel(t, kernel, state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{request}})
	prepared := advanceKernel(t, kernel, state, CancelSignal{Sequence: 3, OccurredAt: 30, Cause: cancelledCause, Cancellation: kernelTestCancellation(t, CancellationKindUserRequest, 25)})
	if prepared.Effects()[0].State() != EffectStateCancelled {
		t.Fatal("prepared effect was not cancelled with the run")
	}
	if failure := prepared.Effects()[0].Failure(); failure == nil || !failure.Equal(cancelledCause) {
		t.Fatal("prepared effect did not retain the structured cancellation cause")
	}

	state = advanceKernel(t, kernel, state, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: request.ID})
	if _, err := kernel.Advance(state, CancelSignal{Sequence: 4, OccurredAt: 40, Cause: cancelledCause, Cancellation: kernelTestCancellation(t, CancellationKindUserRequest, 35)}); !errors.Is(err, ErrEffectUnsettled) {
		t.Fatalf("executing effect was hidden by terminal cancellation: %v", err)
	}
}

func TestStateMachineKernelReceivesTimeoutAsASignal(t *testing.T) {
	kernel := NewStateMachineKernel()
	deadline, err := NewEffectFailure(FailureClassDeadline, "run_deadline_exceeded")
	if err != nil {
		t.Fatal(err)
	}
	state, _ := NewState("run-timeout")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	state = advanceKernel(t, kernel, state, ScheduleRetrySignal{Sequence: 2, OccurredAt: 20, ReadyAt: 25})
	state = advanceKernel(t, kernel, state, TimeoutSignal{Sequence: 3, OccurredAt: 100, Cause: deadline, Cancellation: kernelTestCancellation(t, CancellationKindTimeout, 90)})
	if state.Status() != RunStateFailed || state.UpdatedAtUnixMilli() != 100 {
		t.Fatalf("timeout was not recorded as an external fact: status=%s at=%d", state.Status(), state.UpdatedAtUnixMilli())
	}
	if failure := state.Failure(); failure == nil || !failure.Equal(deadline) {
		t.Fatal("timeout did not retain its structured deadline cause")
	}
}

func TestStateMachineKernelRejectsMissingOrMismatchedTerminalCause(t *testing.T) {
	kernel := NewStateMachineKernel()
	queued, _ := NewState("run-invalid-cause")
	if _, err := kernel.Advance(queued, CancelSignal{Sequence: 1, OccurredAt: 10}); !errors.Is(err, ErrSignalInvalid) {
		t.Fatalf("missing cancellation cause was accepted: %v", err)
	}
	deadline, err := NewEffectFailure(FailureClassDeadline, "run_deadline_exceeded")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = kernel.Advance(queued, CancelSignal{Sequence: 1, OccurredAt: 10, Cause: deadline, Cancellation: kernelTestCancellation(t, CancellationKindUserRequest, 10)}); !errors.Is(err, ErrSignalInvalid) {
		t.Fatalf("deadline was accepted as user cancellation: %v", err)
	}
	state := advanceKernel(t, kernel, queued, StartSignal{Sequence: 1, OccurredAt: 10})
	terminal, err := NewEffectFailure(FailureClassTerminal, "model_rejected")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = kernel.Advance(state, TimeoutSignal{Sequence: 2, OccurredAt: 20, Cause: terminal, Cancellation: kernelTestCancellation(t, CancellationKindTimeout, 20)}); !errors.Is(err, ErrSignalInvalid) {
		t.Fatalf("terminal failure was accepted as timeout: %v", err)
	}
}

func TestStateMachineKernelPersistsCancellationRequestBeforeEffectSettlement(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-cancel-request")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	request := EffectRequest{ID: "effect-cancel-request", IdempotencyKey: "run-cancel-request:tool:1", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: kernelTestInput(t, "test.cancel-request", map[string]any{"value": 1})}
	state = advanceKernel(t, kernel, state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{request}})
	state = advanceKernel(t, kernel, state, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: request.ID})
	failure, err := NewEffectFailure(FailureClassCanceled, "user_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	cancellation := kernelTestCancellation(t, CancellationKindUserRequest, 35)
	state = advanceKernel(t, kernel, state, RequestCancellationSignal{Sequence: 4, OccurredAt: 40, Cause: failure, Cancellation: cancellation})
	if state.Status() != RunStateRunning || state.Cancellation() == nil || !state.Cancellation().Equal(cancellation) {
		t.Fatal("cancellation request was not retained while the Effect remained active")
	}
	if _, err = kernel.Advance(state, DispatchSignal{Sequence: 5, OccurredAt: 50, Requests: []EffectRequest{{ID: "forbidden", IdempotencyKey: "forbidden", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: request.Input}}}); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("new Effect was admitted after cancellation request: %v", err)
	}
	receipt := kernelTestEffectReceipt(t, kernelTestInput(t, "test.cancel-request-result", map[string]any{"committed": true}))
	state = advanceKernel(t, kernel, state, EffectSettledSignal{Sequence: 5, OccurredAt: 50, EffectID: request.ID, Outcome: EffectOutcomeSucceeded, Receipt: receipt})
	state = advanceKernel(t, kernel, state, CancelSignal{Sequence: 6, OccurredAt: 60, Cause: failure, Cancellation: cancellation})
	if state.Status() != RunStateCancelled || state.Cancellation() == nil || state.Cancellation().RequestedAtUnixMilli() != 35 {
		t.Fatal("terminal cancellation lost the original request time")
	}
}

func TestDecisionRoundTripPreservesDigestAndRejectsTampering(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-journal")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	request := EffectRequest{ID: "effect-journal", IdempotencyKey: "run-journal:model:1", Kind: EffectKindModel, HandlerKey: "model", HandlerVersion: "1", Input: kernelTestInput(t, "test.journal-input", map[string]any{"value": 1})}
	decision, err := kernel.Advance(state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{request}})
	if err != nil {
		t.Fatal(err)
	}
	digest, err := decision.Digest()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(decision)
	if err != nil {
		t.Fatal(err)
	}
	var restored Decision
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	restoredDigest, err := restored.Digest()
	if err != nil || restoredDigest != digest {
		t.Fatalf("decision digest changed after durable round trip: before=%s after=%s err=%v", digest, restoredDigest, err)
	}
	restored.Transition.Signal = SignalKindComplete
	if _, err = restored.Digest(); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("signal tampering was accepted: %v", err)
	}
}

func TestStateAndEffectEqualityUseImmutableValueSemantics(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-equality")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	request := EffectRequest{ID: "effect-equality", IdempotencyKey: "run-equality:model:1", Kind: EffectKindModel, HandlerKey: "model", HandlerVersion: "1", Input: kernelTestInput(t, "test.equality-input", map[string]any{"value": 1})}
	prepared := advanceKernel(t, kernel, state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{request}})
	clone := prepared.Clone()
	if !prepared.Equal(clone) || !prepared.Effects()[0].Equal(clone.Effects()[0]) {
		t.Fatal("immutable clone was not value-equal")
	}
	started := advanceKernel(t, kernel, prepared, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: request.ID})
	if prepared.Equal(started) || prepared.Effects()[0].Equal(started.Effects()[0]) {
		t.Fatal("effect lifecycle change was treated as value-equal")
	}
}

func TestStateMachineKernelRejectsDuplicateEffectIdempotencyKeys(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, _ := NewState("run-idempotency")
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	input := kernelTestInput(t, "test.idempotency-input", map[string]any{"value": 1})
	requests := []EffectRequest{
		{ID: "effect-1", IdempotencyKey: "same-key", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input},
		{ID: "effect-2", IdempotencyKey: "same-key", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input},
	}
	if _, err := kernel.Advance(state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: requests}); !errors.Is(err, ErrIllegalTransition) && !errors.Is(err, ErrKernelStateInvalid) {
		t.Fatalf("duplicate effect idempotency key was accepted: %v", err)
	}
}

func TestStateMachineKernelRecordsOneProtocolCorrectionWithoutRetryingAttempt(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, err := NewState("run-protocol-correction")
	if err != nil {
		t.Fatal(err)
	}
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	corrected := advanceKernel(t, kernel, state, ProtocolCorrectionSignal{Sequence: 2, OccurredAt: 20})
	if corrected.ProtocolCorrections() != 1 || corrected.Status() != RunStateRunning || corrected.AttemptNumber() != 1 {
		t.Fatalf("protocol correction changed execution identity: status=%s attempt=%d corrections=%d", corrected.Status(), corrected.AttemptNumber(), corrected.ProtocolCorrections())
	}
	if _, err := kernel.Advance(corrected, ProtocolCorrectionSignal{Sequence: 3, OccurredAt: 30}); !errors.Is(err, ErrIllegalTransition) {
		t.Fatalf("second protocol correction did not exhaust the Kernel budget: %v", err)
	}
	raw, err := json.Marshal(corrected)
	if err != nil {
		t.Fatal(err)
	}
	var restored State
	if err = json.Unmarshal(raw, &restored); err != nil || !restored.Equal(corrected) || restored.ProtocolCorrections() != 1 {
		t.Fatalf("protocol correction was not durable: restored=%+v err=%v", restored, err)
	}
}

func TestKernelStartsAndSettlesEffectCollectionsAtomically(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			kernel := NewStateMachineKernel()
			state, err := NewState(RunID(fmt.Sprintf("run-batch-%d", size)))
			if err != nil {
				t.Fatal(err)
			}
			started, err := kernel.Advance(state, StartSignal{Sequence: 1, OccurredAt: 10})
			if err != nil {
				t.Fatal(err)
			}
			requests := make([]EffectRequest, size)
			ids := make([]EffectID, size)
			settlements := make([]EffectSettlement, size)
			for index := 0; index < size; index++ {
				ids[index] = EffectID(fmt.Sprintf("effect-%03d", index))
				input := kernelTestInput(t, "test.batch-effect", map[string]any{"index": index})
				requests[index] = EffectRequest{ID: ids[index], IdempotencyKey: fmt.Sprintf("batch:%03d", index), Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input}
				result := kernelTestInput(t, "test.batch-result", map[string]any{"index": index})
				settlements[index] = EffectSettlement{EffectID: ids[index], Outcome: EffectOutcomeSucceeded, Receipt: kernelTestEffectReceipt(t, result)}
			}
			dispatched, err := kernel.Advance(started.Transition.After, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: requests})
			if err != nil {
				t.Fatal(err)
			}
			beginSignal := EffectsStartedSignal{Sequence: 3, OccurredAt: 30, EffectIDs: ids}
			begun, err := kernel.Advance(dispatched.Transition.After, beginSignal)
			if err != nil {
				t.Fatal(err)
			}
			repeated, err := kernel.Advance(dispatched.Transition.After, beginSignal)
			if err != nil || !begun.Transition.After.Equal(repeated.Transition.After) {
				t.Fatalf("batch start is not deterministic: err=%v", err)
			}
			settled, err := kernel.Advance(begun.Transition.After, EffectsSettledSignal{Sequence: 4, OccurredAt: 40, Settlements: settlements})
			if err != nil {
				t.Fatal(err)
			}
			for _, effect := range settled.Transition.After.Effects() {
				if effect.State() != EffectStateSucceeded {
					t.Fatalf("effect %s state=%s", effect.ID(), effect.State())
				}
			}
		})
	}
}

func TestKernelReservesAndSettlesBudgetFromSameFrozenPolicy(t *testing.T) {
	spec := UnlimitedBudgetPolicy().Spec()
	spec.MaxToolCalls = 1
	policy, err := NewBudgetPolicy(spec)
	if err != nil {
		t.Fatal(err)
	}
	state, err := NewStateWithPolicies("run-budget", NoRetryPolicy(), policy)
	if err != nil {
		t.Fatal(err)
	}
	kernel := NewStateMachineKernel()
	state = advanceKernel(t, kernel, state, StartSignal{Sequence: 1, OccurredAt: 10})
	reservation, _ := NewBudgetUsage(BudgetUsageSpec{ToolCalls: 1})
	request := EffectRequest{ID: "tool-budget-1", IdempotencyKey: "tool-budget:1", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Reservation: reservation, Input: kernelTestInput(t, "test.tool-budget", map[string]any{"value": 1})}
	state = advanceKernel(t, kernel, state, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{request}})
	if state.BudgetReserved().ToolCalls() != 1 || state.BudgetUsage().ToolCalls() != 0 {
		t.Fatalf("reserved=%+v usage=%+v", state.BudgetReserved().Spec(), state.BudgetUsage().Spec())
	}
	second := request
	second.ID, second.IdempotencyKey = "tool-budget-2", "tool-budget:2"
	if _, err = kernel.Advance(state, DispatchSignal{Sequence: 3, OccurredAt: 30, Requests: []EffectRequest{second}}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("overlapping reservation err=%v", err)
	}
	state = advanceKernel(t, kernel, state, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: request.ID})
	result := kernelTestInput(t, "test.tool-budget-result", map[string]any{"ok": true})
	effectUsage, _ := NewEffectUsage(EffectUsageSpec{ToolCalls: 1})
	receipt, _ := NewEffectReceipt(EffectReceiptSpec{Result: result, Usage: &effectUsage})
	state = advanceKernel(t, kernel, state, EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: request.ID, Outcome: EffectOutcomeSucceeded, Receipt: &receipt})
	if state.BudgetReserved().ToolCalls() != 0 || state.BudgetUsage().ToolCalls() != 1 {
		t.Fatalf("reserved=%+v usage=%+v", state.BudgetReserved().Spec(), state.BudgetUsage().Spec())
	}
	if _, err = kernel.Advance(state, DispatchSignal{Sequence: 5, OccurredAt: 50, Requests: []EffectRequest{second}}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("settled budget was not enforced: %v", err)
	}
}

func TestDispatchDecisionExposesExplicitEffectDAGAndRejectsCycles(t *testing.T) {
	kernel := NewStateMachineKernel()
	state, err := NewState("run-dag")
	if err != nil {
		t.Fatal(err)
	}
	started, err := kernel.Advance(state, StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	firstSchedule, _ := NewEffectSchedule(EffectScheduleSpec{Mutability: EffectMutabilityRead})
	secondSchedule, _ := NewEffectSchedule(EffectScheduleSpec{Mutability: EffectMutabilityRead, Dependencies: []EffectID{"effect-a"}})
	requests := []EffectRequest{
		{ID: "effect-a", IdempotencyKey: "dag:a", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Schedule: &firstSchedule, Input: kernelTestInput(t, "test.dag", map[string]any{"value": "a"})},
		{ID: "effect-b", IdempotencyKey: "dag:b", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Schedule: &secondSchedule, Input: kernelTestInput(t, "test.dag", map[string]any{"value": "b"})},
	}
	dispatch, err := kernel.Advance(started.Transition.After, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: requests})
	if err != nil {
		t.Fatal(err)
	}
	dag, err := dispatch.EffectDAG()
	if err != nil || len(dag.Nodes()) != 2 || len(dag.Nodes()[1].DataDependencies()) != 1 || dag.Nodes()[1].DataDependencies()[0] != "effect-a" {
		t.Fatalf("DAG=%+v err=%v", dag.Nodes(), err)
	}
	cycleA, _ := NewEffectSchedule(EffectScheduleSpec{Mutability: EffectMutabilityRead, Dependencies: []EffectID{"cycle-b"}})
	cycleB, _ := NewEffectSchedule(EffectScheduleSpec{Mutability: EffectMutabilityRead, Dependencies: []EffectID{"cycle-a"}})
	cycles := []EffectRequest{
		{ID: "cycle-a", IdempotencyKey: "cycle:a", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Schedule: &cycleA, Input: kernelTestInput(t, "test.dag", map[string]any{"value": "a"})},
		{ID: "cycle-b", IdempotencyKey: "cycle:b", Kind: EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Schedule: &cycleB, Input: kernelTestInput(t, "test.dag", map[string]any{"value": "b"})},
	}
	if _, err = kernel.Advance(started.Transition.After, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: cycles}); !errors.Is(err, ErrSignalInvalid) && !errors.Is(err, ErrEffectScheduleInvalid) {
		t.Fatalf("cyclic DAG error=%v", err)
	}
}
