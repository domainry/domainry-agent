package agenteval

import (
	"context"
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type failureBatchToolHost struct {
	*fixtureToolHost
	authorizationBatchCalls int
	authorizedCalls         int
	batchCalls              int
	forwardedCalls          int
}

func (host *failureBatchToolHost) AuthorizeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	host.authorizationBatchCalls++
	host.authorizedCalls += len(requests)
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index := range requests {
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: "batch-policy-v1"}
	}
	return authorizations, nil, nil
}

func (host *failureBatchToolHost) InvokeConversationTools(_ context.Context, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error) {
	host.batchCalls++
	host.forwardedCalls += len(requests)
	results := make([]agentsdk.ConversationToolResult, len(requests))
	for index := range requests {
		results[index] = agentsdk.ConversationToolResult{Status: "completed", ResourceID: requests[index].Call.ID}
	}
	return results, nil, nil
}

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
	if _, advertised := host.(failureInjectingToolBatchInvoker); advertised {
		t.Fatal("failure decorator advertised a batch port absent from the base host")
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

func TestFailureInjectorPreservesTrueBatchInvocation(t *testing.T) {
	injector, err := NewFailureInjector([]FailureSpec{{
		ID: "second-read", Stage: FailureStageToolInvoke, Target: "call-2", Occurrence: 1, ErrorCode: "fixture_unavailable", Retryable: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	base := &failureBatchToolHost{fixtureToolHost: &fixtureToolHost{}}
	host, err := NewFailureInjectingToolHost(base, injector)
	if err != nil {
		t.Fatal(err)
	}
	batch, ok := host.(failureInjectingToolBatchInvoker)
	if !ok {
		t.Fatal("failure decorator dropped the base batch port")
	}
	authorizer, ok := host.(failureInjectingToolBatchAuthorizer)
	if !ok {
		t.Fatal("failure decorator dropped the base batch authorization port")
	}
	definition := mustToolDefinition(t, base.fixtureToolHost)
	requests := []agentsdk.ConversationToolRequest{
		testToolRequest(definition, "call-1"),
		testToolRequest(definition, "call-2"),
		testToolRequest(definition, "call-3"),
	}
	authorizations, authorizationErrors, err := authorizer.AuthorizeConversationTools(t.Context(), requests)
	if err != nil || len(authorizations) != 3 || len(authorizationErrors) != 3 || authorizationErrors[0] != nil || authorizationErrors[1] != nil || authorizationErrors[2] != nil {
		t.Fatalf("authorizations=%+v item_errors=%+v err=%v", authorizations, authorizationErrors, err)
	}
	results, itemErrors, err := batch.InvokeConversationTools(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	var injected *agentsdk.Error
	if len(results) != 3 || len(itemErrors) != 3 || !errors.As(itemErrors[1], &injected) || injected.Code != "fixture_unavailable" || results[0].ResourceID != "call-1" || results[2].ResourceID != "call-3" {
		t.Fatalf("results=%+v item_errors=%+v", results, itemErrors)
	}
	if base.batchCalls != 1 || base.forwardedCalls != 2 || base.invokes != 0 {
		t.Fatalf("batch_calls=%d forwarded=%d single_invokes=%d", base.batchCalls, base.forwardedCalls, base.invokes)
	}
	if base.authorizationBatchCalls != 1 || base.authorizedCalls != 3 {
		t.Fatalf("authorization_batch_calls=%d authorized=%d", base.authorizationBatchCalls, base.authorizedCalls)
	}
}

func TestFailureInjectorTargetsStableToolKeyAcrossProviderCallIDs(t *testing.T) {
	injector, err := NewFailureInjector([]FailureSpec{{
		ID: "read-once", Stage: FailureStageToolInvoke, Target: "lookup", Occurrence: 1, ErrorCode: "fixture_unavailable", Retryable: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	base := &failureBatchToolHost{fixtureToolHost: &fixtureToolHost{}}
	host, err := NewFailureInjectingToolHost(base, injector)
	if err != nil {
		t.Fatal(err)
	}
	batch := host.(failureInjectingToolBatchInvoker)
	definition := mustToolDefinition(t, base.fixtureToolHost)
	requests := []agentsdk.ConversationToolRequest{testToolRequest(definition, "provider-random-call-id")}
	results, itemErrors, err := batch.InvokeConversationTools(t.Context(), requests)
	var injected *agentsdk.Error
	if err != nil || len(results) != 1 || len(itemErrors) != 1 || !errors.As(itemErrors[0], &injected) || injected.Code != "fixture_unavailable" {
		t.Fatalf("results=%+v item_errors=%+v err=%v", results, itemErrors, err)
	}
	if base.batchCalls != 0 || base.invokes != 0 {
		t.Fatalf("injected request reached base host: batch=%d single=%d", base.batchCalls, base.invokes)
	}
	if err = injector.AssertInjected(); err != nil {
		t.Fatal(err)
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
	results := injector.InjectionResults(true)
	if len(results) != 1 || results[0].Injected || results[0].Recovered || results[0].MatchedCalls != 1 || results[0].RequiredOccurrence != 2 {
		t.Fatalf("unreached results=%+v", results)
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
