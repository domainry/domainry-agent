package model

import (
	"encoding/json"
	"reflect"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationModelConstructorDoesNotMutateSharedReasoningConfiguration(t *testing.T) {
	efforts := []string{" low ", "HIGH"}
	want := append([]string(nil), efforts...)
	config := ConversationModelConfig{
		Protocol: ConversationProtocolResponses, URL: "https://models.example.test/v1/responses", Model: "reasoner",
		ReasoningEfforts: efforts, DefaultReasoningEffort: "high",
	}
	if _, err := NewConversationModel(config); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(efforts, want) {
		t.Fatalf("constructor mutated caller-owned reasoning efforts: got=%v want=%v", efforts, want)
	}
}

func TestConversationModelDeclaresCapabilitiesAndEncodesReasoningForEveryProtocol(t *testing.T) {
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		t.Run(protocol, func(t *testing.T) {
			model, err := NewConversationModel(ConversationModelConfig{
				Protocol: protocol, URL: "https://models.example.test/v1", Model: "reasoner",
				ContextTokenLimit: 128000, ImageInput: true, StructuredOutput: true,
				ReasoningEfforts: []string{"high", "low"}, DefaultReasoningEffort: "high",
				NoToolReasoningEffort: "low", NoToolMaxOutputTokens: 512, MaxOutputTokens: 4096,
			})
			if err != nil {
				t.Fatal(err)
			}
			capabilities := model.ConversationModelCapabilities()
			if capabilities.ContextTokenLimit != 128000 || !capabilities.ImageInput || !capabilities.StructuredOutput || !capabilities.ProtocolContinuation || len(capabilities.ReasoningEfforts) != 2 || capabilities.ReasoningEfforts[0] != "high" || capabilities.ReasoningEfforts[1] != "low" || model.ConversationModelNoToolReasoningEffort() != "low" || model.ConversationModelNoToolMaxOutputTokens() != 512 {
				t.Fatalf("unexpected capabilities: %+v", capabilities)
			}
			request := agentsdk.ConversationStepRequest{
				Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: providerPrincipalContext("solve")}}, ModelIdentity: model.ConversationModelIdentity(), ModelCapabilities: capabilities,
				ReasoningEffort: "high", IdempotencyKey: "capability-test", MaxOutputBytes: 1024, MaxOutputTokens: 512, MaxArgumentBytes: 1024, MaxToolCalls: 1,
			}
			payload, err := model.stepPayload(request)
			if err != nil {
				t.Fatal(err)
			}
			switch protocol {
			case ConversationProtocolChat:
				if payload["reasoning_effort"] != "high" || payload["max_tokens"] != 512 {
					t.Fatalf("chat reasoning missing: %#v", payload)
				}
			case ConversationProtocolMessages:
				if payload["output_config"].(map[string]any)["effort"] != "high" || payload["max_tokens"] != 512 {
					t.Fatalf("messages reasoning missing: %#v", payload)
				}
			case ConversationProtocolResponses:
				if payload["reasoning"].(map[string]any)["effort"] != "high" || payload["max_output_tokens"] != 512 {
					t.Fatalf("responses reasoning missing: %#v", payload)
				}
			}
			request.ReasoningEffort = "unsupported"
			if _, err = model.ConversationStepInputBytes(request); err == nil {
				t.Fatal("unsupported reasoning effort was accepted")
			}
		})
	}
}

func TestConversationModelTokenEstimatorUsesTheExactReplyProtocolPayload(t *testing.T) {
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		t.Run(protocol, func(t *testing.T) {
			model, err := NewConversationModel(ConversationModelConfig{
				Protocol: protocol, URL: "https://models.example.test/v1", Model: "token-estimator",
				ContextTokenLimit: 128000, MaxOutputTokens: 4096,
			})
			if err != nil {
				t.Fatal(err)
			}
			request := agentsdk.ConversationModelRequest{
				Messages: []agentsdk.ConversationModelMessage{{Role: "system", Content: "stable instructions"}, {Role: "user", Content: providerPrincipalContext("measure this request")}},
				Purpose:  "reply", ModelIdentity: model.ConversationModelIdentity(), ModelCapabilities: model.ConversationModelCapabilities(),
				IdempotencyKey: "token-estimate", MaxOutputBytes: 4096,
			}
			payload, err := model.conversationPayloadForSizing(request)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			estimate, err := model.EstimateConversationInputTokens(request)
			if err != nil || estimate.SerializedBytes() != len(raw) || estimate.InputTokenUpperBound() != len(raw) || estimate.ExactTokenizer() {
				t.Fatalf("estimate bytes=%d tokens=%d exact=%t wire=%d err=%v", estimate.SerializedBytes(), estimate.InputTokenUpperBound(), estimate.ExactTokenizer(), len(raw), err)
			}
		})
	}
}

func TestConversationModelIdentityChangesWithCapabilityContract(t *testing.T) {
	first, _ := NewConversationModel(ConversationModelConfig{URL: "https://models.example.test/v1", Model: "same", ContextTokenLimit: 64000})
	second, _ := NewConversationModel(ConversationModelConfig{URL: "https://models.example.test/v1", Model: "same", ContextTokenLimit: 128000})
	if first.ConversationModelIdentity() == second.ConversationModelIdentity() {
		t.Fatal("capability contract did not change the frozen model identity")
	}
}

func TestConversationModelIdentityChangesWithNoToolStepPolicy(t *testing.T) {
	base := ConversationModelConfig{URL: "https://models.example.test/v1", Model: "same", MaxOutputTokens: 4096, ReasoningEfforts: []string{"high", "low"}, DefaultReasoningEffort: "high"}
	first, err := NewConversationModel(base)
	if err != nil {
		t.Fatal(err)
	}
	base.NoToolReasoningEffort, base.NoToolMaxOutputTokens = "low", 1024
	second, err := NewConversationModel(base)
	if err != nil {
		t.Fatal(err)
	}
	if first.ConversationModelIdentity() == second.ConversationModelIdentity() {
		t.Fatal("no-Tool step policy did not change the frozen model identity")
	}
}

func TestConversationModelRejectsInvalidNoToolStepPolicy(t *testing.T) {
	base := ConversationModelConfig{URL: "https://models.example.test/v1", Model: "same", MaxOutputTokens: 4096, ReasoningEfforts: []string{"high"}, DefaultReasoningEffort: "high"}
	base.NoToolReasoningEffort = "low"
	if _, err := NewConversationModel(base); err == nil {
		t.Fatal("undeclared no-Tool reasoning effort was accepted")
	}
	base.NoToolReasoningEffort = ""
	for _, limit := range []int{4096, 4097} {
		base.NoToolMaxOutputTokens = limit
		if _, err := NewConversationModel(base); err == nil {
			t.Fatalf("non-narrow no-Tool output limit %d was accepted", limit)
		}
	}
}

func TestConversationModelCapabilityEnvironment(t *testing.T) {
	t.Setenv("AGENT_CONVERSATION_CONTEXT_TOKENS", "128000")
	t.Setenv("AGENT_CONVERSATION_IMAGE_INPUT", "true")
	t.Setenv("AGENT_CONVERSATION_STRUCTURED_OUTPUT", "true")
	t.Setenv("AGENT_CONVERSATION_PROTOCOL_CONTINUATION", "false")
	t.Setenv("AGENT_CONVERSATION_REASONING_EFFORTS", "high, low")
	t.Setenv("AGENT_CONVERSATION_REASONING_EFFORT", "high")
	t.Setenv("AGENT_CONVERSATION_NO_TOOL_REASONING_EFFORT", "low")
	t.Setenv("AGENT_CONVERSATION_NO_TOOL_MAX_OUTPUT_TOKENS", "1024")
	t.Setenv("AGENT_CONVERSATION_TOOL_CHOICE_MODE", "auto")
	t.Setenv("AGENT_CONVERSATION_CHAT_MAX_OUTPUT_TOKENS_FIELD", ConversationChatMaxCompletion)
	config := ConversationModelConfigFromEnvironment()
	if config.ContextTokenLimit != 128000 || !config.ImageInput || !config.StructuredOutput || !config.DisableProtocolContinuation || len(config.ReasoningEfforts) != 2 || config.DefaultReasoningEffort != "high" || config.NoToolReasoningEffort != "low" || config.NoToolMaxOutputTokens != 1024 || config.ToolChoiceMode != ConversationToolChoiceAuto || config.ChatMaxOutputTokensField != ConversationChatMaxCompletion {
		t.Fatalf("capability environment was not retained: %+v", config)
	}
}
