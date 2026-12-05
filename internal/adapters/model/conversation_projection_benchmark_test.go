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

func benchmarkConversationProjectionFixture(messageCount int, protocol string) (*ConversationModel, agentsdk.ConversationModelRequest) {
	model := &ConversationModel{config: ConversationModelConfig{Provider: "fixture", Protocol: protocol, Model: "benchmark-model", MaxOutputTokens: 1024}}
	messages := make([]agentsdk.ConversationModelMessage, messageCount)
	for index := range messages {
		messages[index] = agentsdk.ConversationModelMessage{Role: "user", Content: providerPrincipalContext(fmt.Sprintf("benchmark message %03d", index))}
	}
	return model, agentsdk.ConversationModelRequest{Purpose: "reply", MaxOutputBytes: 64 << 10, Messages: messages}
}
