package agent

import (
	"testing"

	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
)

func TestConversationModelAttemptProjectionAcceptsKernelSupersessionWithoutProviderReceipt(t *testing.T) {
	_, database := openAgentStore(t)
	row := database.QueryRowContext(t.Context(), `SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?`,
		enterpriseconversation.ModelEffectModeReply, int64(1), int64(-1), int64(1), int64(1),
		string(harness.EffectStateCancelled), string(harness.FailureClassCanceled), "model_attempt_superseded", nil, nil,
		false, int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0),
		int64(1), int64(2), int64(3),
	)
	attempt, kernelAttempt, providerAttempts, err := scanConversationModelAttemptProjection(row)
	if err != nil {
		t.Fatal(err)
	}
	if kernelAttempt != 1 || providerAttempts != 0 || attempt.RunAttempt != 1 || attempt.Number != 1 || attempt.Step != -1 || attempt.Status != "failed" || attempt.ErrorCode != "model_attempt_superseded" || attempt.CompletedAt == nil || attempt.Usage != nil {
		t.Fatalf("Kernel-only Model supersession projection changed: attempt=%+v kernel_attempt=%d provider_attempts=%d", attempt, kernelAttempt, providerAttempts)
	}
}

func TestConversationModelAttemptProjectionStillRejectsSuccessWithoutReceipt(t *testing.T) {
	_, database := openAgentStore(t)
	row := database.QueryRowContext(t.Context(), `SELECT ?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?`,
		enterpriseconversation.ModelEffectModeReply, int64(1), int64(-1), int64(1), int64(1),
		string(harness.EffectStateSucceeded), nil, nil, nil, nil,
		false, int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0), int64(0),
		int64(1), int64(2), int64(3),
	)
	if _, _, _, err := scanConversationModelAttemptProjection(row); err == nil {
		t.Fatal("successful Model Effect without a Provider receipt was accepted")
	}
}

func TestConversationModelRecoveryOnlyPreservesSettledEffectStates(t *testing.T) {
	for _, state := range []harness.EffectState{harness.EffectStatePrepared, harness.EffectStateExecuting, harness.EffectStateUncertain} {
		if settledConversationModelEffectState(state) {
			t.Fatalf("unsettled Model Effect state %q was recoverable in place", state)
		}
	}
	for _, state := range []harness.EffectState{harness.EffectStateSucceeded, harness.EffectStateFailed, harness.EffectStateCancelled} {
		if !settledConversationModelEffectState(state) {
			t.Fatalf("settled Model Effect state %q did not preserve its durable receipt", state)
		}
	}
}
