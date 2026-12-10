package harness

import (
	"reflect"
	"testing"
)

func TestKernelEverySignalKindPreservesDecisionInvariants(t *testing.T) {
	kernel := NewStateMachineKernel()
	seen := make(map[SignalKind]bool)
	advance := func(state State, signal Signal) State {
		t.Helper()
		before := state.Clone()
		first, err := kernel.Advance(state, signal)
		if err != nil {
			t.Fatalf("advance %s: %v", signal.kernelSignal().kind, err)
		}
		second, err := kernel.Advance(state, signal)
		if err != nil || !reflect.DeepEqual(first, second) {
			t.Fatalf("signal %s is not deterministic: %v", signal.kernelSignal().kind, err)
		}
		if !state.Equal(before) {
			t.Fatalf("signal %s mutated input State", signal.kernelSignal().kind)
		}
		if err = first.Validate(); err != nil || !first.Transition.Before.Equal(before) || first.Transition.After.Sequence() != before.Sequence()+1 || first.Transition.After.UpdatedAtUnixMilli() < before.UpdatedAtUnixMilli() || first.Transition.After.Validate() != nil {
			t.Fatalf("signal %s violated transition invariant: decision=%+v err=%v", signal.kernelSignal().kind, first, err)
		}
		firstDigest, firstErr := first.Digest()
		secondDigest, secondErr := second.Digest()
		if firstErr != nil || secondErr != nil || !firstDigest.Valid() || firstDigest != secondDigest {
			t.Fatalf("signal %s digest is unstable: first=%s second=%s errors=%v/%v", signal.kernelSignal().kind, firstDigest, secondDigest, firstErr, secondErr)
		}
		seen[signal.kernelSignal().kind] = true
		return first.Transition.After
	}

	newState := func(id string) State {
		state, err := NewState(RunID(id))
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	effect := func(id string, kind EffectKind) EffectRequest {
		return EffectRequest{
			ID: EffectID(id), IdempotencyKey: id + ":key", Kind: kind, HandlerKey: string(kind), HandlerVersion: "v1",
			Input: kernelTestInput(t, "test.invariant.effect", map[string]any{"id": id}),
		}
	}
	success := func(id string) EffectSettlement {
		return EffectSettlement{EffectID: EffectID(id), Outcome: EffectOutcomeSucceeded, Receipt: kernelTestEffectReceipt(t, kernelTestInput(t, "test.invariant.result", map[string]any{"id": id}))}
	}

	// Batch lifecycle covers collection Dispatch/Start/Settle and completion.
	batch := advance(newState("invariant-batch"), StartSignal{Sequence: 1, OccurredAt: 10})
	batch = advance(batch, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{effect("batch-a", EffectKindModel), effect("batch-b", EffectKindTool)}})
	batch = advance(batch, EffectsStartedSignal{Sequence: 3, OccurredAt: 30, EffectIDs: []EffectID{"batch-a", "batch-b"}})
	batch = advance(batch, EffectsSettledSignal{Sequence: 4, OccurredAt: 40, Settlements: []EffectSettlement{success("batch-a"), success("batch-b")}})
	_ = advance(batch, CompleteSignal{Sequence: 5, OccurredAt: 50})

	// Singular signals remain valid for callers that naturally have one Effect.
	single := advance(newState("invariant-single"), StartSignal{Sequence: 1, OccurredAt: 10})
	single = advance(single, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{effect("single", EffectKindTool)}})
	single = advance(single, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: "single"})
	settled := success("single")
	single = advance(single, EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: settled.EffectID, Outcome: settled.Outcome, Receipt: settled.Receipt})
	_ = advance(single, CompleteSignal{Sequence: 5, OccurredAt: 50})

	atomic := advance(newState("invariant-atomic-dispatch"), StartSignal{Sequence: 1, OccurredAt: 10})
	atomic = advance(atomic, DispatchStartedSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{effect("atomic", EffectKindModel)}})
	_ = advance(atomic, EffectsSettledCompleteSignal{Sequence: 3, OccurredAt: 30, Settlements: []EffectSettlement{success("atomic")}})

	waiting := advance(newState("invariant-wait"), StartSignal{Sequence: 1, OccurredAt: 10})
	waiting = advance(waiting, WaitSignal{Sequence: 2, OccurredAt: 20, Reason: WaitStateInteraction})
	waiting = advance(waiting, ResumeSignal{Sequence: 3, OccurredAt: 30, Reason: WaitStateInteraction})
	_ = advance(waiting, CompleteSignal{Sequence: 4, OccurredAt: 40})

	terminalFailure, err := NewEffectFailure(FailureClassTerminal, "terminal_failure")
	if err != nil {
		t.Fatal(err)
	}
	restarting := advance(newState("invariant-restart"), StartSignal{Sequence: 1, OccurredAt: 10})
	restarting = advance(restarting, FailSignal{Sequence: 2, OccurredAt: 20, Cause: terminalFailure})
	restarting = advance(restarting, RestartSignal{Sequence: 3, OccurredAt: 30})
	_ = advance(restarting, CompleteSignal{Sequence: 4, OccurredAt: 40})

	retrying := advance(newState("invariant-retry"), StartSignal{Sequence: 1, OccurredAt: 10})
	retrying = advance(retrying, ScheduleRetrySignal{Sequence: 2, OccurredAt: 20, ReadyAt: 25})
	retrying = advance(retrying, RetryReadySignal{Sequence: 3, OccurredAt: 30})
	_ = advance(retrying, CompleteSignal{Sequence: 4, OccurredAt: 40})

	correction := advance(newState("invariant-correction"), StartSignal{Sequence: 1, OccurredAt: 10})
	correction = advance(correction, ProtocolCorrectionSignal{Sequence: 2, OccurredAt: 20})
	_ = advance(correction, CompleteSignal{Sequence: 3, OccurredAt: 30})

	policy, err := NewSupervisionPolicy(JoinPolicyCollectAll, 8, 4, 2, 40)
	if err != nil {
		t.Fatal(err)
	}
	children := advance(newState("invariant-children"), StartSignal{Sequence: 1, OccurredAt: 10})
	_ = advance(children, ChildJoinSignal{Sequence: 2, OccurredAt: 20, Policy: policy, Progress: ChildJoinProgress{Expected: 2, Settled: 2, Succeeded: 2}})

	cancelFailure, err := NewEffectFailure(FailureClassCanceled, "user_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	cancellation := kernelTestCancellation(t, CancellationKindUserRequest, 35)
	cancelling := advance(newState("invariant-cancel"), StartSignal{Sequence: 1, OccurredAt: 10})
	cancelling = advance(cancelling, DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []EffectRequest{effect("cancel", EffectKindTool)}})
	cancelling = advance(cancelling, EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: "cancel"})
	cancelling = advance(cancelling, RequestCancellationSignal{Sequence: 4, OccurredAt: 40, Cause: cancelFailure, Cancellation: cancellation})
	cancelling = advance(cancelling, EffectSettledSignal{Sequence: 5, OccurredAt: 50, EffectID: "cancel", Outcome: EffectOutcomeCancelled, Failure: &cancelFailure})
	_ = advance(cancelling, CancelSignal{Sequence: 6, OccurredAt: 60, Cause: cancelFailure, Cancellation: cancellation})

	deadline, err := NewEffectFailure(FailureClassDeadline, "run_deadline_exceeded")
	if err != nil {
		t.Fatal(err)
	}
	timedOut := advance(newState("invariant-timeout"), StartSignal{Sequence: 1, OccurredAt: 10})
	_ = advance(timedOut, TimeoutSignal{Sequence: 2, OccurredAt: 20, Cause: deadline, Cancellation: kernelTestCancellation(t, CancellationKindTimeout, 20)})

	want := []SignalKind{
		SignalKindStart, SignalKindDispatch, SignalKindDispatchStarted, SignalKindEffectStarted, SignalKindEffectsStarted, SignalKindEffectSettled, SignalKindEffectsSettled, SignalKindEffectsSettledComplete,
		SignalKindWait, SignalKindResume, SignalKindRestart, SignalKindScheduleRetry, SignalKindRetryReady, SignalKindProtocolCorrection,
		SignalKindChildJoin, SignalKindComplete, SignalKindFail, SignalKindRequestCancellation, SignalKindCancel, SignalKindTimeout,
	}
	for _, kind := range want {
		if !seen[kind] {
			t.Errorf("SignalKind %s has no invariant case", kind)
		}
	}
}
