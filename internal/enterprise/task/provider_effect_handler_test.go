package task

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type providerEffectHostStub struct {
	authorization   modulehost.TaskAuthorization
	authorizeCalls  int
	credentialCalls int
	credential      string
}

func (host *providerEffectHostStub) AuthorizeTask(context.Context, modulehost.TaskAuthorizationRequest) (modulehost.TaskAuthorization, error) {
	host.authorizeCalls++
	return cloneProviderAuthorization(host.authorization), nil
}

func (host *providerEffectHostStub) IssueTaskCredential(context.Context, modulehost.TaskCredentialRequest) (string, error) {
	host.credentialCalls++
	return host.credential, nil
}

func (*providerEffectHostStub) InvokeTaskTool(context.Context, modulehost.TaskToolRequest) (modulehost.TaskToolResult, error) {
	return modulehost.TaskToolResult{}, nil
}

func (*providerEffectHostStub) CompleteWorkflowTask(context.Context, modulehost.WorkflowTaskCompletion) error {
	return nil
}

type providerEffectInputStub struct {
	input ProviderEffectInput
	calls int
}

func (loader *providerEffectInputStub) LoadTaskProviderEffectInput(context.Context, ProviderEffectReference, modulehost.TaskAuthorization) (ProviderEffectInput, error) {
	loader.calls++
	return loader.input, nil
}

type providerEffectRunnerStub struct {
	result       agentsdk.TaskResult
	err          error
	pollResult   *agentsdk.TaskResult
	pollErr      error
	cancelResult agentsdk.TaskResult
	cancelErr    error
	startCalls   int
	pollCalls    int
	cancelCalls  int
	request      agentsdk.TaskRequest
	cancelID     string
	cancelKey    string
}

func (runner *providerEffectRunnerStub) Start(_ context.Context, request agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	runner.startCalls++
	runner.request = request
	return cloneProviderResult(runner.result), runner.err
}

func (runner *providerEffectRunnerStub) Poll(context.Context, string, string) (agentsdk.TaskResult, error) {
	runner.pollCalls++
	if runner.pollResult != nil || runner.pollErr != nil {
		result := agentsdk.TaskResult{}
		if runner.pollResult != nil {
			result = cloneProviderResult(*runner.pollResult)
		}
		return result, runner.pollErr
	}
	return cloneProviderResult(runner.result), runner.err
}

func (runner *providerEffectRunnerStub) Cancel(_ context.Context, id, key string) (agentsdk.TaskResult, error) {
	runner.cancelCalls++
	runner.cancelID, runner.cancelKey = id, key
	return cloneProviderResult(runner.cancelResult), runner.cancelErr
}

func providerEffectFixture() (ProviderEffectReference, modulehost.TaskAuthorization, ProviderEffectInput) {
	identity := agentsdk.ExecutionIdentity{
		Mode: "user", Initiator: agentsdk.PrincipalReference{TenantID: "tenant-1", UserID: "user-1", RoleKey: "member", AuthorizationRevision: "auth-1"},
		Execution: agentsdk.PrincipalReference{TenantID: "tenant-1", UserID: "user-1", RoleKey: "member", AuthorizationRevision: "auth-1"},
	}
	evidence := agentmodel.AgentAuthorizationEvidence{
		Decision: "allowed", Code: "task_allowed", AuthorizationRevision: "auth-1",
		AllowedObjects: []string{"invoice"}, AllowedActions: []string{"invoice.read"}, AllowedOutcomes: []string{"success"}, AllowedTools: []string{"record_query"},
	}
	reference := ProviderEffectReference{
		TaskRunID: "task-run-1", TenantID: "tenant-1", ProcessID: "process-1", NodeInstanceID: "node-1",
		TaskKey: "invoice-review", TaskVersion: "1", RunAttempt: 1, ProviderAttempt: 1, Identity: identity, PreviousEvidence: []agentmodel.AgentAuthorizationEvidence{evidence},
		BusinessIdempotencyKey: "business-task-1", ProviderAttemptIdempotencyKey: "provider-attempt-1",
	}
	authorization := modulehost.TaskAuthorization{
		Principal: modulehost.Principal{Known: true, TenantID: "tenant-1", UserID: "user-1", RoleKey: "member", AuthorizationRevision: "auth-1"},
		Identity:  identity,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "invoice-review", Version: "1", AgentKey: "reviewer",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
			AllowedOutcomes: []string{"success"}, SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
		Evidence: evidence, AllowedTools: []string{"record_query"},
	}
	input := ProviderEffectInput{
		Input: map[string]any{"invoice_id": "invoice-1"}, TimeoutSeconds: 30,
		MaxToolCalls: 20, MaxCostUnits: 20, CredentialTTL: 30,
	}
	return reference, authorization, input
}

func prepareProviderEffect(t *testing.T, runner *providerEffectRunnerStub, host *providerEffectHostStub, loader *providerEffectInputStub) (harnessports.EffectHandler, harness.PreparedEffect) {
	t.Helper()
	handler, err := NewProviderEffectHandler(runner, host, loader, time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	reference, _, _ := providerEffectFixture()
	effect, err := NewProviderEffectRequest("task-provider-effect-1", reference)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	return handler, prepared
}

func TestProviderEffectCommitsReferenceBeforeCredentialAndPreservesTypedReceipt(t *testing.T) {
	_, authorization, input := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization, credential: "secret-execution-credential"}
	loader := &providerEffectInputStub{input: input}
	runner := &providerEffectRunnerStub{result: agentsdk.TaskResult{
		Status: agentsdk.ProviderRunCompleted, ExternalRunID: "provider-run-1", Outcome: "success",
		Output: map[string]any{"summary": "approved"}, Usage: map[string]any{"input_tokens": 12}, RawEvidence: []byte("private raw evidence"),
	}}
	handler, prepared := prepareProviderEffect(t, runner, host, loader)
	operation := prepared.Request().Operation
	if operation == nil || operation.Scope() != providerEffectOperationScope || operation.Kind() != providerEffectOperationKind || operation.RunAttempt() != 1 || operation.Step() != 0 || operation.Attempt() != 1 {
		t.Fatalf("provider operation=%+v", operation)
	}
	frozenAuthorization, err := DecodeProviderEffectAuthorization(prepared)
	if err != nil || frozenAuthorization.Evidence.AuthorizationRevision != authorization.Evidence.AuthorizationRevision {
		t.Fatalf("frozen authorization=%+v err=%v", frozenAuthorization, err)
	}
	if host.credentialCalls != 0 || loader.calls != 0 || runner.startCalls != 0 {
		t.Fatalf("Prepare crossed side-effect boundary credential=%d load=%d start=%d", host.credentialCalls, loader.calls, runner.startCalls)
	}
	raw, err := json.Marshal(prepared)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-execution-credential") || strings.Contains(string(raw), "invoice-1") {
		t.Fatalf("Prepared Effect persisted secret or large Task input: %s", raw)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	if host.authorizeCalls != 2 || host.credentialCalls != 1 || loader.calls != 1 || runner.startCalls != 1 || runner.pollCalls != 0 {
		t.Fatalf("calls authorize=%d credential=%d load=%d start=%d poll=%d", host.authorizeCalls, host.credentialCalls, loader.calls, runner.startCalls, runner.pollCalls)
	}
	if runner.request.ExecutionCredential != host.credential || runner.request.ProviderAttemptIdempotencyKey != "provider-attempt-1" || runner.request.Input["invoice_id"] != "invoice-1" {
		t.Fatalf("provider request=%+v", runner.request)
	}
	outcome, err := DecodeProviderEffectOutcome(result)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Result.ExternalRunID != "provider-run-1" || outcome.Result.Usage["input_tokens"] != float64(12) && outcome.Result.Usage["input_tokens"] != 12 || result.Usage() == nil || result.Usage().InputTokens() != 12 || outcome.RawEvidenceRef == "" || len(outcome.Result.RawEvidence) != 0 {
		t.Fatalf("provider outcome=%+v", outcome)
	}
}

func TestProviderEffectReturnsUncertainReceiptAndOriginalCause(t *testing.T) {
	_, authorization, input := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization, credential: "credential"}
	loader := &providerEffectInputStub{input: input}
	cause := errors.New("connection closed after provider accepted request")
	runner := &providerEffectRunnerStub{result: agentsdk.TaskResult{Status: agentsdk.ProviderRunRunning, ExternalRunID: "provider-run-uncertain"}, err: cause}
	handler, prepared := prepareProviderEffect(t, runner, host, loader)
	result, err := handler.Execute(t.Context(), prepared)
	var classified harnessports.EffectExecutionError
	if !errors.Is(err, cause) || !errors.As(err, &classified) || classified.EffectOutcome() != harness.EffectOutcomeUncertain || !result.Valid() {
		t.Fatalf("uncertain result=%+v err=%v", result, err)
	}
	outcome, decodeErr := DecodeProviderEffectOutcome(result)
	if decodeErr != nil || outcome.Result.ExternalRunID != "provider-run-uncertain" {
		t.Fatalf("uncertain outcome=%+v err=%v", outcome, decodeErr)
	}
	if _, err = handler.(harnessports.EffectReconciler).Reconcile(t.Context(), prepared); !errors.Is(err, cause) || runner.startCalls != 2 {
		t.Fatalf("reconcile did not repeat idempotent Start calls=%d err=%v", runner.startCalls, err)
	}
}

func TestProviderEffectPreservesExplicitProviderFailureAsDefiniteReceipt(t *testing.T) {
	_, authorization, input := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization, credential: "credential"}
	loader := &providerEffectInputStub{input: input}
	cause := &agentsdk.Error{Class: agentsdk.ErrorClassRateLimited, Code: "agent.runner.provider_http_429", Retryable: true}
	runner := &providerEffectRunnerStub{result: agentsdk.TaskResult{
		Status: agentsdk.ProviderRunFailed, ExternalRunID: "provider-run-rejected",
		ErrorClass: string(agentsdk.ErrorClassRateLimited), ErrorCode: cause.Code, Retryable: true,
	}, err: cause}
	handler, prepared := prepareProviderEffect(t, runner, host, loader)
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil || result.Outcome() != harness.EffectOutcomeFailed || result.Failure() == nil || result.Failure().Class() != harness.FailureClassRetryable {
		t.Fatalf("explicit provider receipt result=%+v err=%v", result, err)
	}
	outcome, err := DecodeProviderEffectOutcome(result)
	if err != nil {
		t.Fatal(err)
	}
	if outcome.Result.Status != agentsdk.ProviderRunFailed || outcome.Result.ErrorCode != cause.Code || !outcome.Result.Retryable || outcome.FailureClass != harness.FailureClassRetryable {
		t.Fatalf("provider failure receipt=%+v", outcome.Result)
	}
}

func TestProviderEffectTreatsPollTransportFailureAfterAcceptedStartAsUncertain(t *testing.T) {
	_, authorization, input := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization, credential: "credential"}
	loader := &providerEffectInputStub{input: input}
	cause := errors.New("poll transport unavailable")
	pollResult := agentsdk.TaskResult{Status: agentsdk.ProviderRunFailed, ErrorClass: string(agentsdk.ErrorClassUnavailable), ErrorCode: "transport_unavailable", Retryable: true}
	runner := &providerEffectRunnerStub{
		result:     agentsdk.TaskResult{Status: agentsdk.ProviderRunAccepted, ExternalRunID: "provider-run-accepted"},
		pollResult: &pollResult, pollErr: cause,
	}
	handler, prepared := prepareProviderEffect(t, runner, host, loader)
	result, err := handler.Execute(t.Context(), prepared)
	var classified harnessports.EffectExecutionError
	if !errors.Is(err, cause) || !errors.As(err, &classified) || classified.EffectOutcome() != harness.EffectOutcomeUncertain || result.Outcome() != harness.EffectOutcomeUncertain {
		t.Fatalf("poll uncertainty result=%+v err=%v", result, err)
	}
	outcome, decodeErr := DecodeProviderEffectOutcome(result)
	if decodeErr != nil || outcome.Result.ExternalRunID != "provider-run-accepted" {
		t.Fatalf("poll uncertainty lost provider operation outcome=%+v err=%v", outcome, decodeErr)
	}
}

func TestProviderEffectRejectsAuthorizationDriftBeforeCredentialOrProvider(t *testing.T) {
	_, authorization, input := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization, credential: "credential"}
	loader := &providerEffectInputStub{input: input}
	runner := &providerEffectRunnerStub{result: agentsdk.TaskResult{Status: agentsdk.ProviderRunCompleted, Outcome: "success"}}
	handler, prepared := prepareProviderEffect(t, runner, host, loader)
	host.authorization.AllowedTools = []string{"expanded_tool"}
	_, err := handler.Execute(t.Context(), prepared)
	var classified harnessports.EffectExecutionError
	if !errors.As(err, &classified) || classified.EffectFailure().Class() != harness.FailureClassAuthorization {
		t.Fatalf("authorization drift error=%v", err)
	}
	if host.credentialCalls != 0 || loader.calls != 0 || runner.startCalls != 0 {
		t.Fatalf("authorization drift crossed boundary credential=%d load=%d start=%d", host.credentialCalls, loader.calls, runner.startCalls)
	}
}
