package interactive

import (
	"context"
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

type interactiveModelEffectRunnerStub struct {
	model    harness.SnapshotRef
	result   agentsdk.InteractiveResult
	err      error
	runCalls int
}

func (runner *interactiveModelEffectRunnerStub) InteractiveModelSnapshot(context.Context) (harness.SnapshotRef, error) {
	return runner.model, nil
}

func (runner *interactiveModelEffectRunnerStub) Run(context.Context, agentsdk.InteractiveRequest) (agentsdk.InteractiveResult, error) {
	runner.runCalls++
	return runner.result, runner.err
}

type interactiveModelEffectHostStub struct {
	calls int
	err   error
}

func (host *interactiveModelEffectHostStub) AuthorizeInteractiveModelEffect(context.Context, ModelEffectRequest) error {
	host.calls++
	return host.err
}

func interactiveModelEffectFixture(t *testing.T) (harness.EffectRequest, ModelEffectRequest, harness.SnapshotRef) {
	t.Helper()
	model := harness.SnapshotRef{Key: "interactive-model", Version: "1", Digest: harness.NewDigest([]byte("interactive-model"))}
	principal := agentsdk.PrincipalReference{TenantID: "tenant-1", UserID: "user-1", RoleKey: "operator", AuthorizationRevision: "auth-1"}
	request := ModelEffectRequest{
		RunID: "interactive-1", RunAttempt: 1, ModelAttempt: 1, Authority: ModelEffectAuthority{
			TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision,
		},
		Model: model, TimeoutSeconds: 30,
		Request: agentsdk.InteractiveRequest{
			RunID: "interactive-1", SessionID: "session-1", IdempotencyKey: "request-1", Message: "review",
			Context:  agentsdk.GlobalContext{ContextRevision: "context-1", EntrypointKey: "assistant", AgentKey: "assistant", Principal: principal},
			Deadline: time.Date(2026, 12, 3, 12, 0, 30, 0, time.UTC),
		},
	}
	effect, err := NewModelEffectRequest("interactive-model:1", "request-1:model:1", request)
	if err != nil {
		t.Fatal(err)
	}
	return effect, request, model
}

func TestInteractiveModelEffectPersistsPlanBeforeProviderCall(t *testing.T) {
	effect, _, model := interactiveModelEffectFixture(t)
	runner := &interactiveModelEffectRunnerStub{model: model, result: agentsdk.InteractiveResult{
		RunID: "interactive-1", Status: "completed", Message: "done", Model: "reasoner", Usage: map[string]any{"input_tokens": 3},
	}}
	host := &interactiveModelEffectHostStub{}
	handlerValue, err := NewModelEffectHandler(runner, host)
	if err != nil {
		t.Fatal(err)
	}
	handler := handlerValue.(*modelEffectHandler)
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	operation := prepared.Request().Operation
	if operation == nil || operation.Scope() != modelEffectOperationScope || operation.Kind() != modelEffectOperationKind || operation.RunAttempt() != 1 || operation.Step() != 0 || operation.Attempt() != 1 {
		t.Fatalf("interactive operation=%+v", operation)
	}
	if runner.runCalls != 0 || host.calls != 1 || prepared.Plan().Contract() != modelEffectPlanContract {
		t.Fatalf("prepare provider_calls=%d authorization_calls=%d plan=%q", runner.runCalls, host.calls, prepared.Plan().Contract())
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeModelEffectResult(result)
	if err != nil {
		t.Fatal(err)
	}
	if runner.runCalls != 1 || host.calls != 2 || decoded.Message != "done" || decoded.Usage["input_tokens"] != float64(3) || result.Usage() == nil || result.Usage().InputTokens() != 3 {
		t.Fatalf("provider_calls=%d authorization_calls=%d decoded=%#v", runner.runCalls, host.calls, decoded)
	}
}

func TestInteractiveModelEffectPreservesProviderFailureCause(t *testing.T) {
	effect, _, model := interactiveModelEffectFixture(t)
	cause := errors.New("provider unavailable")
	runner := &interactiveModelEffectRunnerStub{model: model, err: cause}
	host := &interactiveModelEffectHostStub{}
	handlerValue, err := NewModelEffectHandler(runner, host)
	if err != nil {
		t.Fatal(err)
	}
	handler := handlerValue.(*modelEffectHandler)
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = handler.Execute(t.Context(), prepared); !errors.Is(err, cause) {
		t.Fatalf("provider cause was not preserved: %v", err)
	}
}
