package application

import (
	"context"
	"strings"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
)

type stableCollaborationAuthorization struct {
	want, received string
}

func (a *stableCollaborationAuthorization) AuthorizeConversationTool(_ context.Context, in sdk.ConversationToolRequest) (sdk.ConversationToolAuthorization, error) {
	a.received = mustConversationDigest(in.Definition)
	return sdk.ConversationToolAuthorization{Granted: a.received == a.want}, nil
}

func TestPeerToolSchemasCompile(t *testing.T) {
	for _, d := range sdk.ConversationCollaborationTools() {
		if _, err := compileConversationTools(standardConversationToolProtocolRegistry(), []sdk.ConversationToolDefinition{d}); err != nil {
			t.Errorf("%s %s: %v", d.Key, d.InputSchema, err)
		}
		if _, err := compileConversationSchema(d.InputSchema); err != nil {
			t.Errorf("%s compile: %v", d.Key, err)
		}
	}
}

func TestPeerDelegationSchemaUsesEffectiveConversationLimits(t *testing.T) {
	definitions, err := conversationCollaborationToolsForOptions(ConversationOptions{
		MaxSteps: 4, MaxToolCalls: 6, MaxOutputBytes: 8192, RunTimeout: 5 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	var definition sdk.ConversationToolDefinition
	for _, candidate := range definitions {
		if candidate.Key == "agent_delegate" {
			definition = candidate
		}
	}
	compiled, err := compileConversationSchema(definition.InputSchema)
	if err != nil {
		t.Fatal(err)
	}
	valid := `{"agent_id":"worker-1","purpose":"Inspect SAFE-42","brief":{"version":1,"goal":"Inspect SAFE-42","deliverable":"A checklist result","audience":"The manager","constraints":["SAFE-42 only"],"completion_conditions":["Return one result"],"assumptions":[],"explicit_fields":["goal","constraints","completion_conditions"]},"input":"Inspect only SAFE-42","budget":{"max_steps":4,"max_tool_calls":6,"max_output_bytes":8192,"timeout_seconds":300}}`
	if err := validateToolJSON(compiled, []byte(valid)); err != nil {
		t.Fatalf("effective deployment limits rejected a valid delegation: %v", err)
	}
	for name, invalid := range map[string]string{
		"semantic brief provenance": strings.Replace(valid, `"explicit_fields":["goal","constraints","completion_conditions"]`, `"explicit_fields":["SAFE-42"]`, 1),
		"redundant inferred fields": strings.Replace(valid, `"explicit_fields":["goal","constraints","completion_conditions"]`, `"explicit_fields":["goal","constraints","completion_conditions"],"inferred_fields":["deliverable","audience","assumptions"]`, 1),
		"output bytes":              strings.Replace(valid, `"max_output_bytes":8192`, `"max_output_bytes":20000`, 1),
		"timeout":                   strings.Replace(valid, `"timeout_seconds":300`, `"timeout_seconds":301`, 1),
	} {
		if err := validateToolJSON(compiled, []byte(invalid)); err == nil {
			t.Errorf("model-facing schema accepted %s outside the runtime contract", name)
		}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{collaborationTools: definitions}})
	trusted, found := service.trustedCollaborationTool("agent_delegate")
	static, _ := collaborationTool("agent_delegate")
	if !found || mustConversationDigest(trusted) != mustConversationDigest(definition) || mustConversationDigest(trusted) == mustConversationDigest(static) {
		t.Fatal("execution and source auditing did not share the specialized delegation contract")
	}
	policy := &stableCollaborationAuthorization{want: mustConversationDigest(static)}
	service.options.PersonalAuthorizer = policy
	host := &collaborationToolHost{service: service}
	authorization, err := host.AuthorizeConversationTool(t.Context(), sdk.ConversationToolRequest{
		Authority: sdk.ConversationAuthority{Known: true}, Definition: trusted,
	})
	if err != nil || !authorization.Granted || !authorization.ConfirmationRequired || policy.received != policy.want {
		t.Fatal("runtime schema specialization changed stable action authorization", authorization, err)
	}
}
