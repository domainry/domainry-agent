package application

import (
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

func TestBindConversationModelAttemptIdentityUsesOneKernelAndProviderKey(t *testing.T) {
	t.Run("reply", func(t *testing.T) {
		original := &agentsdk.ConversationModelRequest{IdempotencyKey: " reply-intent "}
		request, step, key, err := bindConversationModelAttemptIdentity(original, nil, 3, 2)
		if err != nil {
			t.Fatal(err)
		}
		if request == original || step != nil || key != "reply-intent:run-attempt:3:model-attempt:2" || request.IdempotencyKey != key {
			t.Fatalf("request=%+v step=%+v key=%q", request, step, key)
		}
		if original.IdempotencyKey != " reply-intent " {
			t.Fatalf("caller-owned request was mutated: %q", original.IdempotencyKey)
		}
	})

	t.Run("execution", func(t *testing.T) {
		original := &agentsdk.ConversationStepRequest{IdempotencyKey: "step-intent"}
		request, step, key, err := bindConversationModelAttemptIdentity(nil, original, 4, 1)
		if err != nil {
			t.Fatal(err)
		}
		if request != nil || step == original || key != "step-intent:run-attempt:4:model-attempt:1" || step.IdempotencyKey != key {
			t.Fatalf("request=%+v step=%+v key=%q", request, step, key)
		}
		if original.IdempotencyKey != "step-intent" {
			t.Fatalf("caller-owned step was mutated: %q", original.IdempotencyKey)
		}
	})
}

func TestBindConversationModelAttemptIdentityRejectsAmbiguousCoordinates(t *testing.T) {
	request := &agentsdk.ConversationModelRequest{IdempotencyKey: "reply"}
	step := &agentsdk.ConversationStepRequest{IdempotencyKey: "step"}
	for name, fixture := range map[string]struct {
		request      *agentsdk.ConversationModelRequest
		step         *agentsdk.ConversationStepRequest
		runAttempt   int
		modelAttempt int
	}{
		"missing request": {runAttempt: 1, modelAttempt: 1},
		"two requests":    {request: request, step: step, runAttempt: 1, modelAttempt: 1},
		"invalid run":     {request: request, runAttempt: 0, modelAttempt: 1},
		"invalid model":   {step: step, runAttempt: 1, modelAttempt: 0},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := bindConversationModelAttemptIdentity(fixture.request, fixture.step, fixture.runAttempt, fixture.modelAttempt)
			if !errors.Is(err, enterpriseconversation.ErrModelEffectInvalid) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}
