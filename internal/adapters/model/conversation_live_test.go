package model

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// Opt-in only: this test sends three real requests and may consume provider
// quota. It never prints credentials, prompts or raw provider responses.
func TestGatewayLiveConversation(t *testing.T) {
	if os.Getenv("AGENT_CONVERSATION_LIVE") != "1" {
		t.Skip("set AGENT_CONVERSATION_LIVE=1 and configure AGENT_PROVIDER_API_KEY for real model acceptance")
	}
	config := ConversationModelConfigFromEnvironment()
	if config.Provider == "" {
		config.Provider = ConversationProviderGateway
		config.APIKey = os.Getenv("AGENT_PROVIDER_API_KEY")
	}
	if config.Provider != ConversationProviderGateway {
		t.Fatal("live acceptance requires the Gateway provider")
	}
	if config.Model == "" {
		config.Model = "glm-5.3-flash-free"
	}
	config.MaxOutputTokens = 512
	model, err := NewConversationModel(config)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	first := agentsdk.ConversationModelRequest{Purpose: "reply", MaxOutputBytes: 4096, Messages: []agentsdk.ConversationModelMessage{{Role: "system", Content: "Follow the user's instructions concisely."}, {Role: "user", Content: providerPrincipalContext("The project code is AMBER-742. Reply with that exact code only.")}}}
	stream := func(input agentsdk.ConversationModelRequest) agentsdk.ConversationModelResult {
		var text strings.Builder
		chunks := 0
		result, err := model.StreamConversation(ctx, input, func(delta string) error { text.WriteString(delta); chunks++; return nil })
		if err != nil {
			t.Fatalf("live stream failed: %v", err)
		}
		if chunks < 1 || result.Content != text.String() || !strings.Contains(result.Content, "AMBER-742") {
			t.Fatal("live stream did not preserve the conversation fact")
		}
		return result
	}
	reply := stream(first)
	second := first
	second.Messages = append(append([]agentsdk.ConversationModelMessage(nil), first.Messages...), agentsdk.ConversationModelMessage{Role: "assistant", Content: reply.Content}, agentsdk.ConversationModelMessage{Role: "user", Content: providerPrincipalContext("What was the project code? Reply with the exact code only.")})
	stream(second)
	summary, err := model.GenerateConversation(ctx, agentsdk.ConversationModelRequest{Purpose: "summary", MaxOutputBytes: 4096, Messages: []agentsdk.ConversationModelMessage{{Role: "system", Content: "Return only a JSON object with goal, constraints, facts, decisions, open_items. goal is a string and all other fields are arrays of strings. No Markdown."}, {Role: "user", Content: providerPrincipalContext("Summarize: The project code is AMBER-742. Preserve the exact code in facts.")}}})
	if err != nil {
		t.Fatalf("live summary failed: %v", err)
	}
	var decoded struct {
		Goal                          string `json:"goal"`
		Constraints, Facts, Decisions []string
		OpenItems                     []string `json:"open_items"`
	}
	if json.Unmarshal([]byte(summary.Content), &decoded) != nil || !strings.Contains(strings.Join(decoded.Facts, " "), "AMBER-742") {
		t.Fatal("live summary did not return structured facts")
	}
	t.Logf("Gateway live acceptance passed: protocol=%s, model=%s; streaming, supplied history and structured summary", model.config.Protocol, model.config.Model)
}

// Opt-in only: this is a focused production-wire acceptance for providers
// that implement a required host Tool through a strict native function call.
func TestGatewayLiveRequiredStrictExactTool(t *testing.T) {
	if os.Getenv("AGENT_CONVERSATION_LIVE") != "1" {
		t.Skip("set AGENT_CONVERSATION_LIVE=1 and configure AGENT_PROVIDER_API_KEY for real model acceptance")
	}
	config := ConversationModelConfigFromEnvironment()
	config.Provider = ConversationProviderGateway
	if config.APIKey == "" {
		config.APIKey = os.Getenv("AGENT_PROVIDER_API_KEY")
	}
	config.Protocol = ConversationProtocolChat
	config.StructuredOutput = true
	config.ToolChoiceMode = ConversationToolChoiceStrictExact
	config.MaxOutputTokens = 2048
	model, err := NewConversationModel(config)
	if err != nil {
		t.Fatal(err)
	}
	schema := json.RawMessage(`{
		"type":"object",
		"properties":{
			"summary":{"type":"string","minLength":1},
			"data":{"type":"object","properties":{"current_contract":{"type":"string"},"decision":{"type":"string"},"deliverable":{"type":"string"},"evidence":{"type":"string"}},"required":["current_contract","decision","deliverable","evidence"],"additionalProperties":false},
			"conditions":{"type":"array","minItems":1,"items":{"type":"object","properties":{"verdict":{"enum":["met","unmet","unknown"]},"basis":{"type":"string","minLength":1}},"required":["verdict","basis"],"additionalProperties":false}}
		},
		"required":["summary","data","conditions"],
		"additionalProperties":false
	}`)
	request := agentsdk.ConversationStepRequest{
		ModelIdentity: model.ConversationModelIdentity(), ModelCapabilities: model.ConversationModelCapabilities(),
		ReasoningEffort: config.DefaultReasoningEffort, IdempotencyKey: "live-strict-exact-terminal-v1",
		MaxOutputBytes: 16 << 10, MaxOutputTokens: 2048, MaxArgumentBytes: 16 << 10, MaxToolCalls: 1,
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "system", Content: "Finish the current assessed task only through the required completion_submit host control."},
			{Role: "user", Content: providerPrincipalContext("Submit a concise completion for contract v3. The decision is ship, the deliverable is release report, the evidence is test receipt, and the single completion condition is met.")},
		},
		Tools:           []agentsdk.ConversationToolDefinition{{Key: "completion_submit", Version: "1", Description: "Submit the current direct task result. Put contract, decision, deliverable and evidence inside data, plus one verdict/basis item in conditions.", InputSchema: schema}},
		RequireToolCall: true,
	}
	events := []agentsdk.ConversationModelEvent{}
	result, err := model.StreamConversationStep(t.Context(), request, func(event agentsdk.ConversationModelEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil || result.FinishReason != "tool_calls" || result.Message.Content != "" || len(result.Message.ToolCalls) != 1 || len(events) != 2 {
		t.Fatalf("live strict exact Tool protocol failed: finish=%s calls=%d events=%d err=%v", result.FinishReason, len(result.Message.ToolCalls), len(events), err)
	}
	var arguments struct {
		Summary string `json:"summary"`
		Data    struct {
			CurrentContract string `json:"current_contract"`
			Decision        string `json:"decision"`
			Deliverable     string `json:"deliverable"`
			Evidence        string `json:"evidence"`
		} `json:"data"`
		Conditions []struct {
			Verdict, Basis string
		} `json:"conditions"`
	}
	if err = json.Unmarshal([]byte(result.Message.ToolCalls[0].Arguments), &arguments); err != nil || arguments.Summary == "" || arguments.Data.CurrentContract == "" || arguments.Data.Decision == "" || len(arguments.Conditions) != 1 || arguments.Conditions[0].Basis == "" {
		t.Fatalf("live strict exact Tool arguments were incomplete: err=%v", err)
	}
	t.Logf("Gateway required strict exact Tool acceptance passed: model=%s", model.config.Model)
}

// Opt-in only: this sends one real request matching a required-Tool retry
// after a completed prior Tool turn. It proves that the host correction stays
// in the leading system prefix accepted by the production Gateway wire.
func TestGatewayLiveRequiredStrictExactToolProtocolCorrection(t *testing.T) {
	if os.Getenv("AGENT_CONVERSATION_LIVE") != "1" {
		t.Skip("set AGENT_CONVERSATION_LIVE=1 and configure AGENT_PROVIDER_API_KEY for real model acceptance")
	}
	config := ConversationModelConfigFromEnvironment()
	config.Provider = ConversationProviderGateway
	if config.APIKey == "" {
		config.APIKey = os.Getenv("AGENT_PROVIDER_API_KEY")
	}
	config.Protocol = ConversationProtocolChat
	config.StructuredOutput = true
	config.ToolChoiceMode = ConversationToolChoiceStrictExact
	config.MaxOutputTokens = 2048
	model, err := NewConversationModel(config)
	if err != nil {
		t.Fatal(err)
	}
	nonce := time.Now().UnixNano()
	request := agentsdk.ConversationStepRequest{
		ConversationID: fmt.Sprintf("live-protocol-correction-%d", nonce),
		ModelIdentity:  model.ConversationModelIdentity(), ModelCapabilities: model.ConversationModelCapabilities(),
		ReasoningEffort: config.DefaultReasoningEffort, IdempotencyKey: fmt.Sprintf("live-protocol-correction-%d", nonce),
		MaxOutputBytes: 16 << 10, MaxOutputTokens: 2048, MaxArgumentBytes: 16 << 10, MaxToolCalls: 1,
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "system", Content: "Use completed Tool evidence and obey the exact required Tool contract."},
			{Role: "system", Content: "Host protocol correction attempt 2 for this unchanged step: the immediately preceding response was rejected with provider_tool_name_invalid. Do not repeat the rejected response. Call publish_report exactly once as a native function call and return no prose."},
			{Role: "user", Content: providerPrincipalContext("Publish the verified report.")},
			{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "read-call", Name: "read_record", Arguments: `{}`}}},
			{Role: "tool", ToolCallID: "read-call", Content: providerToolContext(t, map[string]any{"context_type": "live_protocol_retry_source", "status": "completed", "content": map[string]any{"verified": true}})},
		},
		Tools: []agentsdk.ConversationToolDefinition{{
			Key: "publish_report", Version: "1", Description: "Publish the verified report.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string","minLength":1}},"required":["summary"],"additionalProperties":false}`),
		}},
		RequireToolCall: true,
	}
	result, err := model.StreamConversationStep(t.Context(), request, func(agentsdk.ConversationModelEvent) error { return nil })
	if err != nil || result.FinishReason != "tool_calls" || result.Message.Content != "" || len(result.Message.ToolCalls) != 1 || result.Message.ToolCalls[0].Name != "publish_report" {
		t.Fatalf("live strict protocol correction failed: finish=%s calls=%d err=%v", result.FinishReason, len(result.Message.ToolCalls), err)
	}
	var arguments struct {
		Summary string `json:"summary"`
	}
	if err = json.Unmarshal([]byte(result.Message.ToolCalls[0].Arguments), &arguments); err != nil || strings.TrimSpace(arguments.Summary) == "" {
		t.Fatalf("live strict protocol correction returned invalid arguments: %v", err)
	}
	t.Logf("Gateway required strict protocol correction passed: model=%s", model.config.Model)
}
