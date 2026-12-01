package application

import (
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestInteractiveConversationContextSeparatesProtocolDataAndAuthority(t *testing.T) {
	request := agentsdk.InteractiveRequest{
		SessionID: "session", IdempotencyKey: "request", Message: "top up quota",
		Context: agentsdk.GlobalContext{
			ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "revision-one",
			EntrypointKey: "assistant.global", AgentKey: "assistant", RouteKey: "quota.detail",
			ObjectKey: "quota_account", RecordID: "account-one", AvailableOperations: []string{"action:quota.topup"},
			Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user", RoleKey: "workspace_admin"},
		},
		Candidates: []agentsdk.RouteCandidate{{
			RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", Version: "v2", ObjectKey: "quota_account",
			ReadableFields: []string{"account", "limit"},
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"amount": map[string]any{"type": "integer"}},
				"required": []any{"amount"}, "additionalProperties": false,
			},
		}},
		OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"answer_value": map[string]any{"enum": []any{"approved"}}}},
	}
	reference, err := interactiveConversationReference(request)
	if err != nil {
		t.Fatal(err)
	}
	sourceRequest := agentsdk.ConversationContextSourceRequest{
		Authority:  agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", WorkspaceID: "workspace", UserID: "user", RoleKey: "workspace_admin"},
		References: []agentsdk.ConversationReference{reference},
	}
	sources := InteractiveConversationContextSources(8192)
	if len(sources) != 2 {
		t.Fatalf("sources=%#v", sources)
	}
	protocol, err := sources[0].ReadConversationContext(t.Context(), sourceRequest)
	if err != nil || !strings.Contains(protocol.Content, "one JSON object") ||
		!strings.Contains(protocol.Content, "discover only missing facts") ||
		!strings.Contains(protocol.Content, "not a business record") ||
		!strings.Contains(protocol.Content, "still read required current records") ||
		strings.Contains(protocol.Content, "account-one") {
		t.Fatalf("protocol=%#v err=%v", protocol, err)
	}
	if len(protocol.Content) > sources[0].ConversationContextSourceDefinition().MaxBytes {
		t.Fatalf("protocol exceeds source budget: bytes=%d max=%d", len(protocol.Content), sources[0].ConversationContextSourceDefinition().MaxBytes)
	}
	if protocol.UpdatedAt.IsZero() || protocol.UpdatedAt.UnixMilli() == 0 {
		t.Fatalf("protocol source uses an invalid manifest timestamp: %s", protocol.UpdatedAt)
	}
	data, err := sources[1].ReadConversationContext(t.Context(), sourceRequest)
	if err != nil || !strings.Contains(data.Content, `"record_id":"account-one"`) || !strings.Contains(data.Content, `"target_key":"quota.topup"`) || !strings.Contains(data.Content, `"target_version":"v2"`) || strings.Contains(data.Content, `"version":"v2"`) || !strings.Contains(data.Content, `"object_key":"quota_account"`) || !strings.Contains(data.Content, `"readable_fields":["account","limit"]`) || !strings.Contains(data.Content, `"input_schema":{"additionalProperties":false`) || !strings.Contains(data.Content, `"amount":{"type":"integer"}`) || !strings.Contains(data.Content, `"interactive_output_contract"`) || !strings.Contains(data.Content, "approved") || strings.Contains(data.Content, `"interactive_output_schema"`) || strings.Contains(data.Content, "workspace_admin") {
		t.Fatalf("data=%#v err=%v", data, err)
	}
	if data.UpdatedAt != protocol.UpdatedAt {
		t.Fatalf("interactive context sentinels differ: protocol=%s data=%s", protocol.UpdatedAt, data.UpdatedAt)
	}
	definition := sources[1].ConversationContextSourceDefinition()
	if definition.Trust != agentsdk.ConversationContextTrustData || definition.Kind != agentsdk.ConversationContextKindHostData {
		t.Fatalf("dynamic context became trusted instructions: %#v", definition)
	}
	manifest := agentsdk.ConversationContextSourceReference{Version: data.Version, ContentHash: conversationDigest(data.Content)}
	if err = sources[1].AuthorizeConversationContext(t.Context(), sourceRequest, manifest); err != nil {
		t.Fatal(err)
	}
	sourceRequest.Authority.RoleKey = "support_reader"
	if _, err = sources[1].ReadConversationContext(t.Context(), sourceRequest); err == nil {
		t.Fatal("role change reused stale interactive context")
	}
}
