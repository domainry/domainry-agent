package model

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// TestHTTPModelAdapterConformance is the single protocol-neutral acceptance
// suite for every route exposed by HTTPFactory. The helpers deliberately run
// the same assertions against chat_completions, messages, and responses so a
// new protocol cannot claim registration while skipping one execution mode.
func TestHTTPModelAdapterConformance(t *testing.T) {
	t.Run("block", runModelAdapterBlockConformance)
	t.Run("stream_text_and_usage", runModelAdapterStreamTextAndUsageConformance)
	t.Run("stream_tool_call_delta", runModelAdapterToolDeltaConformance)
	t.Run("structured_output", runModelAdapterStructuredOutputConformance)
	t.Run("provider_error_mapping", runModelAdapterErrorMappingConformance)
	t.Run("deadline_and_cancel", runModelAdapterCancellationConformance)
	t.Run("interrupted_stream_classification", runModelAdapterInterruptedStreamConformance)
}

func runModelAdapterStructuredOutputConformance(t *testing.T) {
	const structured = `{"goal":"ship","facts":["frozen"]}`
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		t.Run(protocol, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				switch protocol {
				case ConversationProtocolMessages:
					_, _ = w.Write([]byte(`{"type":"message","role":"assistant","model":"served","content":[{"type":"text","text":"{\"goal\":\"ship\",\"facts\":[\"frozen\"]}"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":5}}`))
				case ConversationProtocolResponses:
					_, _ = w.Write([]byte(`{"status":"completed","model":"served","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"{\"goal\":\"ship\",\"facts\":[\"frozen\"]}"}]}],"usage":{"input_tokens":3,"output_tokens":5}}`))
				default:
					_, _ = w.Write([]byte(`{"model":"served","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"{\"goal\":\"ship\",\"facts\":[\"frozen\"]}"}}],"usage":{"prompt_tokens":3,"completion_tokens":5}}`))
				}
			}))
			defer server.Close()
			adapter, err := NewConversationModel(ConversationModelConfig{Protocol: protocol, URL: server.URL, Model: "selected", StructuredOutput: true, Client: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			if !adapter.ConversationModelCapabilities().StructuredOutput {
				t.Fatal("structured-output route did not declare its capability")
			}
			result, err := adapter.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{
				Purpose: "summary", MaxOutputBytes: 1024,
				Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: providerPrincipalContext("return the frozen object")}},
			})
			if err != nil || result.Content != structured || len(result.Usage) == 0 || !json.Valid([]byte(result.Content)) {
				t.Fatalf("structured result=%+v err=%v", result, err)
			}
		})
	}
}
