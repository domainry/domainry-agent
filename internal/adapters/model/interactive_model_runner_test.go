package model

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type scriptedInteractiveModel struct {
	results  []agentsdk.ConversationModelResult
	requests []agentsdk.ConversationModelRequest
}

func (model *scriptedInteractiveModel) GenerateConversation(_ context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	model.requests = append(model.requests, request)
	index := len(model.requests) - 1
	if index >= len(model.results) {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected Interactive Model call %d", index+1)
	}
	return model.results[index], nil
}

func (*scriptedInteractiveModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "test", Model: "interactive-model", Fingerprint: "interactive-model-v1"}
}

func interactiveModelRequest() agentsdk.InteractiveRequest {
	return agentsdk.InteractiveRequest{
		RunID: "interactive-run-1", SessionID: "session-1", IdempotencyKey: "request-1", Message: "review the request",
		Context: agentsdk.GlobalContext{
			ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "context-v1",
			EntrypointKey: "assistant.global", AgentKey: "assistant",
			Principal: agentsdk.PrincipalReference{TenantID: "tenant-1", UserID: "user-1", RoleKey: "admin"},
		},
		Deadline: time.Now().Add(time.Minute),
	}
}

func TestModelInteractiveRunnerReturnsStructuredAnswerWithoutConversationBridge(t *testing.T) {
	model := &scriptedInteractiveModel{results: []agentsdk.ConversationModelResult{{
		Content: `{"mode":"answer","message":"review completed","structured":{"decision":"approved"}}`,
		Model:   "interactive-model", Usage: map[string]any{"input_tokens": 17},
	}}}
	runner := NewModelInteractiveRunner(model)
	request := interactiveModelRequest()
	request.OutputSchema = map[string]any{
		"type": "object", "properties": map[string]any{"decision": map[string]any{"enum": []any{"approved", "rejected"}}},
		"required": []any{"decision"}, "additionalProperties": false,
	}

	result, err := runner.Run(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.RunID != request.RunID || result.ExternalRunID != "interactive-model:"+request.RunID || result.Status != "completed" || result.Message != "review completed" || result.Structured["decision"] != "approved" {
		t.Fatalf("result=%+v", result)
	}
	if result.Model != "interactive-model" || fmt.Sprint(result.Usage["input_tokens"]) != "17" || len(model.requests) != 1 {
		t.Fatalf("model execution was not accounted once: result=%+v requests=%d", result, len(model.requests))
	}
	if !strings.Contains(model.requests[0].Messages[0].Content, "select exactly one authorized route") {
		t.Fatalf("server policy missing from model instruction: %q", model.requests[0].Messages[0].Content)
	}
}

func TestModelInteractiveRunnerBindsRouteIdentityFromAuthorizedCandidate(t *testing.T) {
	model := &scriptedInteractiveModel{results: []agentsdk.ConversationModelResult{{
		Content: `{"mode":"route","message":"handoff prepared","route":{"candidate_index":0,"input":{"amount":500},"reason":"requires workflow"}}`,
		Model:   "interactive-model",
	}}}
	runner := NewModelInteractiveRunner(model)
	request := interactiveModelRequest()
	request.Candidates = []agentsdk.RouteCandidate{{
		RouteType: agentsdk.AgentRouteWorkflow, TargetKey: "quota.topup", Version: "3",
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"amount": map[string]any{"type": "integer", "minimum": 1}},
			"required": []any{"amount"}, "additionalProperties": false,
		},
	}}

	result, err := runner.Run(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Route == nil || result.Route.RouteType != agentsdk.AgentRouteWorkflow || result.Route.TargetKey != "quota.topup" || result.Route.TargetVersion != "3" || fmt.Sprint(result.Route.Input["amount"]) != "500" {
		t.Fatalf("route was not bound from the server candidate: %+v", result.Route)
	}
	if result.Route.IdempotencyKey == "" || strings.Contains(result.Route.IdempotencyKey, "quota.topup") {
		t.Fatalf("route idempotency identity is missing or exposes the target: %q", result.Route.IdempotencyKey)
	}
}

func TestModelInteractiveRunnerRejectsUnauthorizedRouteIndexAfterBoundedCorrection(t *testing.T) {
	invalid := agentsdk.ConversationModelResult{Content: `{"mode":"route","message":"bad handoff","route":{"candidate_index":9,"input":{}}}`, Model: "interactive-model"}
	model := &scriptedInteractiveModel{results: []agentsdk.ConversationModelResult{invalid, invalid}}
	runner := NewModelInteractiveRunner(model)
	request := interactiveModelRequest()
	request.Candidates = []agentsdk.RouteCandidate{{RouteType: agentsdk.AgentRouteTask, TargetKey: "review", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}}}

	result, err := runner.Run(t.Context(), request)
	if err == nil || !strings.Contains(err.Error(), "execute Interactive Model") {
		t.Fatalf("unauthorized route result=%+v err=%v", result, err)
	}
	if len(model.requests) != 2 || model.requests[1].IdempotencyKey != request.IdempotencyKey+":model:1:format:1" {
		t.Fatalf("invalid output did not use exactly one bounded correction: %+v", model.requests)
	}
}

func TestModelInteractiveRunnerCorrectsMalformedJSONOnce(t *testing.T) {
	model := &scriptedInteractiveModel{results: []agentsdk.ConversationModelResult{
		{Content: `answer: review completed`, Model: "interactive-model", Usage: map[string]any{"output_tokens": 4}},
		{Content: `{"mode":"answer","message":"review completed"}`, Model: "interactive-model", Usage: map[string]any{"output_tokens": 6}},
	}}
	runner := NewModelInteractiveRunner(model)

	result, err := runner.Run(t.Context(), interactiveModelRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.Message != "review completed" || fmt.Sprint(result.Usage["output_tokens"]) != "10" || fmt.Sprint(result.Usage["task_format_recovery_attempts"]) != "1" {
		t.Fatalf("corrected result=%+v", result)
	}
	if len(model.requests) != 2 {
		t.Fatalf("model calls=%d", len(model.requests))
	}
}
