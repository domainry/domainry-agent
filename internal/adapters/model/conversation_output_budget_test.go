package model

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConfiguredOutputBudgetReachesTextAndToolRequests(t *testing.T) {
	t.Setenv("AGENT_CONVERSATION_PROVIDER", "gateway")
	t.Setenv("AGENT_CONVERSATION_PROTOCOL", "chat_completions")
	t.Setenv("AGENT_CONVERSATION_MODEL", "reasoning-model")
	t.Setenv("AGENT_CONVERSATION_MODEL_API_KEY", "test-key")
	t.Setenv("AGENT_CONVERSATION_MAX_OUTPUT_TOKENS", "16384")
	t.Setenv("AGENT_CONVERSATION_CHAT_MAX_OUTPUT_TOKENS_FIELD", ConversationChatMaxTokens)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.MaxTokens != 16384 {
			t.Errorf("configured text output budget missing: %+v, %v", payload, err)
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"complete"}}]}`))
	}))
	defer server.Close()
	config := ConversationModelConfigFromEnvironment()
	config.URL = server.URL
	config.BaseURL = ""
	model, err := NewConversationModel(config)
	if err != nil {
		t.Fatal(err)
	}
	_, err = model.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{Purpose: "summary", MaxOutputBytes: 1024, Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: providerPrincipalContext("test")}}})
	if err != nil {
		t.Fatal(err)
	}
	input := executionTestRequest(model)
	for _, budget := range []int{0, 8192, 32768} {
		input.MaxOutputTokens = budget
		payload, err := model.stepPayload(input)
		want := 16384
		if budget > 0 {
			want = min(want, budget)
		}
		if err != nil || payload[ConversationChatMaxTokens] != want || payload[ConversationChatMaxCompletion] != nil {
			t.Fatalf("step budget=%d, payload=%v, err=%v", budget, payload, err)
		}
	}
	for _, value := range []string{"invalid", "0", "-1"} {
		t.Setenv("AGENT_CONVERSATION_MAX_OUTPUT_TOKENS", value)
		config.MaxOutputTokens = ConversationModelConfigFromEnvironment().MaxOutputTokens
		if _, err = NewConversationModel(config); err == nil {
			t.Fatalf("invalid output budget %q was silently defaulted", value)
		}
	}
}

func TestGatewayChatOutputBudgetFieldIsExplicitAndIdentityBound(t *testing.T) {
	base := ConversationModelConfig{
		Provider: ConversationProviderGateway, Protocol: ConversationProtocolChat,
		URL: "https://models.example.test/v1/chat/completions", APIKey: "test-key", Model: "reasoning-model",
	}
	if _, err := NewConversationModel(base); err == nil {
		t.Fatal("Gateway chat model accepted an inferred output-token field")
	}
	base.ChatMaxOutputTokensField = "unknown"
	if _, err := NewConversationModel(base); err == nil {
		t.Fatal("Gateway chat model accepted an unknown output-token field")
	}
	base.ChatMaxOutputTokensField = ConversationChatMaxTokens
	maxTokens, err := NewConversationModel(base)
	if err != nil {
		t.Fatal(err)
	}
	base.ChatMaxOutputTokensField = ConversationChatMaxCompletion
	maxCompletion, err := NewConversationModel(base)
	if err != nil {
		t.Fatal(err)
	}
	if maxTokens.ConversationModelIdentity() == maxCompletion.ConversationModelIdentity() {
		t.Fatal("chat output-token wire field did not change model identity")
	}
}

func TestProviderOutputUsageAboveFrozenBudgetIsTerminal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"model":"served","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"complete"}}],"usage":{"prompt_tokens":3,"completion_tokens":9}}`))
	}))
	defer upstream.Close()
	model, err := NewConversationModel(ConversationModelConfig{
		Protocol: ConversationProtocolChat, URL: upstream.URL, Model: "reasoning-model", MaxOutputTokens: 8, Client: upstream.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = model.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{
		Purpose: "summary", MaxOutputBytes: 1024,
		Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: providerPrincipalContext("test")}},
	})
	var failure agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &failure) {
		t.Fatalf("output-budget breach was not classified: %v", err)
	}
	details := failure.ConversationModelFailureDetails()
	if details.ErrorCode != "provider_output_budget_exceeded" || details.Retryable || details.Usage["completion_tokens"] != float64(9) {
		t.Fatalf("output-budget failure details=%+v", details)
	}
}

func TestStreamedProviderOutputUsageAboveStepBudgetIsTerminal(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		body := executionFrame(map[string]any{"model": "served", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"role": "assistant", "content": "complete"}}}}) +
			executionFrame(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}}) +
			executionFrame(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 3, "completion_tokens": 9}}) +
			"data: [DONE]\n\n"
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()
	model, err := NewConversationModel(ConversationModelConfig{
		Protocol: ConversationProtocolChat, URL: upstream.URL, Model: "reasoning-model", MaxOutputTokens: 32, Client: upstream.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	request := executionTestRequest(model)
	request.Tools = nil
	request.MaxOutputTokens = 8
	_, err = model.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil })
	var failure agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &failure) {
		t.Fatalf("streamed output-budget breach was not classified: %v", err)
	}
	details := failure.ConversationModelFailureDetails()
	if details.ErrorCode != "provider_output_budget_exceeded" || details.Retryable || details.Usage["completion_tokens"] != float64(9) {
		t.Fatalf("streamed output-budget failure details=%+v", details)
	}
}

func TestStrictToolProviderOutputUsageAboveStepBudgetIsTerminalBeforePreview(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body := strictChatResponse("tool_calls", "", "calculate", `{"expression":"1 + 2"}`)
		body = strings.Replace(body, `"completion_tokens":4`, `"completion_tokens":9`, 1)
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()
	model, err := NewConversationModel(ConversationModelConfig{
		Protocol: ConversationProtocolChat, URL: upstream.URL, Model: "reasoning-model", MaxOutputTokens: 32,
		StructuredOutput: true, ToolChoiceMode: ConversationToolChoiceStrictExact, Client: upstream.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	request := executionTestRequest(model)
	request.RequireToolCall = true
	request.MaxOutputTokens = 8
	events := 0
	_, err = model.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error {
		events++
		return nil
	})
	var failure agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &failure) {
		t.Fatalf("strict Tool output-budget breach was not classified: %v", err)
	}
	details := failure.ConversationModelFailureDetails()
	if details.ErrorCode != "provider_output_budget_exceeded" || details.Retryable || details.Usage["completion_tokens"] != float64(9) || events != 0 {
		t.Fatalf("strict Tool output-budget failure details=%+v events=%d", details, events)
	}
}

func TestTruncationIsExplicitAndNeverCompletesPartialToolCalls(t *testing.T) {
	state := newExecutionStream(agentsdk.ConversationStepRequest{}, func(agentsdk.ConversationModelEvent) error { return nil })
	state.usage = map[string]any{"completion_tokens": 4096}
	state.calls[0] = &executionCall{call: agentsdk.ConversationToolCall{ID: "partial", Name: "write", Arguments: `{"incomplete":`}}
	err := state.complete("length")
	var details agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &details) || details.ConversationModelFailureDetails().ErrorCode != "model_output_truncated" || details.ConversationModelFailureDetails().Usage["completion_tokens"] != 4096 || state.finished {
		t.Fatalf("truncated tool request was not rejected with usage: %v", err)
	}
	_, err = decodeChat([]byte(`{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"partial"}}],"usage":{"completion_tokens":4096}}`))
	if !errors.As(err, &details) || details.ConversationModelFailureDetails().ErrorCode != "model_output_truncated" {
		t.Fatalf("text truncation was not classified: %v", err)
	}
}

func TestStreamingByteBudgetFailuresAreTerminalAndPreserveUsage(t *testing.T) {
	state := newExecutionStream(agentsdk.ConversationStepRequest{MaxOutputBytes: 3, MaxArgumentBytes: 3, MaxToolCalls: 1}, func(agentsdk.ConversationModelEvent) error { return nil })
	state.usage = map[string]any{"completion_tokens": 7}
	for _, err := range []error{state.textDelta("four"), state.argumentDelta(0, "four")} {
		var failure agentsdk.ConversationModelFailureProvider
		if !errors.As(err, &failure) {
			t.Fatalf("streaming byte-budget failure was not classified: %v", err)
		}
		details := failure.ConversationModelFailureDetails()
		if details.ErrorCode != "model_output_truncated" || details.Retryable || details.Usage["completion_tokens"] != 7 {
			t.Fatalf("streaming byte-budget failure details=%+v", details)
		}
	}
}
