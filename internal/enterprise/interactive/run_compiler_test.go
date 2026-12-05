package interactive

import (
	"encoding/json"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/harness"
)

func TestRunCompilerFreezesDurableInteractiveInput(t *testing.T) {
	model, err := freezeReference("interactive-model", "v1", map[string]any{"model": "reasoner"})
	if err != nil {
		t.Fatal(err)
	}
	principal := modulehost.Principal{Known: true, TenantID: "tenant-1", UserID: "user-1", RoleKey: "operator", AuthorizationRevision: "auth-1", AuthorizedActionKey: "agent.interactive.run"}
	request := RunCompileRequest{
		RunID: "interactive-1", SessionID: "session-1", IdempotencyKey: "request-1", Message: strings.Repeat("review ", 128), Model: model, HandlerDigest: harness.NewDigest([]byte("test-handler")), ReleaseDigest: harness.NewDigest([]byte("test-release")),
		Authorization: modulehost.InteractiveAuthorization{
			Principal:  principal,
			Context:    agentsdk.GlobalContext{ContractVersion: "1", ContextRevision: "context-1", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference()},
			Agent:      agentsdk.AgentSchema{Key: "assistant", Version: "4", InteractiveOutputSchema: map[string]any{"type": "object"}, ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 8, MaxToolCalls: 4}},
			Candidates: []agentsdk.RouteCandidate{{RouteType: agentsdk.AgentRouteTask, TargetKey: "review", Version: "1"}}, AllowedTools: []string{"records.query"},
		},
	}
	envelope, err := NewRunCompiler().Compile(request)
	if err != nil {
		t.Fatal(err)
	}
	if envelope.Mode() != harness.RunModeInteractive || envelope.ID() != request.RunID || !strings.Contains(string(envelope.Input().Payload()), "review") {
		t.Fatalf("unexpected Interactive envelope: id=%q mode=%q input=%s", envelope.ID(), envelope.Mode(), envelope.Input().Payload())
	}
	request.Authorization.Agent.InteractiveOutputSchema["type"] = "string"
	if strings.Contains(string(envelope.Policy().Snapshot().Payload()), `"type":"string"`) {
		t.Fatal("caller mutation changed frozen Interactive policy")
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var restored harness.RunEnvelope
	if err := json.Unmarshal(raw, &restored); err != nil || !envelope.Equal(restored) {
		t.Fatalf("round trip err=%v equal=%v", err, envelope.Equal(restored))
	}
	spec, err := DecodeRunEnvelope(restored)
	if err != nil {
		t.Fatal(err)
	}
	if spec.SessionID != request.SessionID || spec.IdempotencyKey != request.IdempotencyKey || spec.AuthorizationRevision != principal.AuthorizationRevision || spec.AuthorizedActionKey != principal.AuthorizedActionKey || spec.Model != model || len(spec.Candidates) != 1 {
		t.Fatalf("decoded execution spec=%+v", spec)
	}
}
