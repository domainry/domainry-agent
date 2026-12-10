package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type modelEffectHostFixture struct {
	authorizations        int
	invocations           int
	authorizationFailure  error
	authorizationRevision string
	failure               error
	providerState         json.RawMessage
	seenState             json.RawMessage
}

type modelAdmissionFailureFixture struct{}

func (modelAdmissionFailureFixture) Error() string                { return "model capacity unavailable" }
func (modelAdmissionFailureFixture) ModelInvocationStarted() bool { return false }
func (modelAdmissionFailureFixture) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return agentsdk.ConversationModelFailureDetails{
		Retryable: true, RetryAfter: 100 * time.Millisecond, ErrorCode: "provider_rate_limited",
		Usage: map[string]any{"input_tokens": int64(0), "output_tokens": int64(0)},
	}
}

func modelControlFixture(descriptor agentsdk.ConversationModelDescriptor) ModelControlDescriptor {
	return ModelControlDescriptor{
		Model: descriptor, FactoryVersion: "fixture.v1", RegistryVersion: "registry-v1", ResourceClass: "model.fixture",
		SupportsBlock: true, SupportsStream: true, SupportsToolUse: true, SupportsStructured: descriptor.Capabilities.StructuredOutput,
		Resources: ModelResourcePolicy{MaxConcurrent: 1, CircuitFailureThreshold: 3, CircuitOpenMilliseconds: 30_000},
	}
}

func modelRoutingFixture(descriptor agentsdk.ConversationModelDescriptor) ModelRoutingDecision {
	return ModelRoutingDecision{Reason: ModelRoutingRunSnapshot, SelectedKey: descriptor.Key, PolicyVersion: "policy-v1"}
}

func withModelProviderCacheFixture(t *testing.T, request ModelEffectRequest) ModelEffectRequest {
	t.Helper()
	if !request.Invocation.Valid() {
		request.Invocation = ModelInvocationBoundary{DeadlineUnixMilliseconds: 2_000_000_000_000}
	}
	scope, err := NewModelProviderCacheScope(request, harness.NewDigest([]byte("release-v1")))
	if err != nil {
		t.Fatal(err)
	}
	request.ProviderCache = &scope
	return request
}

func (host *modelEffectHostFixture) AuthorizeConversationModelEffect(context.Context, ModelEffectRequest) (ModelEffectAuthorization, error) {
	return host.authorize()
}

func (host *modelEffectHostFixture) ReauthorizeConversationModelEffect(context.Context, ModelEffectRequest) (ModelEffectAuthorization, error) {
	return host.authorize()
}

func (host *modelEffectHostFixture) authorize() (ModelEffectAuthorization, error) {
	host.authorizations++
	if host.authorizationFailure != nil {
		return ModelEffectAuthorization{}, host.authorizationFailure
	}
	revision := host.authorizationRevision
	if revision == "" {
		revision = "authorization-v1"
	}
	return ModelEffectAuthorization{Revision: revision}, nil
}

func (host *modelEffectHostFixture) InvokeConversationModelEffect(_ context.Context, request ModelEffectRequest) (ModelEffectResult, error) {
	host.invocations++
	if host.failure != nil {
		return ModelEffectResult{}, host.failure
	}
	if request.Mode == ModelEffectModeExecution {
		host.seenState = append(json.RawMessage(nil), request.Step.Messages[0].ProviderState...)
		return ModelEffectResult{Mode: request.Mode, Step: &agentsdk.ConversationStepResult{
			Message:      agentsdk.ConversationStepMessage{Role: "assistant", Content: "done", ProviderState: append(json.RawMessage(nil), host.providerState...)},
			FinishReason: "stop", Usage: map[string]any{"input_tokens": 7, "output_tokens": 2},
		}}, nil
	}
	return ModelEffectResult{Mode: request.Mode, Result: &agentsdk.ConversationModelResult{Content: "done", Model: "fixture", Usage: map[string]any{"output_tokens": 3}}}, nil
}

func modelEffectFixture(t *testing.T, host ModelEffectHost) (harness.EffectRequest, *modelEffectHandler) {
	t.Helper()
	descriptor := agentsdk.ConversationModelDescriptor{Key: "default", Identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: "model", Fingerprint: "v1"}}
	control := modelControlFixture(descriptor)
	handlerValue, err := NewModelEffectHandler(control, host)
	if err != nil {
		t.Fatal(err)
	}
	handler := handlerValue.(*modelEffectHandler)
	request, err := NewModelEffectRequest("model-1", "model:run:reply:attempt:1", withModelProviderCacheFixture(t, ModelEffectRequest{
		Scope: ModelEffectScope{
			Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
			ConversationID: "conversation", RunID: "run", Step: -1, RunAttempt: 1, ModelAttempt: 1,
		},
		Mode: ModelEffectModeReply, Control: control, Routing: modelRoutingFixture(descriptor),
		Request: &agentsdk.ConversationModelRequest{Purpose: "reply", IdempotencyKey: "model:run:reply", MaxOutputBytes: 4096},
	}))
	if err != nil {
		t.Fatal(err)
	}
	return request, handler
}

func modelWorkBudgetScopeFixture() WorkBudgetProjectionScope {
	return WorkBudgetProjectionScope{
		Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		ConversationID: "conversation", RunID: "run", LeaseOwner: "worker", Fence: 3,
	}
}

func TestModelEffectHandlerCompilerPreservesOneTenAndHundredItems(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			controls := make([]ModelControlDescriptor, size)
			for index := range controls {
				descriptor := agentsdk.ConversationModelDescriptor{
					Key:      fmt.Sprintf("model-%03d", index),
					Identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: fmt.Sprintf("model-%03d", index), Fingerprint: "v1"},
				}
				controls[index] = modelControlFixture(descriptor)
			}
			results := CompileModelEffectHandlers(controls, &modelEffectHostFixture{})
			if len(results) != size {
				t.Fatalf("batch compilation count = %d, want %d", len(results), size)
			}
			for index, result := range results {
				if result.Index != index || result.ModelKey != controls[index].Model.Key || result.Handler == nil || result.Err != nil {
					t.Fatalf("batch result[%d] = %+v", index, result)
				}
			}
		})
	}
}

func TestModelEffectHandlerCompilerReportsEveryInvalidItem(t *testing.T) {
	results := CompileModelEffectHandlers([]ModelControlDescriptor{{}, {}}, &modelEffectHostFixture{})
	if len(results) != 2 || results[0].Err == nil || results[1].Err == nil {
		t.Fatalf("invalid Model Handler batch diagnostics = %+v", results)
	}
}

func TestModelEffectRequestFreezesAndVerifiesBillingPrice(t *testing.T) {
	effect, _ := modelEffectFixture(t, &modelEffectHostFixture{})
	request, err := DecodeModelEffectRequest(effect)
	if err != nil {
		t.Fatal(err)
	}
	price, err := harness.NewEffectPriceSnapshot(harness.EffectPriceSpec{
		Currency: "USD", InputMicrosPerMillion: 2_000_000, OutputMicrosPerMillion: 4_000_000,
		CacheReadMicrosPerMillion: 500_000, CacheWriteMicrosPerMillion: 3_000_000,
		BasisDigest: harness.NewDigest([]byte("fixture-price-v1")), UpdatedAtUnixMilli: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	request.Control.BillingPrice = &price
	pricedEffect, err := NewModelEffectRequest(effect.ID, effect.IdempotencyKey, request)
	if err != nil {
		t.Fatal(err)
	}
	if pricedEffect.Price == nil || !pricedEffect.Price.Equal(price) {
		t.Fatalf("Effect billing price was not frozen: %+v", pricedEffect.Price)
	}
	if _, err = DecodeModelEffectRequest(pricedEffect); err != nil {
		t.Fatalf("decode price-frozen Effect: %v", err)
	}
	tampered, err := harness.NewEffectPriceSnapshot(harness.EffectPriceSpec{
		Currency: "USD", InputMicrosPerMillion: 1, BasisDigest: harness.NewDigest([]byte("other-price")), UpdatedAtUnixMilli: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	pricedEffect.Price = &tampered
	if _, err = DecodeModelEffectRequest(pricedEffect); !errors.Is(err, ErrModelEffectInvalid) {
		t.Fatalf("mismatched Effect/control billing price was accepted: %v", err)
	}
}

func TestModelEffectRequestFreezesInvocationDeadline(t *testing.T) {
	effect, _ := modelEffectFixture(t, &modelEffectHostFixture{})
	request, err := DecodeModelEffectRequest(effect)
	if err != nil {
		t.Fatal(err)
	}
	want := ModelInvocationBoundary{DeadlineUnixMilliseconds: 1_900_000_000_123}
	request.Invocation = want
	deadlineEffect, err := NewModelEffectRequest(effect.ID, effect.IdempotencyKey, request)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeModelEffectRequest(deadlineEffect)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Invocation != want {
		t.Fatalf("Model invocation deadline changed across durable Effect snapshot: got=%+v want=%+v", decoded.Invocation, want)
	}
	deadline, err := decoded.Invocation.Deadline()
	if err != nil || deadline.UnixMilli() != want.DeadlineUnixMilliseconds || deadline.Location() != time.UTC {
		t.Fatalf("Model invocation deadline did not restore as UTC: deadline=%v err=%v", deadline, err)
	}
	request.Invocation = ModelInvocationBoundary{}
	if _, err = NewModelEffectRequest(effect.ID, effect.IdempotencyKey, request); !errors.Is(err, ErrModelEffectInvalid) {
		t.Fatalf("Model Effect accepted a missing invocation deadline: %v", err)
	}
}

func TestModelEffectHandlerPersistsPlanBeforeReauthorizationAndProviderCall(t *testing.T) {
	host := &modelEffectHostFixture{}
	request, handler := modelEffectFixture(t, host)
	if request.Operation == nil || request.Operation.Scope() != "conversation.model" || request.Operation.Kind() != ModelEffectModeReply || request.Operation.RunAttempt() != 1 || request.Operation.Step() != -1 || request.Operation.Attempt() != 1 {
		t.Fatalf("Model Effect operation coordinate was not frozen: %+v", request.Operation)
	}
	prepared, err := handler.Prepare(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if host.authorizations != 1 || host.invocations != 0 {
		t.Fatalf("Prepare crossed provider boundary authorizations=%d invocations=%d", host.authorizations, host.invocations)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeModelEffectResult(result)
	if err != nil {
		t.Fatal(err)
	}
	if host.authorizations != 2 || host.invocations != 1 || decoded.Result == nil || decoded.Result.Content != "done" || decoded.Result.Usage["output_tokens"] != float64(3) {
		t.Fatalf("Model Effect calls authorizations=%d invocations=%d result=%+v", host.authorizations, host.invocations, decoded)
	}
	if result.Receipt().Contract() != modelResultContract || result.Usage() == nil || result.Usage().OutputTokens() != 3 || result.Usage().Evidence() == nil || result.Usage().Evidence().Contract() != modelUsageContract {
		t.Fatal("Model result and usage were not stored as separate typed snapshots")
	}
}

func TestModelEffectHandlerDoesNotAdvertiseNondeterministicReplay(t *testing.T) {
	host := &modelEffectHostFixture{}
	request, handler := modelEffectFixture(t, host)
	prepared, err := handler.Prepare(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := handler.Describe()
	if descriptor.SupportsReconcile() || descriptor.SupportsInspect() || descriptor.AutomaticRetrySafe() || descriptor.Mutability() != harnessports.EffectMutabilityWrite || descriptor.Idempotency() != harnessports.EffectIdempotencyNone {
		t.Fatalf("nondeterministic Model Effect published a replay-safe contract: %+v", descriptor)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeModelEffectResult(result)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := DecodeModelEffectRequest(prepared.Request())
	if err != nil {
		t.Fatal(err)
	}
	if host.authorizations != 2 || host.invocations != 1 || recovered.Request == nil || recovered.Request.IdempotencyKey != "model:run:reply" || decoded.Result == nil || decoded.Result.Content != "done" {
		t.Fatalf("execution changed frozen Model request: authorizations=%d invocations=%d request=%+v result=%+v", host.authorizations, host.invocations, recovered.Request, decoded)
	}
}

func TestModelEffectRequestRejectsOperationProjectionDrift(t *testing.T) {
	host := &modelEffectHostFixture{}
	request, _ := modelEffectFixture(t, host)
	drifted, err := harness.NewEffectOperation(harness.EffectOperationSpec{Scope: "conversation.model", Kind: ModelEffectModeReply, RunAttempt: 1, Step: -1, Attempt: 2})
	if err != nil {
		t.Fatal(err)
	}
	request.Operation = &drifted
	if _, err = DecodeModelEffectRequest(request); !errors.Is(err, ErrModelEffectInvalid) {
		t.Fatalf("operation/input projection drift was accepted: %v", err)
	}
}

func TestModelEffectRequestFreezesControlDescriptorAndRoutingDecision(t *testing.T) {
	host := &modelEffectHostFixture{}
	effect, _ := modelEffectFixture(t, host)
	request, err := DecodeModelEffectRequest(effect)
	if err != nil {
		t.Fatal(err)
	}
	if request.Control.FactoryVersion != "fixture.v1" || request.Control.RegistryVersion != "registry-v1" ||
		request.Control.ResourceClass != "model.fixture" || request.Routing.Reason != ModelRoutingRunSnapshot ||
		request.Routing.SelectedKey != "default" || request.Routing.PolicyVersion != "policy-v1" || request.Routing.FallbackFrom != "" {
		t.Fatalf("Model attempt control/routing snapshot is incomplete: %+v %+v", request.Control, request.Routing)
	}
	request.Control.FactoryVersion = "changed"
	if modelControlFixture(request.Control.Model).FactoryVersion == request.Control.FactoryVersion {
		t.Fatal("fixture did not exercise an independent frozen control descriptor")
	}
}

func TestModelRoutingDecisionRejectsUnjournaledFallbackOrModelSwitch(t *testing.T) {
	descriptor := agentsdk.ConversationModelDescriptor{Key: "default", Identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: "model", Fingerprint: "v1"}}
	control := modelControlFixture(descriptor)
	valid := modelRoutingFixture(descriptor)
	if !valid.Valid(control) {
		t.Fatal("valid frozen routing decision was rejected")
	}
	switchKey := valid
	switchKey.SelectedKey = "other"
	if switchKey.Valid(control) {
		t.Fatal("routing decision switched away from its frozen Control Descriptor")
	}
	fallback := valid
	fallback.FallbackFrom = "other"
	if fallback.Valid(control) {
		t.Fatal("routing decision accepted a fallback without an explicit Kernel protocol")
	}
	retry := valid
	retry.Reason = ModelRoutingRetrySnapshot
	if !retry.Valid(control) || retry.SelectedKey != valid.SelectedKey {
		t.Fatal("retry did not retain the exact frozen Model key")
	}
}

func TestModelEffectHandlerPreservesProviderFailureCause(t *testing.T) {
	providerFailure := errors.New("provider disconnected")
	host := &modelEffectHostFixture{failure: providerFailure}
	request, handler := modelEffectFixture(t, host)
	prepared, err := handler.Prepare(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if !errors.Is(err, providerFailure) {
		t.Fatalf("provider cause was swallowed: %v", err)
	}
	if !result.Valid() || result.Outcome() != harness.EffectOutcomeFailed || result.Failure() == nil {
		t.Fatalf("provider failure did not produce a durable failed receipt: %+v", result)
	}
	receipt, receiptErr := result.DurableReceipt()
	if receiptErr != nil {
		t.Fatal(receiptErr)
	}
	details, receiptErr := DecodeModelEffectFailure(receipt)
	if receiptErr != nil || details.ErrorCode != "provider_failed" || details.Retryable {
		t.Fatalf("wrong durable provider failure details=%+v err=%v", details, receiptErr)
	}
}

func TestNormalizeModelFailureDetailsPreservesOnlyKnownProviderCodes(t *testing.T) {
	for _, code := range []string{"provider_busy", "provider_stream_event_order_invalid", "provider_stream_tool_identity_invalid", "provider_stream_output_invalid", "provider_usage_invalid", "provider_output_budget_exceeded"} {
		known := NormalizeModelFailureDetails(modelFailureDetailsFixture{details: agentsdk.ConversationModelFailureDetails{
			ErrorCode: code, Retryable: true, RetryAfter: 5 * time.Millisecond,
		}})
		if known.ErrorCode != code || !known.Retryable || known.RetryAfter != 5*time.Millisecond {
			t.Fatalf("code=%s known Provider details=%+v", code, known)
		}
	}
	unknown := NormalizeModelFailureDetails(modelFailureDetailsFixture{details: agentsdk.ConversationModelFailureDetails{
		ErrorCode: "provider-owned-secret-code", Retryable: true,
	}})
	if unknown.ErrorCode != "provider_failed" || !unknown.Retryable {
		t.Fatalf("unknown Provider details=%+v", unknown)
	}
}

type modelFailureDetailsFixture struct {
	details agentsdk.ConversationModelFailureDetails
}

func (fixture modelFailureDetailsFixture) Error() string { return "model failure fixture" }
func (fixture modelFailureDetailsFixture) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return fixture.details
}

func TestModelAdmissionFailureDoesNotChargeProviderAttemptOrReservedTokens(t *testing.T) {
	host := &modelEffectHostFixture{failure: modelAdmissionFailureFixture{}}
	descriptor := agentsdk.ConversationModelDescriptor{Key: "default", Identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: "model", Fingerprint: "v1"}}
	control := modelControlFixture(descriptor)
	handler, err := NewModelEffectHandler(control, host)
	if err != nil {
		t.Fatal(err)
	}
	effect, err := NewModelEffectRequest("model-capacity", "model:capacity", withModelProviderCacheFixture(t, ModelEffectRequest{
		Scope: ModelEffectScope{
			Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
			ConversationID: "conversation", RunID: "run", Step: 2, RunAttempt: 1, ModelAttempt: 4,
		},
		Mode: ModelEffectModeExecution, Control: control, Routing: modelRoutingFixture(descriptor),
		Step: &agentsdk.ConversationStepRequest{
			Messages:       []agentsdk.ConversationStepMessage{{Role: "user", Content: "bounded"}},
			IdempotencyKey: "model:capacity", MaxOutputTokens: 20, MaxOutputBytes: 4096, MaxArgumentBytes: 4096, MaxToolCalls: 1,
		},
		WorkBudget: &ModelWorkBudgetReservation{InputTokenUpperBound: 50, MaxOutputTokens: 20, MaxDurationMilliseconds: 5_000},
	}))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	result, executeErr := handler.Execute(t.Context(), prepared)
	if !errors.Is(executeErr, host.failure) || !result.Valid() || result.Usage() == nil || result.Usage().ModelAttempts() != 0 || result.Usage().Steps() != 0 || result.Usage().InputTokens() != 0 || result.Usage().OutputTokens() != 0 {
		t.Fatalf("capacity failure usage=%+v err=%v", result.Usage(), executeErr)
	}
	receipt, err := result.DurableReceipt()
	if err != nil {
		t.Fatal(err)
	}
	outcomes := []harnessports.EffectExecutionOutcome{{Index: 0, EffectID: effect.ID, Descriptor: handler.Describe(), Result: result, Err: executeErr}}
	settlements := []harness.EffectSettlement{{EffectID: effect.ID, Outcome: harness.EffectOutcomeFailed, Receipt: &receipt}}
	settled, enabled, err := CompileWorkBudgetSettleProjection(modelWorkBudgetScopeFixture(), []harness.PreparedEffect{prepared}, outcomes, settlements)
	if err != nil || !enabled || len(settled.Items) != 1 || settled.Items[0].Usage.InputTokens() != 0 || settled.Items[0].Usage.OutputTokens() != 0 || !settled.Items[0].InputTokensKnown || !settled.Items[0].OutputTokensKnown {
		t.Fatalf("capacity settlement=%+v enabled=%v err=%v", settled, enabled, err)
	}
}

func TestModelEffectReauthorizationFailureProducesDurableZeroAttemptReceipt(t *testing.T) {
	want := &agentsdk.Error{Class: agentsdk.ErrorClassForbidden, Code: "agent.conversation.execution_access_denied"}
	host := &modelEffectHostFixture{}
	effect, handler := modelEffectFixture(t, host)
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	host.authorizationFailure = want
	result, executeErr := handler.Execute(t.Context(), prepared)
	if !errors.Is(executeErr, want) || host.invocations != 0 || !result.Valid() || result.Usage() == nil || result.Usage().ModelAttempts() != 0 {
		t.Fatalf("reauthorization result=%+v invocations=%d err=%v", result, host.invocations, executeErr)
	}
	receipt, err := result.DurableReceipt()
	if err != nil {
		t.Fatal(err)
	}
	details, err := DecodeModelEffectFailure(receipt)
	if err != nil || details.ErrorCode != "execution_access_denied" {
		t.Fatalf("reauthorization receipt details=%+v err=%v", details, err)
	}
}

func TestModelEffectPreparationAuthorizationFailureProducesDurableZeroAttemptReceipt(t *testing.T) {
	want := &agentsdk.Error{Class: agentsdk.ErrorClassForbidden, Code: "agent.conversation.execution_access_denied"}
	host := &modelEffectHostFixture{authorizationFailure: want}
	effect, handler := modelEffectFixture(t, host)
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	result, executeErr := handler.Execute(t.Context(), prepared)
	var denied *agentsdk.Error
	if !errors.As(executeErr, &denied) || denied.Class != want.Class || denied.Code != want.Code || host.authorizations != 1 || host.invocations != 0 || !result.Valid() || result.Usage() == nil || result.Usage().ModelAttempts() != 0 {
		t.Fatalf("preparation denial result=%+v authorizations=%d invocations=%d err=%v", result, host.authorizations, host.invocations, executeErr)
	}
	receipt, err := result.DurableReceipt()
	if err != nil {
		t.Fatal(err)
	}
	details, err := DecodeModelEffectFailure(receipt)
	if err != nil || details.ErrorCode != "execution_access_denied" {
		t.Fatalf("preparation denial receipt details=%+v err=%v", details, err)
	}
}

func TestModelEffectPreparationDoesNotPersistUnclassifiedAuthorizationErrors(t *testing.T) {
	host := &modelEffectHostFixture{authorizationFailure: errors.New("identity transport returned private diagnostics")}
	effect, handler := modelEffectFixture(t, host)
	if _, err := handler.Prepare(t.Context(), effect); err == nil || !strings.Contains(err.Error(), "identity transport returned private diagnostics") {
		t.Fatalf("unclassified authorization error=%v", err)
	}
}

func TestModelEffectAuthorizationRevisionDriftStopsBeforeProvider(t *testing.T) {
	host := &modelEffectHostFixture{authorizationRevision: "authorization-v1"}
	effect, handler := modelEffectFixture(t, host)
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	host.authorizationRevision = "authorization-v2"
	result, executeErr := handler.Execute(t.Context(), prepared)
	if executeErr == nil || host.invocations != 0 || !result.Valid() || result.Usage() == nil || result.Usage().ModelAttempts() != 0 {
		t.Fatalf("authorization revision drift result=%+v invocations=%d err=%v", result, host.invocations, executeErr)
	}
	receipt, err := result.DurableReceipt()
	if err != nil {
		t.Fatal(err)
	}
	details, err := DecodeModelEffectFailure(receipt)
	if err != nil || details.ErrorCode != "execution_access_denied" {
		t.Fatalf("authorization revision drift details=%+v err=%v", details, err)
	}
}

func TestModelEffectHandlerPreservesOpaqueProviderStateBytes(t *testing.T) {
	state := json.RawMessage(`[{"type":"thinking","thinking":"opaque","signature":"keep-exact"}]`)
	host := &modelEffectHostFixture{providerState: state}
	descriptor := agentsdk.ConversationModelDescriptor{Key: "default", Identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: "model", Fingerprint: "v1"}}
	control := modelControlFixture(descriptor)
	handlerValue, err := NewModelEffectHandler(control, host)
	if err != nil {
		t.Fatal(err)
	}
	effect, err := NewModelEffectRequest("model-state", "model:state", withModelProviderCacheFixture(t, ModelEffectRequest{
		Scope: ModelEffectScope{
			Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
			ConversationID: "conversation", RunID: "run", Step: 0, RunAttempt: 1, ModelAttempt: 1,
		},
		Mode: ModelEffectModeExecution, Control: control, Routing: modelRoutingFixture(descriptor),
		Step: &agentsdk.ConversationStepRequest{
			Messages:       []agentsdk.ConversationStepMessage{{Role: "assistant", ProviderState: append(json.RawMessage(nil), state...)}},
			IdempotencyKey: "model:state", MaxOutputBytes: 4096, MaxArgumentBytes: 4096, MaxToolCalls: 1,
		},
	}))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handlerValue.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	result, err := handlerValue.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeModelEffectResult(result)
	if err != nil {
		t.Fatal(err)
	}
	if string(host.seenState) != string(state) || decoded.Step == nil || string(decoded.Step.Message.ProviderState) != string(state) {
		t.Fatalf("opaque provider state changed request=%s result=%s", host.seenState, decoded.Step.Message.ProviderState)
	}
}

func TestModelEffectCompilesSharedWorkBudgetFromSameReceipt(t *testing.T) {
	host := &modelEffectHostFixture{}
	descriptor := agentsdk.ConversationModelDescriptor{Key: "default", Identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: "model", Fingerprint: "v1"}}
	control := modelControlFixture(descriptor)
	handler, err := NewModelEffectHandler(control, host)
	if err != nil {
		t.Fatal(err)
	}
	effect, err := NewModelEffectRequest("model-budget", "model:budget", withModelProviderCacheFixture(t, ModelEffectRequest{
		Scope: ModelEffectScope{
			Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
			ConversationID: "conversation", RunID: "run", Step: 2, RunAttempt: 1, ModelAttempt: 4,
		},
		Mode: ModelEffectModeExecution, Control: control, Routing: modelRoutingFixture(descriptor),
		Step: &agentsdk.ConversationStepRequest{
			Messages:       []agentsdk.ConversationStepMessage{{Role: "user", Content: "bounded"}},
			IdempotencyKey: "model:budget", MaxOutputTokens: 20, MaxOutputBytes: 4096, MaxArgumentBytes: 4096, MaxToolCalls: 1,
		},
		WorkBudget: &ModelWorkBudgetReservation{InputTokenUpperBound: 50, MaxOutputTokens: 20, MaxDurationMilliseconds: 5_000},
	}))
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	start, enabled, err := CompileWorkBudgetStartProjection(modelWorkBudgetScopeFixture(), []harness.PreparedEffect{prepared})
	if err != nil || !enabled || len(start.Items) != 1 || start.Items[0].EffectID != effect.ID || start.Items[0].Reservation.InputTokenUpperBound != 50 {
		t.Fatalf("start projection=%+v enabled=%v err=%v", start, enabled, err)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := result.DurableReceipt()
	if err != nil {
		t.Fatal(err)
	}
	outcomes := []harnessports.EffectExecutionOutcome{{Index: 0, EffectID: effect.ID, Descriptor: handler.Describe(), Result: result}}
	settlements := []harness.EffectSettlement{{EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}}
	settled, enabled, err := CompileWorkBudgetSettleProjection(modelWorkBudgetScopeFixture(), []harness.PreparedEffect{prepared}, outcomes, settlements)
	if err != nil || !enabled || len(settled.Items) != 1 {
		t.Fatalf("settlement projection=%+v enabled=%v err=%v", settled, enabled, err)
	}
	item := settled.Items[0]
	if item.Usage.InputTokens() != 7 || item.Usage.OutputTokens() != 2 || item.Usage.ModelAttempts() != 1 || item.Usage.Steps() != 1 || item.Usage.DurationMilliseconds() < 1 || !item.InputTokensKnown || !item.OutputTokensKnown {
		t.Fatalf("settled shared usage=%+v", item)
	}
}
