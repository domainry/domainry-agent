package harness

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestCancellationPolicySeparatesTerminalRequestsFromWorkerInterruptions(t *testing.T) {
	policy := NewCancellationPolicy()
	cancelled, _ := NewEffectFailure(FailureClassCanceled, "run_cancelled")
	deadline, _ := NewEffectFailure(FailureClassDeadline, "execution_timeout")
	for _, test := range []struct {
		kind    CancellationKind
		failure EffectFailure
		valid   bool
	}{
		{CancellationKindUserRequest, cancelled, true},
		{CancellationKindPolicyAbort, cancelled, true},
		{CancellationKindParentCancelled, cancelled, true},
		{CancellationKindTimeout, deadline, true},
		{CancellationKindParentTimedOut, deadline, true},
		{CancellationKindWorkerShutdown, cancelled, false},
		{CancellationKindLeaseLost, cancelled, false},
	} {
		cause, err := NewCancellationCause(test.kind, 10)
		if err != nil {
			t.Fatal(err)
		}
		err = policy.ValidateTerminalRequest(cause, test.failure)
		if test.valid && err != nil || !test.valid && !errors.Is(err, ErrCancellationCauseInvalid) {
			t.Fatalf("kind=%q valid=%t err=%v", test.kind, test.valid, err)
		}
		if policy.IsWorkerInterruption(test.kind) != (test.kind == CancellationKindWorkerShutdown || test.kind == CancellationKindLeaseLost) {
			t.Fatalf("kind=%q interruption classification changed", test.kind)
		}
	}
}

func TestCancellationCauseRoundTripPreservesFirstRequestTime(t *testing.T) {
	cause, err := NewCancellationCause(CancellationKindUserRequest, 123)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(cause)
	if err != nil {
		t.Fatal(err)
	}
	var restored CancellationCause
	if err = json.Unmarshal(raw, &restored); err != nil || !restored.Equal(cause) {
		t.Fatalf("restored=%+v err=%v", restored, err)
	}
}
