package task

import (
	"context"
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

func providerCancelFixture() ProviderCancelReference {
	return ProviderCancelReference{
		TaskRunID: "task-run-1", TenantID: "tenant-1", ExternalRunID: "provider-run-1",
		RunAttempt: 2, CancelAttempt: 1,
		ProviderCancelIdempotencyKey: "provider-cancel-1", CancelRequestedAtUnixMilli: time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC).UnixMilli(),
		CancelReasonDigest: harness.NewDigest([]byte("operator requested cancellation")),
	}
}

func prepareProviderCancelEffect(t *testing.T, runner *providerEffectRunnerStub) (harnessports.EffectHandler, harness.PreparedEffect) {
	t.Helper()
	handler, err := NewProviderCancelEffectHandler(runner)
	if err != nil {
		t.Fatal(err)
	}
	effect, err := NewProviderCancelEffectRequest("task-provider-cancel-1", providerCancelFixture())
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	return handler, prepared
}

func TestProviderCancelEffectCommitsIntentBeforeExternalCancel(t *testing.T) {
	runner := &providerEffectRunnerStub{cancelResult: agentsdk.TaskResult{Status: agentsdk.ProviderRunCancelled}}
	handler, prepared := prepareProviderCancelEffect(t, runner)
	operation := prepared.Request().Operation
	if operation == nil || operation.Scope() != providerCancelOperationScope || operation.Kind() != providerCancelOperationKind || operation.RunAttempt() != 2 || operation.Step() != 0 || operation.Attempt() != 1 {
		t.Fatalf("provider cancel operation=%+v", operation)
	}
	if runner.cancelCalls != 0 {
		t.Fatal("Prepare called external Provider Cancel")
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	if runner.cancelCalls != 1 || runner.cancelID != "provider-run-1" || runner.cancelKey != "provider-cancel-1" {
		t.Fatalf("cancel calls=%d id=%q key=%q", runner.cancelCalls, runner.cancelID, runner.cancelKey)
	}
	outcome, err := DecodeProviderCancelEffectOutcome(result)
	if err != nil || outcome.Status != agentsdk.ProviderRunCancelled || outcome.ExternalRunID != "provider-run-1" || result.Outcome() != harness.EffectOutcomeSucceeded {
		t.Fatalf("outcome=%+v result=%+v err=%v", outcome, result, err)
	}
}

func TestProviderCancelEffectReconcilesLostResponseWithSameKey(t *testing.T) {
	cause := errors.New("connection closed after cancellation request")
	runner := &providerEffectRunnerStub{
		cancelResult: agentsdk.TaskResult{Status: agentsdk.ProviderRunRunning, ExternalRunID: "provider-run-1"},
		cancelErr:    cause,
	}
	handler, prepared := prepareProviderCancelEffect(t, runner)
	result, err := handler.Execute(t.Context(), prepared)
	var classified harnessports.EffectExecutionError
	if !errors.Is(err, cause) || !errors.As(err, &classified) || classified.EffectOutcome() != harness.EffectOutcomeUncertain || result.Outcome() != harness.EffectOutcomeUncertain {
		t.Fatalf("uncertain result=%+v err=%v", result, err)
	}
	runner.cancelResult, runner.cancelErr = agentsdk.TaskResult{Status: agentsdk.ProviderRunCancelled, ExternalRunID: "provider-run-1"}, nil
	reconciled, err := handler.(harnessports.EffectReconciler).Reconcile(t.Context(), prepared)
	if err != nil || reconciled.Outcome() != harness.EffectOutcomeSucceeded || runner.cancelCalls != 2 || runner.cancelKey != "provider-cancel-1" {
		t.Fatalf("reconciled=%+v calls=%d key=%q err=%v", reconciled, runner.cancelCalls, runner.cancelKey, err)
	}
}

func TestProviderCancelEffectTreatsNonTerminalResponseAsUncertain(t *testing.T) {
	runner := &providerEffectRunnerStub{cancelResult: agentsdk.TaskResult{Status: agentsdk.ProviderRunWaitingApproval}}
	handler, prepared := prepareProviderCancelEffect(t, runner)
	result, err := handler.Execute(t.Context(), prepared)
	var classified harnessports.EffectExecutionError
	if !errors.As(err, &classified) || classified.EffectFailure().Class() != harness.FailureClassUncertain || result.Outcome() != harness.EffectOutcomeUncertain {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestProviderCancelEffectDoesNotCallProviderWhenContextAlreadyCancelled(t *testing.T) {
	runner := &providerEffectRunnerStub{cancelResult: agentsdk.TaskResult{Status: agentsdk.ProviderRunCancelled}}
	handler, prepared := prepareProviderCancelEffect(t, runner)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := handler.Execute(ctx, prepared)
	var classified harnessports.EffectExecutionError
	if !errors.As(err, &classified) || classified.EffectOutcome() != harness.EffectOutcomeUncertain || result.Outcome() != harness.EffectOutcomeUncertain || runner.cancelCalls != 0 {
		t.Fatalf("result=%+v calls=%d err=%v", result, runner.cancelCalls, err)
	}
}
