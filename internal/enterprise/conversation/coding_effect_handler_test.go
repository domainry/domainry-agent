package conversation

import (
	"context"
	"encoding/json"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type codingEffectFixture struct {
	authorizations int
	requests       []agentsdk.ConversationCodingRequest
}

func (fixture *codingEffectFixture) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	fixture.authorizations++
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "coding-policy-1"}, nil
}

func (fixture *codingEffectFixture) ExecuteConversationCoding(_ context.Context, request agentsdk.ConversationCodingRequest) (agentsdk.ConversationToolResult, error) {
	fixture.requests = append(fixture.requests, request)
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"path":"main.go","content":"package main","sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","offset":0,"next_offset":12,"complete":true}`)}, nil
}

func (*codingEffectFixture) CloseConversationCodingScope(context.Context, agentsdk.ConversationCodingScope) error {
	return nil
}

func TestCodingEffectHandlerUsesDurablePrepareExecuteAndReconcilePlan(t *testing.T) {
	definition := agentsdk.ConversationCodingTools()[0]
	if definition.Key != "coding_file_read" {
		t.Fatalf("unexpected first Coding definition %q", definition.Key)
	}
	fixture := &codingEffectFixture{}
	handler, err := NewCodingEffectHandler(definition, fixture, fixture)
	if err != nil {
		t.Fatal(err)
	}
	boundary := handler.Describe().ExecutionBoundary()
	if boundary.ResourcePool() != harness.EffectResourcePoolCode || boundary.TimeoutMilliseconds() != int64(definition.TimeoutMillis) ||
		boundary.CPUTimeMilliseconds() != int64(definition.TimeoutMillis) || boundary.MemoryBytes() != 256<<20 ||
		boundary.FilesystemPolicy() != harness.EffectFilesystemScoped || boundary.NetworkPolicy() != harness.EffectNetworkNone {
		t.Fatalf("Coding execution boundary=%+v", boundary)
	}
	request := agentsdk.ConversationToolRequest{
		Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		ConversationID: "conversation", RunID: "run", Step: 1, LeaseOwner: "worker", Fence: 2,
		Call: agentsdk.ConversationToolCall{ID: "call", Name: definition.Key, Arguments: `{"path":"main.go"}`}, Definition: definition,
	}
	effect, err := NewToolEffectRequest("effect", "coding:read", request)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil || result.Outcome() != harness.EffectOutcomeSucceeded {
		t.Fatalf("execute result=%+v err=%v", result, err)
	}
	reconciler, ok := handler.(harnessports.EffectReconciler)
	if !ok {
		t.Fatal("Coding Handler lost its reconciliation capability")
	}
	if _, err = reconciler.Reconcile(t.Context(), prepared); err != nil {
		t.Fatal(err)
	}
	if fixture.authorizations != 3 || len(fixture.requests) != 2 || fixture.requests[0].Reconcile || !fixture.requests[1].Reconcile || fixture.requests[0].Scope.RunID != "run" || fixture.requests[0].IdempotencyKey != "coding:read" {
		t.Fatalf("Coding Effect calls authorizations=%d requests=%+v", fixture.authorizations, fixture.requests)
	}
}

func TestCodeEffectHandlerDeclaresClosedSandboxBoundary(t *testing.T) {
	definition := agentsdk.ConversationCodeTool()
	fixture := &toolEffectHostFixture{definition: definition, denyAuthorizeCall: -1, batchItemError: -1}
	handler, err := NewCodeEffectHandler(fixture, fixture)
	if err != nil {
		t.Fatal(err)
	}
	boundary := handler.Describe().ExecutionBoundary()
	if boundary.ResourcePool() != harness.EffectResourcePoolCode || boundary.TimeoutMilliseconds() != int64(definition.TimeoutMillis) ||
		boundary.CPUTimeMilliseconds() != int64(definition.TimeoutMillis) || boundary.MemoryBytes() != 256<<20 ||
		boundary.FilesystemPolicy() != harness.EffectFilesystemNone || boundary.NetworkPolicy() != harness.EffectNetworkNone ||
		boundary.MaxResultBytes() != definition.MaxOutputBytes+(16<<10) {
		t.Fatalf("Code execution boundary=%+v", boundary)
	}
}
