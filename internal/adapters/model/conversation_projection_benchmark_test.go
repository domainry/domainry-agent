//go:build !race

package model

import (
	"encoding/json"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

var benchmarkConversationProviderPayload []byte

// BenchmarkConversationProviderProjection measures the exact provider wire
// projection, including immutable context validation and JSON serialization.
// Network time and provider latency are deliberately outside this benchmark.
func BenchmarkConversationProviderProjection(b *testing.B) {
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		for _, messageCount := range []int{1, 10, 100} {
			b.Run(fmt.Sprintf("%s/messages_%03d", protocol, messageCount), func(b *testing.B) {
				model, request := benchmarkConversationProjectionFixture(messageCount, protocol)
				removed := 0
				for _, message := range request.Messages {
					projection, err := newConversationProviderContextProjection(message.Role, message.Content, false)
					if err != nil {
						b.Fatal(err)
					}
					removed += len(message.Content) - len(projection.content)
				}
				b.ReportAllocs()
				b.ResetTimer()
				for iteration := 0; iteration < b.N; iteration++ {
					payload, err := model.conversationPayloadForSizing(request)
					if err != nil {
						b.Fatalf("project Conversation provider payload: %v", err)
					}
					benchmarkConversationProviderPayload, err = json.Marshal(payload)
					if err != nil {
						b.Fatalf("encode Conversation provider payload: %v", err)
					}
				}
				b.ReportMetric(float64(messageCount), "messages/op")
				b.ReportMetric(float64(removed), "manifest_bytes_removed/op")
				b.ReportMetric(float64(len(benchmarkConversationProviderPayload)), "wire_bytes/op")
			})
		}
	}
}

func TestConversationProviderProjectionAllocationBudget(t *testing.T) {
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		t.Run(protocol, func(t *testing.T) {
			model, request := benchmarkConversationProjectionFixture(100, protocol)
			var projectionErr error
			allocations := testing.AllocsPerRun(5, func() {
				var payload map[string]any
				payload, projectionErr = model.conversationPayloadForSizing(request)
				if projectionErr == nil {
					benchmarkConversationProviderPayload, projectionErr = json.Marshal(payload)
				}
			})
			if projectionErr != nil {
				t.Fatal(projectionErr)
			}
			if allocations > 17_000 {
				t.Fatalf("Conversation provider projection allocation regression: got %.0f allocs/op, budget 17000", allocations)
			}
		})
	}
}

// BenchmarkConversationFailedToolContinuationProjection measures the recovery
// wire path that validates, drops and reconstructs one opaque Provider
// continuation after a failed Tool result. It performs no network I/O.
func BenchmarkConversationFailedToolContinuationProjection(b *testing.B) {
	states := map[string]json.RawMessage{
		ConversationProtocolChat:      json.RawMessage(`{"reasoning_content":"failed-chat-reasoning"}`),
		ConversationProtocolMessages:  json.RawMessage(`[{"type":"thinking","thinking":"failed-messages-reasoning","signature":"signed"},{"type":"tool_use","id":"call","name":"calculate","input":{"expression":"1 + 2"}}]`),
		ConversationProtocolResponses: json.RawMessage(`[{"id":"reasoning","type":"reasoning","summary":[],"encrypted_content":"failed-responses-reasoning"},{"type":"function_call","call_id":"call","name":"calculate","arguments":"{\"expression\":\"1 + 2\"}"}]`),
	}
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		b.Run(protocol, func(b *testing.B) {
			model, err := NewConversationModel(ConversationModelConfig{Protocol: protocol, URL: "https://example.test/model", Model: "benchmark-model"})
			if err != nil {
				b.Fatal(err)
			}
			request := executionTestRequest(model)
			call := agentsdk.ConversationToolCall{ID: "call", Name: "calculate", Arguments: `{"expression":"1 + 2"}`}
			request.Messages = append(request.Messages,
				agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{call}, ProviderState: states[protocol]},
				agentsdk.ConversationStepMessage{Role: "tool", ToolCallID: call.ID, IsError: true, Content: providerToolContext(b, map[string]any{"context_type": "provider_test_tool_result", "status": "failed", "error_code": "provider_unavailable"})},
			)
			b.ReportAllocs()
			b.ResetTimer()
			for iteration := 0; iteration < b.N; iteration++ {
				payload, payloadErr := model.stepPayload(request)
				if payloadErr != nil {
					b.Fatal(payloadErr)
				}
				benchmarkConversationProviderPayload, payloadErr = json.Marshal(payload)
				if payloadErr != nil {
					b.Fatal(payloadErr)
				}
			}
			b.ReportMetric(float64(len(benchmarkConversationProviderPayload)), "wire_bytes/op")
		})
	}
}

func benchmarkConversationProjectionFixture(messageCount int, protocol string) (*ConversationModel, agentsdk.ConversationModelRequest) {
	model := &ConversationModel{config: ConversationModelConfig{Provider: "fixture", Protocol: protocol, Model: "benchmark-model", MaxOutputTokens: 1024, ChatMaxOutputTokensField: testConversationChatMaxOutputTokensField(protocol)}}
	messages := make([]agentsdk.ConversationModelMessage, messageCount)
	for index := range messages {
		messages[index] = agentsdk.ConversationModelMessage{Role: "user", Content: providerPrincipalContext(fmt.Sprintf("benchmark message %03d", index))}
	}
	return model, agentsdk.ConversationModelRequest{Purpose: "reply", MaxOutputBytes: 64 << 10, Messages: messages}
}
