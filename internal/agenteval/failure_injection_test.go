package agenteval

import (
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestFailureInjectorProducesARecordedRetryableModelAttempt(t *testing.T) {
	injector, err := NewFailureInjector([]FailureSpec{{
		ID: "model-transient", Stage: FailureStageModelStep, Occurrence: 1, ErrorCode: "provider_busy", Retryable: true, RetryAfterMilliseconds: 5,
	}})
	if err != nil {
		t.Fatal(err)
	}
	injected, err := NewFailureInjectingModel(&fixtureBaseModel{}, injector)
	if err != nil {
		t.Fatal(err)
	}
	recorder, err := NewRecordingModel(injected)
	if err != nil {
		t.Fatal(err)
	}
	request := agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "execute"}}, ModelIdentity: recorder.ConversationModelIdentity(), ReasoningEffort: "high", IdempotencyKey: "run:step:1", MaxOutputBytes: 4096, MaxOutputTokens: 8192, MaxArgumentBytes: 4096, MaxToolCalls: 4}
	if _, err = recorder.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil }); err == nil {
		t.Fatal("expected injected model failure")
	}
	if _, err = recorder.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err = injector.AssertInjected(); err != nil {
		t.Fatal(err)
	}
	fixture, err := recorder.Fixture("injected-model-retry")
	if err != nil {
		t.Fatal(err)
	}
	if len(fixture.Calls) != 2 || fixture.Calls[0].Failure == nil || fixture.Calls[1].StepResult == nil {
		t.Fatalf("fixture=%+v", fixture)
	}
	replay, err := NewReplayModel(fixture)
	if err != nil {
		t.Fatal(err)
	}
	_, err = replay.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil })
	var failure agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &failure) || !failure.ConversationModelFailureDetails().Retryable {
		t.Fatalf("err=%v", err)
	}
	if _, err = replay.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err = replay.AssertConsumed(); err != nil {
		t.Fatal(err)
	}
}

func TestFailureInjectorTargetsParallelToolCallIDsDeterministically(t *testing.T) {
	injector, err := NewFailureInjector([]FailureSpec{{
		ID: "second-read", Stage: FailureStageToolInvoke, Target: "call-2", Occurrence: 1, ErrorCode: "fixture_unavailable", Retryable: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	base := &fixtureToolHost{}
	host, err := NewFailureInjectingToolHost(base, injector)
	if err != nil {
		t.Fatal(err)
	}
	definition := mustToolDefinition(t, base)
	if _, err = host.InvokeConversationTool(t.Context(), testToolRequest(definition, "call-1")); err != nil {
		t.Fatal(err)
	}
	_, err = host.InvokeConversationTool(t.Context(), testToolRequest(definition, "call-2"))
	var typed *agentsdk.Error
	if !errors.As(err, &typed) || typed.Code != "fixture_unavailable" || !typed.Retryable {
		t.Fatalf("err=%v", err)
	}
	if base.invokes != 1 {
		t.Fatalf("base invokes=%d", base.invokes)
	}
	if err = injector.AssertInjected(); err != nil {
		t.Fatal(err)
	}
	results := injector.InjectionResults(true)
	if len(results) != 1 || !results[0].Injected || !results[0].Recovered || results[0].ID != "second-read" {
		t.Fatalf("results=%+v", results)
	}
}

func TestFailureInjectorRejectsAmbiguousAndUnreachedSpecifications(t *testing.T) {
	_, err := NewFailureInjector([]FailureSpec{
		{ID: "one", Stage: FailureStageToolInvoke, Target: "call", Occurrence: 1, ErrorCode: "one"},
		{ID: "two", Stage: FailureStageToolInvoke, Target: "call", Occurrence: 1, ErrorCode: "two"},
	})
	if err == nil || !strings.Contains(err.Error(), "duplicates a boundary") {
		t.Fatalf("err=%v", err)
	}
	injector, err := NewFailureInjector([]FailureSpec{{ID: "never", Stage: FailureStageModelGenerate, Target: "summary", Occurrence: 2, ErrorCode: "never"}})
	if err != nil {
		t.Fatal(err)
	}
	if spec := injector.before(FailureStageModelGenerate, "summary"); spec != nil {
		t.Fatalf("unexpected injection=%+v", spec)
	}
	if err = injector.AssertInjected(); err == nil || !strings.Contains(err.Error(), "matched 1") {
		t.Fatalf("err=%v", err)
	}
}

func TestValidateFailureSpecsRejectsMissingAndStageShiftedFaults(t *testing.T) {
	planned := []FailureInjection{{ID: "transient", Stage: FailureStageModelStep}}
	specs := []FailureSpec{{ID: "transient", Stage: FailureStageModelStep, Occurrence: 1, ErrorCode: "busy"}}
	if err := ValidateFailureSpecs(planned, specs); err != nil {
		t.Fatal(err)
	}
	specs[0].Stage = FailureStageToolInvoke
	if err := ValidateFailureSpecs(planned, specs); err == nil || !strings.Contains(err.Error(), "no exact specification") {
		t.Fatalf("err=%v", err)
	}
	if err := ValidateFailureSpecs(nil, specs); err == nil || !strings.Contains(err.Error(), "planned 0") {
		t.Fatalf("err=%v", err)
	}
}
