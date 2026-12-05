package headless

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type testModel struct {
	mu       sync.Mutex
	requests []agentsdk.ConversationStepRequest
}

func (*testModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected text-only model call")
}

func (*testModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "test", Protocol: "responses", Model: "coding-model", Fingerprint: "coding-model-v1"}
}

func (*testModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{"high"}}
}

func (*testModel) ConversationModelDefaultReasoningEffort() string { return "high" }

func (*testModel) ConversationModelMaxOutputTokens() int { return 8192 }

func (*testModel) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return testModelTokenEstimate(request)
}

func (*testModel) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return testModelTokenEstimate(request)
}

func testModelTokenEstimate(request any) (harnessports.TokenEstimate, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return harnessports.NewTokenEstimate(len(raw), len(raw), false)
}

func (model *testModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.requests = append(model.requests, request)
	number := len(model.requests)
	model.mu.Unlock()
	if number == 1 {
		visible := false
		for _, definition := range request.Tools {
			visible = visible || definition.Key == "coding_process_run"
		}
		if !visible || len(request.Tools) != len(agentsdk.ConversationCodingTools()) {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("coding profile was not frozen")
		}
		return agentsdk.ConversationStepResult{
			Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{
				ID: "test-repository", Name: "coding_process_run", Arguments: `{"argv":["go","test","./..."],"timeout_ms":300000}`,
			}}},
			FinishReason: "tool_calls", Model: "coding-model", Usage: map[string]any{"input_tokens": 11, "output_tokens": 5},
		}, nil
	}
	if len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Role != "tool" {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("coding receipt was not returned to the model")
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "implemented and verified"}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	return agentsdk.ConversationStepResult{
		Message:      agentsdk.ConversationStepMessage{Role: "assistant", Content: "implemented and verified"},
		FinishReason: "stop", Model: "coding-model", Usage: map[string]any{"input_tokens": 7, "output_tokens": 3},
	}, nil
}

type testCodingRuntime struct {
	mu       sync.Mutex
	requests []agentsdk.ConversationCodingRequest
	closed   []agentsdk.ConversationCodingScope
}

func (runtime *testCodingRuntime) ExecuteConversationCoding(_ context.Context, request agentsdk.ConversationCodingRequest) (agentsdk.ConversationToolResult, error) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	runtime.requests = append(runtime.requests, request)
	if request.Tool != "coding_process_run" || request.IdempotencyKey == "" || request.Reconcile || !json.Valid(request.Arguments) {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("unexpected coding request: %+v", request)
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"kind":"process_result","status":"exited","output":"ok","exit_code":0}`)}, nil
}

func (runtime *testCodingRuntime) CloseConversationCodingScope(_ context.Context, scope agentsdk.ConversationCodingScope) error {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	runtime.closed = append(runtime.closed, scope)
	return nil
}

func TestRunUsesProductionLoopAndExactCodingConfirmation(t *testing.T) {
	model := &testModel{}
	runtime := &testCodingRuntime{}
	result, err := Run(t.Context(), Request{
		SessionID: "case-001", Prompt: "Implement the requested change.", Model: model, CodingRuntime: runtime,
		Timeout: 5 * time.Second, PollInterval: time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.ProfileVersion != ProfileVersion || result.Output != "implemented and verified" || result.Run.Status != "completed" {
		t.Fatalf("unexpected headless result: %+v", result)
	}
	if result.Run.Metrics.ModelCalls != 2 || result.Run.Metrics.ToolCalls != 1 || result.Run.Metrics.ConfirmationDecisions != 1 {
		t.Fatalf("production execution metrics are incomplete: %+v", result.Run.Metrics)
	}
	if len(result.Run.Steps) != 2 || len(result.Run.Steps[0].Calls) != 1 || result.Run.Steps[0].Calls[0].Confirmation == nil || result.Run.Steps[0].Calls[0].Status != "completed" {
		t.Fatalf("write confirmation or receipt was not persisted: %+v", result.Run.Steps)
	}
	runtime.mu.Lock()
	requests := append([]agentsdk.ConversationCodingRequest(nil), runtime.requests...)
	closed := append([]agentsdk.ConversationCodingScope(nil), runtime.closed...)
	runtime.mu.Unlock()
	if len(requests) != 1 || len(closed) != 1 || requests[0].Scope != closed[0] || requests[0].Scope.RunID != result.RunID {
		t.Fatalf("coding scope was not exact or was repeated: requests=%+v closed=%+v", requests, closed)
	}
	model.mu.Lock()
	requestsToModel := append([]agentsdk.ConversationStepRequest(nil), model.requests...)
	model.mu.Unlock()
	if len(requestsToModel) != 2 || len(requestsToModel[0].Messages) == 0 || !strings.Contains(requestsToModel[0].Messages[0].Content, "autonomous coding agent") || !strings.Contains(requestsToModel[0].Messages[0].Content, "coding_process_run") {
		t.Fatalf("versioned coding instructions were not supplied: %+v", requestsToModel)
	}
}

func TestNormalizeRejectsNonAgentModelAndInvalidLimits(t *testing.T) {
	runtime := &testCodingRuntime{}
	plain := conversationModelFunc(func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		return agentsdk.ConversationModelResult{}, nil
	})
	if _, err := normalize(Request{SessionID: "case", Prompt: "task", Model: plain, CodingRuntime: runtime}); err == nil || !strings.Contains(err.Error(), "tool calls") {
		t.Fatalf("non-Agent model was accepted: %v", err)
	}
	if _, err := normalize(Request{SessionID: "case", Prompt: "task", Model: &testModel{}, CodingRuntime: runtime, MaxToolCalls: 65}); err == nil || !strings.Contains(err.Error(), "limits") {
		t.Fatalf("invalid budget was accepted: %v", err)
	}
}

type conversationModelFunc func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error)

func (model conversationModelFunc) GenerateConversation(ctx context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return model(ctx, request)
}

var _ agentsdk.ConversationModel = conversationModelFunc(nil)
var _ agentsdk.ConversationAgentModel = (*testModel)(nil)
var _ agentsdk.ConversationModelCapabilitiesProvider = (*testModel)(nil)
var _ agentsdk.ConversationModelOutputLimiter = (*testModel)(nil)
var _ agentsdk.ConversationCodingRuntime = (*testCodingRuntime)(nil)
