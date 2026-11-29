package agenteval

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type fixtureToolHost struct {
	failInvoke bool
	invokes    int
}

func (*fixtureToolHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{{
		Key: "lookup", Version: "1", Description: "Read a synthetic item", ActionKey: "fixture.lookup", Effect: "read", Idempotency: "natural",
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`), TimeoutMillis: 1000, MaxOutputBytes: 1024,
	}}, nil
}

func (*fixtureToolHost) AuthorizeConversationTool(_ context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "fixture-auth-v1", Evidence: map[string]any{"scope": "synthetic"}}, nil
}

func (host *fixtureToolHost) InvokeConversationTool(_ context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.invokes++
	if host.failInvoke {
		return agentsdk.ConversationToolResult{}, &agentsdk.Error{Class: agentsdk.ErrorClassUnavailable, Code: "fixture_unavailable", Retryable: true}
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"value":"recorded"}`), ResourceID: "fixture-item"}, nil
}

func (*fixtureToolHost) ReconcileConversationTool(_ context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"value":"reconciled"}`), ResourceID: "fixture-item"}, nil
}

func TestRecordingToolHostReplaysCatalogAuthorizationAndResultWithoutEffect(t *testing.T) {
	base := &fixtureToolHost{}
	recorder, err := NewRecordingToolHost(base)
	if err != nil {
		t.Fatal(err)
	}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", WorkspaceID: "workspace", UserID: "user"}
	definitions, err := recorder.ConversationTools(t.Context(), authority)
	if err != nil || len(definitions) != 1 {
		t.Fatalf("definitions=%+v err=%v", definitions, err)
	}
	request := testToolRequest(definitions[0], "call-1")
	authorization, err := recorder.AuthorizeConversationTool(t.Context(), request)
	if err != nil || !authorization.Granted {
		t.Fatalf("authorization=%+v err=%v", authorization, err)
	}
	result, err := recorder.InvokeConversationTool(t.Context(), request)
	if err != nil || result.Status != "completed" || base.invokes != 1 {
		t.Fatalf("result=%+v invokes=%d err=%v", result, base.invokes, err)
	}
	fixture, err := recorder.Fixture("tool-fixture-complete")
	if err != nil {
		t.Fatal(err)
	}
	if !validSHA256(fixture.SHA256) || len(fixture.Calls) != 3 {
		t.Fatalf("fixture=%+v", fixture)
	}

	replay, err := NewReplayToolHost(fixture)
	if err != nil {
		t.Fatal(err)
	}
	gotDefinitions, err := replay.ConversationTools(t.Context(), authority)
	if err != nil || len(gotDefinitions) != 1 || gotDefinitions[0].Key != "lookup" {
		t.Fatalf("definitions=%+v err=%v", gotDefinitions, err)
	}
	request.LeaseOwner = "different-worker-owner"
	gotAuthorization, err := replay.AuthorizeConversationTool(t.Context(), request)
	if err != nil || !gotAuthorization.Granted || gotAuthorization.Revision != authorization.Revision {
		t.Fatalf("authorization=%+v err=%v", gotAuthorization, err)
	}
	gotResult, err := replay.InvokeConversationTool(t.Context(), request)
	if err != nil || string(gotResult.Content) != string(result.Content) || base.invokes != 1 {
		t.Fatalf("result=%+v base invokes=%d err=%v", gotResult, base.invokes, err)
	}
	if err = replay.AssertConsumed(); err != nil {
		t.Fatal(err)
	}
}

func TestReplayToolHostMatchesParallelCallsIndependentlyOfOrder(t *testing.T) {
	base := &fixtureToolHost{}
	recorder, err := NewRecordingToolHost(base)
	if err != nil {
		t.Fatal(err)
	}
	definition := mustToolDefinition(t, base)
	first, second := testToolRequest(definition, "call-1"), testToolRequest(definition, "call-2")
	if _, err = recorder.InvokeConversationTool(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if _, err = recorder.InvokeConversationTool(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	fixture, err := recorder.Fixture("parallel-read-fixture")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := NewReplayToolHost(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = replay.InvokeConversationTool(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if _, err = replay.InvokeConversationTool(t.Context(), first); err != nil {
		t.Fatal(err)
	}
	if err = replay.AssertConsumed(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordingToolHostReplaysTypedFailure(t *testing.T) {
	base := &fixtureToolHost{failInvoke: true}
	recorder, err := NewRecordingToolHost(base)
	if err != nil {
		t.Fatal(err)
	}
	request := testToolRequest(mustToolDefinition(t, base), "call-fail")
	if _, err = recorder.InvokeConversationTool(t.Context(), request); err == nil {
		t.Fatal("expected recording failure")
	}
	fixture, err := recorder.Fixture("tool-failure-fixture")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := NewReplayToolHost(fixture)
	if err != nil {
		t.Fatal(err)
	}
	_, err = replay.InvokeConversationTool(t.Context(), request)
	var typed *agentsdk.Error
	if !errors.As(err, &typed) || typed.Class != agentsdk.ErrorClassUnavailable || typed.Code != "fixture_unavailable" || !typed.Retryable {
		t.Fatalf("err=%#v", err)
	}
	if base.invokes != 1 {
		t.Fatalf("recorded effect was invoked during replay: %d", base.invokes)
	}
}

func TestReplayToolHostRejectsRequestDriftAndTampering(t *testing.T) {
	base := &fixtureToolHost{}
	recorder, err := NewRecordingToolHost(base)
	if err != nil {
		t.Fatal(err)
	}
	request := testToolRequest(mustToolDefinition(t, base), "call-1")
	if _, err = recorder.InvokeConversationTool(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	fixture, err := recorder.Fixture("tool-drift-fixture")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := NewReplayToolHost(fixture)
	if err != nil {
		t.Fatal(err)
	}
	request.Call.Arguments = `{"id":"changed"}`
	if _, err = replay.InvokeConversationTool(t.Context(), request); err == nil || !strings.Contains(err.Error(), "no unconsumed") {
		t.Fatalf("err=%v", err)
	}
	fixture.Calls[0].Result.ResourceID = "tampered"
	if _, err = NewReplayToolHost(fixture); err == nil || !strings.Contains(err.Error(), "hash is invalid") {
		t.Fatalf("err=%v", err)
	}
}

func mustToolDefinition(t *testing.T, host *fixtureToolHost) agentsdk.ConversationToolDefinition {
	t.Helper()
	definitions, err := host.ConversationTools(t.Context(), agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", WorkspaceID: "workspace", UserID: "user"})
	if err != nil || len(definitions) != 1 {
		t.Fatalf("definitions=%+v err=%v", definitions, err)
	}
	return definitions[0]
}

func testToolRequest(definition agentsdk.ConversationToolDefinition, callID string) agentsdk.ConversationToolRequest {
	return agentsdk.ConversationToolRequest{
		Authority:      agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", WorkspaceID: "workspace", UserID: "user"},
		ConversationID: "conversation", RunID: "run", Step: 1, Call: agentsdk.ConversationToolCall{ID: callID, Name: definition.Key, Arguments: `{"id":"fixture"}`}, Definition: definition,
		IdempotencyKey: "fixture:" + callID, LeaseOwner: "recording-worker", Fence: 1,
	}
}
