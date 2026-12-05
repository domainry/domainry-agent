package harness

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestEffectFailureIsBoundedAndImmutable(t *testing.T) {
	for _, fixture := range []struct {
		class FailureClass
		code  string
	}{{"provider_error", "provider_failed"}, {FailureClassInternal, "Provider Failed"}, {FailureClassRetryable, strings.Repeat("x", 129)}} {
		if _, err := NewEffectFailure(fixture.class, fixture.code); !errors.Is(err, ErrEffectFailureInvalid) {
			t.Fatalf("invalid failure accepted: class=%q code=%q err=%v", fixture.class, fixture.code, err)
		}
	}
	value, err := NewEffectFailure(FailureClassRetryable, "model_rate_limited")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var restored EffectFailure
	if err := json.Unmarshal(raw, &restored); err != nil || !value.Equal(restored) {
		t.Fatalf("round trip err=%v equal=%v", err, value.Equal(restored))
	}
}

func TestEffectFailureMustMatchOutcome(t *testing.T) {
	uncertain, _ := NewEffectFailure(FailureClassUncertain, "provider_outcome_unknown")
	deadline, _ := NewEffectFailure(FailureClassDeadline, "effect_deadline")
	retryable, _ := NewEffectFailure(FailureClassRetryable, "provider_unavailable")
	if !validFailureForOutcome(EffectOutcomeUncertain, &uncertain) || !validFailureForOutcome(EffectOutcomeCancelled, &deadline) || !validFailureForOutcome(EffectOutcomeFailed, &retryable) {
		t.Fatal("valid typed failures were rejected")
	}
	if validFailureForOutcome(EffectOutcomeSucceeded, &retryable) || validFailureForOutcome(EffectOutcomeFailed, &uncertain) || validFailureForOutcome(EffectOutcomeUncertain, nil) {
		t.Fatal("mismatched typed failure was accepted")
	}
}
