package harness

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestRetryPolicyIsImmutableSerializableAndDeterministic(t *testing.T) {
	policy, err := NewRetryPolicy(RetryPolicySpec{MaxAttempts: 4, BaseDelayMillis: 100, MaxDelayMillis: 1_000, JitterBasisPoints: 2_000, MaxElapsedMillis: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	observation := RetryObservation{Attempt: 2, StartedAtUnixMilli: 1_000, ObservedAtUnixMilli: 2_000, RetryAfterMilliseconds: 50, JitterKey: "run/effect", Retryable: true}
	first, err := policy.Decide(observation)
	if err != nil || !first.Scheduled() || first.ReadyAtUnixMilli() <= observation.ObservedAtUnixMilli {
		t.Fatalf("decision=%+v err=%v", first, err)
	}
	second, err := policy.Decide(observation)
	if err != nil || first != second {
		t.Fatalf("retry jitter changed across replay: first=%+v second=%+v err=%v", first, second, err)
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	var restored RetryPolicy
	if err = json.Unmarshal(raw, &restored); err != nil || restored != policy {
		t.Fatalf("restored=%+v policy=%+v err=%v", restored, policy, err)
	}
}

func TestRetryPolicyHonorsAttemptRetryAfterAndElapsedLimits(t *testing.T) {
	policy, _ := NewRetryPolicy(RetryPolicySpec{MaxAttempts: 3, BaseDelayMillis: 100, MaxDelayMillis: 1_000, MaxElapsedMillis: 500})
	tests := []struct {
		name   string
		value  RetryObservation
		reason string
	}{
		{"terminal", RetryObservation{Attempt: 1, StartedAtUnixMilli: 1_000, ObservedAtUnixMilli: 1_100}, "not_retryable"},
		{"attempt limit", RetryObservation{Attempt: 3, StartedAtUnixMilli: 1_000, ObservedAtUnixMilli: 1_100, Retryable: true}, "attempt_limit"},
		{"elapsed limit", RetryObservation{Attempt: 1, StartedAtUnixMilli: 1_000, ObservedAtUnixMilli: 1_450, Retryable: true}, "elapsed_limit"},
	}
	for _, test := range tests {
		decision, err := policy.Decide(test.value)
		if err != nil || decision.Scheduled() || decision.Reason() != test.reason {
			t.Fatalf("%s decision=%+v err=%v", test.name, decision, err)
		}
	}
	decision, err := policy.Decide(RetryObservation{Attempt: 1, StartedAtUnixMilli: 1_000, ObservedAtUnixMilli: 1_100, RetryAfterMilliseconds: 300, Retryable: true})
	if err != nil || !decision.Scheduled() || decision.DelayMilliseconds() != 300 {
		t.Fatalf("Retry-After decision=%+v err=%v", decision, err)
	}
	if _, err = policy.Decide(RetryObservation{Attempt: 0}); !errors.Is(err, ErrRetryObservationInvalid) {
		t.Fatalf("invalid observation err=%v", err)
	}
}
