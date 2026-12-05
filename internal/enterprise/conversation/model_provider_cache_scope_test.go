package conversation

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

func modelProviderCacheRequestFixture() ModelEffectRequest {
	descriptor := agentsdk.ConversationModelDescriptor{
		Key:      "default",
		Identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: "model", Fingerprint: "v1"},
	}
	return ModelEffectRequest{
		Scope: ModelEffectScope{
			Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant-secret", UserID: "user"},
			ConversationID: "conversation", RunID: "run", Step: -1, RunAttempt: 1, ModelAttempt: 1,
		},
		Mode: ModelEffectModeReply, Control: modelControlFixture(descriptor), Routing: modelRoutingFixture(descriptor),
		Invocation: ModelInvocationBoundary{DeadlineUnixMilliseconds: 2_000_000_000_000},
		Request: &agentsdk.ConversationModelRequest{
			Purpose: "reply", IdempotencyKey: "model:reply", MaxOutputBytes: 4096,
			Messages:      []agentsdk.ConversationModelMessage{{Role: "system", Content: "trusted policy"}, {Role: "user", Content: "hello"}},
			ContextWindow: &agentsdk.ConversationContextWindow{LimitBytes: 8192, InputBytes: 128},
		},
	}
}

func TestModelProviderCacheScopeBindsOnlyDigestsToProviderRequest(t *testing.T) {
	request := modelProviderCacheRequestFixture()
	pending, err := NewModelProviderCacheScope(request, harness.NewDigest([]byte("release-v1")))
	if err != nil {
		t.Fatal(err)
	}
	if !pending.Pending() || pending.Valid() {
		t.Fatalf("pending Provider cache scope state is invalid: %+v", pending)
	}
	bound, err := pending.BindAuthorization("authorization-secret-v1")
	if err != nil {
		t.Fatal(err)
	}
	modelRequest, err := bound.BindRequest(*request.Request)
	if err != nil {
		t.Fatal(err)
	}
	if len(modelRequest.Messages) != len(request.Request.Messages)+1 || !reflect.DeepEqual(modelRequest.Messages[0], request.Request.Messages[0]) || modelRequest.Messages[1].Role != "system" || !strings.Contains(modelRequest.Messages[1].Content, modelProviderCacheScopePrefix) || !strings.Contains(modelRequest.Messages[1].Content, "never quote, copy") {
		t.Fatalf("Provider cache marker was not placed after trusted system instructions: %+v", modelRequest.Messages)
	}
	if len(request.Request.Messages) != 2 || request.Request.Messages[1].Content != "hello" {
		t.Fatalf("binding mutated the frozen source request: %+v", request.Request.Messages)
	}
	raw, err := json.Marshal(bound)
	if err != nil {
		t.Fatal(err)
	}
	wire := string(raw) + modelRequest.Messages[1].Content
	for _, secret := range []string{"tenant-secret", "authorization-secret-v1"} {
		if strings.Contains(wire, secret) {
			t.Fatalf("raw security identity %q leaked into Provider cache scope", secret)
		}
	}
}

func TestModelProviderCacheMessageByteUpperBoundCoversBoundRequests(t *testing.T) {
	request := modelProviderCacheRequestFixture()
	pending, err := NewModelProviderCacheScope(request, harness.NewDigest([]byte("release-v1")))
	if err != nil {
		t.Fatal(err)
	}
	bound, err := pending.BindAuthorization("authorization-v1")
	if err != nil {
		t.Fatal(err)
	}
	headroom, err := ModelProviderCacheMessageByteUpperBound()
	if err != nil {
		t.Fatal(err)
	}
	modelRequest := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "system", Content: "base"}}}
	before, err := json.Marshal(modelRequest.Messages)
	if err != nil {
		t.Fatal(err)
	}
	modelRequest, err = bound.BindRequest(modelRequest)
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(modelRequest.Messages)
	if err != nil {
		t.Fatal(err)
	}
	if increment := len(after) - len(before); increment != headroom {
		t.Fatalf("bound request increment=%d headroom=%d", increment, headroom)
	}
}

func TestModelProviderCacheScopeInvalidatesEverySecurityBoundary(t *testing.T) {
	base := modelProviderCacheRequestFixture()
	release := harness.NewDigest([]byte("release-v1"))
	compile := func(t *testing.T, request ModelEffectRequest, release harness.Digest, authorization string) ModelProviderCacheScope {
		t.Helper()
		pending, err := NewModelProviderCacheScope(request, release)
		if err != nil {
			t.Fatal(err)
		}
		bound, err := pending.BindAuthorization(authorization)
		if err != nil {
			t.Fatal(err)
		}
		return bound
	}
	want := compile(t, base, release, "authorization-v1")
	if got := compile(t, base, release, "authorization-v1"); got != want {
		t.Fatalf("identical Provider cache scope is not deterministic: got=%+v want=%+v", got, want)
	}
	cases := map[string]ModelProviderCacheScope{}
	tenant := base
	tenant.Scope.Authority.TenantID = "other-tenant"
	cases["tenant"] = compile(t, tenant, release, "authorization-v1")
	policy := base
	policy.Routing.PolicyVersion = "policy-v2"
	cases["policy"] = compile(t, policy, release, "authorization-v1")
	contextValue := base
	requestCopy := *base.Request
	windowCopy := *base.Request.ContextWindow
	windowCopy.InputBytes++
	requestCopy.ContextWindow = &windowCopy
	contextValue.Request = &requestCopy
	cases["context_memory"] = compile(t, contextValue, release, "authorization-v1")
	cases["release"] = compile(t, base, harness.NewDigest([]byte("release-v2")), "authorization-v1")
	cases["authorization"] = compile(t, base, release, "authorization-v2")
	for boundary, scope := range cases {
		if scope.ProviderNamespaceSHA256 == want.ProviderNamespaceSHA256 {
			t.Fatalf("%s change reused the old Provider cache namespace", boundary)
		}
	}
	if _, err := want.BindAuthorization(""); err == nil || want.MatchesAuthorization("authorization-v2") {
		t.Fatal("empty or changed authorization revision matched the frozen Provider cache scope")
	}
}

func TestModelProviderCacheScopeBindsExecutionRequestWithoutMutation(t *testing.T) {
	reply := modelProviderCacheRequestFixture()
	stepRequest := ModelEffectRequest{
		Scope: reply.Scope, Mode: ModelEffectModeExecution, Control: reply.Control, Routing: reply.Routing,
		Step: &agentsdk.ConversationStepRequest{
			Messages: []agentsdk.ConversationStepMessage{{Role: "system", Content: "trusted policy"}, {Role: "user", Content: "execute"}},
		},
	}
	pending, err := NewModelProviderCacheScope(stepRequest, harness.NewDigest([]byte("release-v1")))
	if err != nil {
		t.Fatal(err)
	}
	bound, err := pending.BindAuthorization("authorization-v1")
	if err != nil {
		t.Fatal(err)
	}
	step, err := bound.BindStep(*stepRequest.Step)
	if err != nil {
		t.Fatal(err)
	}
	if len(step.Messages) != 3 || !reflect.DeepEqual(step.Messages[0], stepRequest.Step.Messages[0]) || step.Messages[1].Role != "system" || !strings.Contains(step.Messages[1].Content, modelProviderCacheScopePrefix) || len(stepRequest.Step.Messages) != 2 {
		t.Fatalf("execution Provider cache binding is invalid: bound=%+v source=%+v", step.Messages, stepRequest.Step.Messages)
	}
}
