package application

import (
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestInteractiveConversationOutputContractRejectsDefinitionDrift(t *testing.T) {
	approved := map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"enum": []any{"approved"}}}}
	released := map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"enum": []any{"released"}}}}
	requestContent := conversationJSONText(interactiveConversationContextProjection{InteractiveOutputSchema: approved})
	requestDefinition := agentsdk.ConversationContextSourceDefinition{Key: interactiveConversationRequestSourceKey, Kind: agentsdk.ConversationContextKindHostData, Scope: agentsdk.ConversationContextScopeConversation, Trust: agentsdk.ConversationContextTrustData}
	requestMessage := conversationContextSourceMessage(requestDefinition, agentsdk.ConversationContextSourceContent{Version: "one", Content: requestContent})
	input := agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "system", Content: interactiveConversationProtocol, ContextSourceKey: interactiveConversationProtocolSourceKey},
			{Role: "system", Content: requestMessage, ContextSourceKey: interactiveConversationRequestSourceKey},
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
