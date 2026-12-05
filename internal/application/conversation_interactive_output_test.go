package application

import (
	"encoding/json"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func TestInteractiveConversationOutputContractRejectsDefinitionDrift(t *testing.T) {
	approved := map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"enum": []any{"approved"}}}}
	released := map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"enum": []any{"released"}}}}
	requestContent := conversationJSONText(interactiveConversationContextProjection{InteractiveOutputContract: compactInteractiveOutputSchema(approved), InteractiveOutputSHA256: interactiveOutputContractDigest(approved)})
	requestDefinition := agentsdk.ConversationContextSourceDefinition{Key: interactiveConversationRequestSourceKey, Kind: agentsdk.ConversationContextKindHostData, Scope: agentsdk.ConversationContextScopeConversation, Trust: agentsdk.ConversationContextTrustData}
	requestMessage, err := conversationContextSourceMessage(requestDefinition, agentsdk.ConversationContextSourceContent{Version: "one", Content: requestContent}, contextSourceMessageTestRequest(requestDefinition.Scope))
	if err != nil {
		t.Fatal(err)
	}
	input := agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "system", Content: interactiveConversationProtocol, ContextSourceKey: interactiveConversationProtocolSourceKey},
			{Role: agentharness.ContextDataRole, Content: requestMessage, ContextSourceKey: interactiveConversationRequestSourceKey},
		},
		Context: &agentsdk.ConversationContextManifest{Sources: []agentsdk.ConversationContextSourceReference{
			{Key: interactiveConversationProtocolSourceKey, MessageIndex: 0},
			{Key: interactiveConversationRequestSourceKey, MessageIndex: 1},
		}},
	}
	run := agentsdk.ConversationRun{Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{InteractiveOutputSchema: approved}}}
	if _, _, active, err := interactiveConversationOutputContract(input, run); err != nil || !active {
		t.Fatalf("matching contract active=%t err=%v", active, err)
	}
	run.Agent.Profile.InteractiveOutputSchema = released
	if _, _, active, err := interactiveConversationOutputContract(input, run); err == nil || !active {
		t.Fatalf("drifted contract active=%t err=%v", active, err)
	}
}

func TestCompactInteractiveOutputSchemaIsDeterministicAndSmaller(t *testing.T) {
	schema := map[string]any{
		"type": "object", "oneOf": []any{
			map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
				"answer_value": map[string]any{"anyOf": []any{
					map[string]any{"type": "string", "pattern": `^[0-9]+(?:\.[0-9]+)?$`},
					map[string]any{"type": "string", "enum": []any{"approved", "released"}},
				}},
				"evidence_ref": map[string]any{"type": "string", "minLength": 1},
			}, "required": []any{"answer_value", "evidence_ref"}},
		},
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	contract := compactInteractiveOutputSchema(schema)
	var rendered strings.Builder
	renderedOK := renderCompactInteractiveSchema(&rendered, schema, 0)
	if contract == "" || len(contract) >= len(raw)*3/4 || !containsAll(contract, "oneOf(", `"answer_value":`, `string & enum("approved"|"released")`, ";no-extra") {
		t.Fatalf("compact contract=%q bytes=%d raw=%d rendered_ok=%t rendered=%q", contract, len(contract), len(raw), renderedOK, rendered.String())
	}
	reordered := map[string]any{"oneOf": schema["oneOf"], "type": "object"}
	if compactInteractiveOutputSchema(reordered) != contract {
		t.Fatal("compact interactive output contract is not deterministic")
	}
}

func TestCompactInteractiveOutputSchemaPreservesCombinedConstraints(t *testing.T) {
	schema := map[string]any{"type": "number", "enum": []any{1, 2}, "minimum": 2}
	contract := compactInteractiveOutputSchema(schema)
	if !containsAll(contract, "number(min=2)", "enum(1|2)") {
		t.Fatalf("combined constraints were weakened: %q", contract)
	}
	array := compactInteractiveOutputSchema(map[string]any{"type": "array", "minItems": 2, "uniqueItems": true})
	if !containsAll(array, "array", "min=2", "unique=true") {
		t.Fatalf("untyped array items lost constraints: %q", array)
	}
}

func TestCompactInteractiveOutputSchemaFallsBackWithoutLosingUnsupportedRules(t *testing.T) {
	schema := map[string]any{"$ref": "#/$defs/result", "$defs": map[string]any{"result": map[string]any{"type": "string"}}}
	contract := compactInteractiveOutputSchema(schema)
	if !containsAll(contract, "json=", `"$ref"`, `"$defs"`) {
		t.Fatalf("unsupported schema was weakened: %q", contract)
	}
}

func containsAll(value string, fragments ...string) bool {
	for _, fragment := range fragments {
		if !strings.Contains(value, fragment) {
			return false
		}
	}
	return true
}

func TestInteractiveConversationRouteResponseIsProtocolScoped(t *testing.T) {
	content := `{"message":"handoff","route":{"route_type":"agent_task","target_key":"vendor.review"}}`
	input := agentsdk.ConversationStepRequest{Context: &agentsdk.ConversationContextManifest{Sources: []agentsdk.ConversationContextSourceReference{{Key: interactiveConversationProtocolSourceKey}}}}
	if !interactiveConversationRouteResponse(input, content) {
		t.Fatal("authorized interactive route was treated as a direct answer")
	}
	if interactiveConversationRouteResponse(agentsdk.ConversationStepRequest{}, content) {
		t.Fatal("generic conversation JSON bypassed direct-answer citation checks")
	}
	if interactiveConversationRouteResponse(input, `{"message":"direct answer"}`) || interactiveConversationRouteResponse(input, `not-json`) {
		t.Fatal("direct or malformed output was treated as an interactive route")
	}
}
