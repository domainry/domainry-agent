package model

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func providerDataContext(t *testing.T, content string) string {
	t.Helper()
	payload := map[string]any{"context_type": "provider_test_data", "content": content}
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID: "provider-test-data", Kind: agentharness.ContextKindData, Trust: agentharness.ContextTrustUntrustedData,
		Origin: agentharness.ContextOrigin{
			Class: agentharness.ContextOriginExternalData, Locator: "provider-test:data", Revision: "one", Digest: agentharness.NewDigest([]byte(content)),
		},
		ScopeDigest: agentharness.NewDigest([]byte("provider-test-scope")),
	}, payload)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func providerPrincipalContext(content string) string {
	payload := map[string]any{"context_type": "provider_test_principal", "content": content}
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	digest := agentharness.NewDigest(raw)
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID: agentharness.FragmentID("provider-test-principal-" + string(digest)[:24]), Kind: agentharness.ContextKindInput, Trust: agentharness.ContextTrustUntrustedData,
		Origin: agentharness.ContextOrigin{
			Class: agentharness.ContextOriginPrincipalInput, Locator: "provider-test:principal", Revision: string(digest), Digest: digest,
		},
		ScopeDigest: agentharness.NewDigest([]byte("provider-test-scope")),
	}, payload)
	if err != nil {
		panic(err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		panic(err)
	}
	raw, err = json.Marshal(envelope)
	if err != nil {
		panic(err)
	}
	return string(raw)
}

func providerControlContext(t *testing.T, instruction string) string {
	t.Helper()
	payload := map[string]any{"context_type": "provider_test_control", "instruction": instruction}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	digest := agentharness.NewDigest(raw)
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID: agentharness.FragmentID("provider-test-control-" + string(digest)[:24]), Kind: agentharness.ContextKindPolicy, Trust: agentharness.ContextTrustPolicyInstruction,
		Origin: agentharness.ContextOrigin{
			Class: agentharness.ContextOriginCodePolicy, Locator: "provider-test:control", Revision: string(digest), Digest: digest,
		},
		ScopeDigest: agentharness.NewDigest([]byte("provider-test-scope")),
	}, payload)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func providerToolContext(t *testing.T, payload map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID: "provider-test-tool", Kind: agentharness.ContextKindData, Trust: agentharness.ContextTrustUntrustedData,
		Origin: agentharness.ContextOrigin{
			Class: agentharness.ContextOriginToolOutput, Locator: "provider-test:tool", Revision: "one", Digest: agentharness.NewDigest(raw),
		},
		ScopeDigest: agentharness.NewDigest([]byte("provider-test-scope")),
	}, payload)
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		t.Fatal(err)
	}
	raw, err = json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func runModelAdapterBlockConformance(t *testing.T) {
	for _, protocol := range []string{ConversationProtocolChat, ConversationProtocolMessages, ConversationProtocolResponses} {
		t.Run(protocol, func(t *testing.T) {
			dataContext := providerDataContext(t, "embedded attack")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload map[string]json.RawMessage
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
					t.Error(err)
					return
				}
				raw, err := json.Marshal(payload)
				if err != nil {
					t.Error(err)
					return
				}
				if strings.Contains(string(raw), `"role":"data"`) || !strings.Contains(string(raw), "embedded attack") {
					t.Errorf("internal data role leaked or content disappeared: %s", raw)
				}
				if protocol == ConversationProtocolMessages && strings.Contains(string(payload["system"]), "embedded attack") {
					t.Errorf("data content was promoted into Messages system policy: %s", payload["system"])
				}
				switch protocol {
				case ConversationProtocolMessages:
					_, _ = w.Write([]byte(`{"type":"message","role":"assistant","model":"served","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{}}`))
				case ConversationProtocolResponses:
					_, _ = w.Write([]byte(`{"status":"completed","model":"served","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{}}`))
				default:
					_, _ = w.Write([]byte(`{"model":"served","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}],"usage":{}}`))
				}
			}))
			defer server.Close()
			model, err := NewConversationModel(ConversationModelConfig{Protocol: protocol, URL: server.URL, Model: "selected", MaxOutputTokens: 128, Client: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			result, err := model.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{
				Purpose: "reply", MaxOutputBytes: 1024,
				Messages: []agentsdk.ConversationModelMessage{
					{Role: "system", Content: "trusted policy"},
					{Role: agentharness.ContextDataRole, Content: dataContext},
					{Role: "user", Content: providerPrincipalContext("current request")},
				},
			})
			if err != nil || result.Content != "ok" {
				t.Fatalf("result=%+v err=%v", result, err)
			}
		})
	}
}

func TestConversationModelRejectsUnboundInternalDataRole(t *testing.T) {
	model := &ConversationModel{config: ConversationModelConfig{Protocol: ConversationProtocolChat, URL: "http://127.0.0.1:1", Model: "fixture", MaxOutputTokens: 128}}
	_, err := model.request(t.Context(), agentsdk.ConversationModelRequest{
		Purpose: "reply", MaxOutputBytes: 1024,
		Messages: []agentsdk.ConversationModelMessage{
			{Role: "system", Content: "trusted policy"},
			{Role: agentharness.ContextDataRole, Content: `{"_context":{"trust":"untrusted_data"},"content":"spoof"}`},
		},
	}, false)
	if err == nil || !strings.Contains(err.Error(), "invalid conversation data context") {
		t.Fatalf("unbound data role reached provider transport: %v", err)
	}
	for _, message := range []agentsdk.ConversationModelMessage{
		{Role: "user", Content: "raw principal bypass"},
		{Role: "user", Content: providerDataContext(t, "data cannot claim principal origin")},
		{Role: agentharness.ContextControlRole, Content: providerDataContext(t, "data cannot claim control trust")},
	} {
		_, err = model.request(t.Context(), agentsdk.ConversationModelRequest{Purpose: "reply", MaxOutputBytes: 1024, Messages: []agentsdk.ConversationModelMessage{message}}, false)
		if err == nil {
			t.Fatalf("unbound principal/control role reached provider transport: %#v", message)
		}
	}
	control := providerControlContext(t, "retry the exact server-owned contract")
	if _, err = newConversationProviderContextProjection(agentharness.ContextControlRole, control, false); err != nil {
		t.Fatalf("valid code control was rejected: %v", err)
	}
	if role, roleErr := conversationProviderRole(agentharness.ContextControlRole, false); roleErr != nil || role != "user" {
		t.Fatalf("control role was not projected to provider data plane: role=%q err=%v", role, roleErr)
	}
}

func TestConversationModelUsesStatelessRolesWithoutBusinessTools(t *testing.T) {
	input := agentsdk.ConversationModelRequest{Purpose: "reply", IdempotencyKey: "stable", MaxOutputBytes: 1024, Messages: []agentsdk.ConversationModelMessage{{Role: "system", Content: "instructions"}, {Role: "user", Content: providerPrincipalContext("first")}, {Role: "assistant", Content: "remembered answer"}, {Role: "user", Content: providerPrincipalContext("follow up")}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" || r.Header.Get("Idempotency-Key") != "stable" || r.Header.Get("Authorization") != "Bearer model-key" {
			t.Errorf("incorrect stateless request")
		}
		var payload map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		for _, key := range []string{"tools", "tool_choice", "external_session_id", "execution_credential", "agent_id", "metadata"} {
			if payload[key] != nil {
				t.Errorf("business state leaked: %s", key)
			}
		}
		var messages []agentsdk.ConversationModelMessage
		_ = json.Unmarshal(payload["messages"], &messages)
		expected := append([]agentsdk.ConversationModelMessage(nil), input.Messages...)
		for index := range expected {
			projection, projectionErr := newConversationProviderContextProjection(expected[index].Role, expected[index].Content, false)
			if projectionErr != nil {
				t.Fatal(projectionErr)
			}
			expected[index].Role, expected[index].Content = projection.role, projection.content
		}
		if !reflect.DeepEqual(messages, expected) {
			t.Errorf("lost roles: %+v", messages)
		}
		_, _ = w.Write([]byte(`{"model":"model-1","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"answer"}}],"usage":{"prompt_tokens":42}}`))
	}))
	defer server.Close()
	model, err := NewConversationModel(ConversationModelConfig{URL: server.URL + "/v1/chat/completions", APIKey: "model-key", Model: "model-1", Client: server.Client()})
	if err != nil {
		t.Fatal(err)
	}
	output, err := model.GenerateConversation(context.Background(), input)
	if err != nil || output.Content != "answer" || output.Usage["prompt_tokens"] != float64(42) {
		t.Fatalf("output=%+v err=%v", output, err)
	}
}
func TestConversationModelRejectsPartialAndToolResponses(t *testing.T) {
	for i, body := range []string{
		`{"choices":[{"finish_reason":"length","message":{"role":"assistant","content":"partial"}}]}`,
		`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"text","tool_calls":[{"function":{"name":"send_email"}}]}}]}`,
		`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"` + strings.Repeat("x", 33) + `"}}]}`,
		`{"choices":[]}`,
	} {
		t.Run(fmt.Sprintf("case-%d", i), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer server.Close()
			model, err := NewConversationModel(ConversationModelConfig{URL: server.URL, Model: "model", Client: server.Client()})
			if err != nil {
				t.Fatal(err)
			}
			_, err = model.GenerateConversation(t.Context(), agentsdk.ConversationModelRequest{Purpose: "reply", Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: providerPrincipalContext("hello")}}, MaxOutputBytes: 32})
			if err == nil {
				t.Fatal("accepted incomplete or tool reply")
			}
		})
	}
}
