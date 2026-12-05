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
			Principal: agentsdk.PrincipalReference{TenantID: "tenant", UserID: "user", RoleKey: "tenant_admin"},
		},
		ReadableFields: []string{"limit", "account"},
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
		Authority:  agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "tenant_admin"},
		References: []agentsdk.ConversationReference{reference},
	}
	sources := InteractiveConversationContextSources(8192)
	if len(sources) != 2 {
		t.Fatalf("sources=%#v", sources)
	}
	protocol, err := sources[0].ReadConversationContext(t.Context(), sourceRequest)
	if err != nil || !strings.Contains(protocol.Content, "terminal tool") ||
		!strings.Contains(protocol.Content, "never copy or invent") ||
		!strings.Contains(protocol.Content, "not a business record") ||
		!strings.Contains(protocol.Content, "business read tools before the terminal") ||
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
	if err != nil || !strings.Contains(data.Content, `"record_id":"account-one"`) || !strings.Contains(data.Content, `"object_key":"quota_account"`) || !strings.Contains(data.Content, `"readable_fields":["account","limit"]`) || !strings.Contains(data.Content, `"terminal_routes":[{"route_type":"proposal","target_key":"quota.topup","target_version":"v2"}]`) || !strings.Contains(data.Content, `"route_contract_sha256":"`) || !strings.Contains(data.Content, `"interactive_output_contract"`) || !strings.Contains(data.Content, "approved") || strings.Contains(data.Content, `"input_schema"`) || strings.Contains(data.Content, `"amount"`) || strings.Contains(data.Content, `"interactive_output_schema"`) || strings.Contains(data.Content, "tenant_admin") {
		t.Fatalf("data=%#v err=%v", data, err)
	}
	if data.UpdatedAt != protocol.UpdatedAt {
		t.Fatalf("interactive context sentinels differ: protocol=%s data=%s", protocol.UpdatedAt, data.UpdatedAt)
	}
	definition := sources[1].ConversationContextSourceDefinition()
	if definition.Trust != agentsdk.ConversationContextTrustData || definition.Kind != agentsdk.ConversationContextKindHostData {
		t.Fatalf("dynamic context became trusted instructions: %#v", definition)
	}
	manifest := agentsdk.ConversationContextSourceReference{Version: data.Version, ContentHash: mustConversationDigest(data.Content)}
	if err = sources[1].AuthorizeConversationContext(t.Context(), sourceRequest, manifest); err != nil {
		t.Fatal(err)
	}
	sourceRequest.Authority.RoleKey = "support_reader"
	if _, err = sources[1].ReadConversationContext(t.Context(), sourceRequest); err == nil {
		t.Fatal("role change reused stale interactive context")
	}
}

func TestInteractiveConversationContextRejectsInvalidReadableFields(t *testing.T) {
	base := agentsdk.InteractiveRequest{
		Context: agentsdk.GlobalContext{
			EntrypointKey: "assistant.global", AgentKey: "assistant", ObjectKey: "quota_account",
			Principal: agentsdk.PrincipalReference{TenantID: "tenant", UserID: "user"},
		},
	}
	for _, test := range []struct {
		name      string
		objectKey string
		fields    []string
	}{
		{name: "missing object", fields: []string{"limit"}},
		{name: "duplicate", objectKey: "quota_account", fields: []string{"limit", "limit"}},
		{name: "blank", objectKey: "quota_account", fields: []string{""}},
		{name: "oversized", objectKey: "quota_account", fields: []string{strings.Repeat("x", agentsdk.AgentRouteCandidateKeyMaxBytes+1)}},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := base
			request.Context.ObjectKey = test.objectKey
			request.ReadableFields = test.fields
			if _, err := interactiveConversationReference(request); err == nil {
				t.Fatalf("invalid readable fields accepted: %#v", request)
			}
		})
	}
}
