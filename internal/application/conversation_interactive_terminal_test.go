package application

import (
	"encoding/json"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func interactiveTerminalTestInput(t *testing.T, request agentsdk.InteractiveRequest) agentsdk.ConversationStepRequest {
	t.Helper()
	projection := interactiveConversationProjection(interactiveConversationReferencePayload{
		Version: 1, Context: request.Context, Candidates: request.Candidates, ReadableFields: request.ReadableFields, OutputSchema: request.OutputSchema,
	})
	definition := agentsdk.ConversationContextSourceDefinition{Key: interactiveConversationRequestSourceKey, Kind: agentsdk.ConversationContextKindHostData, Scope: agentsdk.ConversationContextScopeConversation, Trust: agentsdk.ConversationContextTrustData}
	requestMessage, err := conversationContextSourceMessage(definition, agentsdk.ConversationContextSourceContent{Version: "one", Content: conversationJSONText(projection)}, contextSourceMessageTestRequest(definition.Scope))
	if err != nil {
		t.Fatal(err)
	}
	return agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "system", Content: interactiveConversationProtocol, ContextSourceKey: interactiveConversationProtocolSourceKey},
			{Role: agentharness.ContextDataRole, Content: requestMessage, ContextSourceKey: interactiveConversationRequestSourceKey},
		},
		Context: &agentsdk.ConversationContextManifest{Sources: []agentsdk.ConversationContextSourceReference{
			{Key: interactiveConversationProtocolSourceKey, MessageIndex: 0},
			{Key: interactiveConversationRequestSourceKey, MessageIndex: 1},
		}},
	}
}

func interactiveTerminalTestContract(t *testing.T, request agentsdk.InteractiveRequest, run agentsdk.ConversationRun) (interactiveTerminalContract, error) {
	t.Helper()
	return interactiveConversationTerminalContract(standardConversationToolProtocolRegistry(), interactiveTerminalTestInput(t, request), run, interactiveConversationReferencePayload{
		Version: 1, Context: request.Context, Candidates: request.Candidates, ReadableFields: request.ReadableFields, OutputSchema: request.OutputSchema,
	})
}

func TestInteractiveTerminalBindsProposalIdentityAndValidatesOnlyBusinessInput(t *testing.T) {
	request := agentsdk.InteractiveRequest{
		Context: agentsdk.GlobalContext{RecordID: "account-one"},
		Candidates: []agentsdk.RouteCandidate{{
			RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", Version: "v2", ObjectKey: "quota_account",
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"amount": map[string]any{"type": "integer", "minimum": 1}},
				"required": []any{"amount"}, "additionalProperties": false,
			},
		}},
	}
	run := agentsdk.ConversationRun{Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{}}}
	contract, err := interactiveTerminalTestContract(t, request, run)
	if err != nil {
		t.Fatal(err)
	}
	if !contract.active || len(contract.routes) != 1 || len(contract.definitions) != 2 {
		t.Fatalf("terminal contract=%#v", contract)
	}
	routeTool := ""
	for key := range contract.routes {
		routeTool = key
	}
	for _, definition := range contract.definitions {
		if definition.Key != routeTool {
			continue
		}
		raw := string(definition.InputSchema)
		if !strings.Contains(raw, `"amount"`) || strings.Contains(raw, `"object_key"`) || strings.Contains(raw, `"record_id"`) {
			t.Fatalf("proposal terminal leaked host-bound identity: %s", raw)
		}
	}
	resolution := contract.resolve([]agentsdk.ConversationToolCall{{
		ID: "terminal-one", Name: routeTool,
		Arguments: `{"message":"已准备充值提案","input":{"data":{"amount":250}}}`,
	}})
	if !resolution.seen || resolution.err != nil || !resolution.route {
		t.Fatalf("resolution=%#v", resolution)
	}
	var envelope interactiveConversationEnvelope
	if err = json.Unmarshal([]byte(resolution.content), &envelope); err != nil || envelope.Route == nil {
		t.Fatalf("content=%s err=%v", resolution.content, err)
	}
	if envelope.Route.TargetKey != "quota.topup" || envelope.Route.TargetVersion != "v2" || envelope.Route.Input["object_key"] != "quota_account" || envelope.Route.Input["record_id"] != "account-one" {
		t.Fatalf("host route binding=%#v", envelope.Route)
	}
	data, _ := envelope.Route.Input["data"].(map[string]any)
	if data == nil || data["amount"] == nil {
		t.Fatalf("proposal data=%#v", data)
	}

	invalid := contract.resolve([]agentsdk.ConversationToolCall{{
		ID: "terminal-two", Name: routeTool,
		Arguments: `{"message":"已准备充值提案","input":{"amount":250}}`,
	}})
	if !invalid.seen || invalid.err == nil || invalid.content != "" {
		t.Fatalf("invalid proposal terminal was accepted: %#v", invalid)
	}
}

func TestInteractiveTerminalRejectsParallelBusinessCall(t *testing.T) {
	request := agentsdk.InteractiveRequest{}
	run := agentsdk.ConversationRun{Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{}}}
	contract, err := interactiveTerminalTestContract(t, request, run)
	if err != nil {
		t.Fatal(err)
	}
	resolution := contract.resolve([]agentsdk.ConversationToolCall{
		{ID: "read", Name: "get_record", Arguments: `{}`},
		{ID: "terminal", Name: interactiveAnswerTerminalTool, Arguments: `{"message":"done"}`},
	})
	if !resolution.seen || resolution.err == nil {
		t.Fatalf("parallel terminal call was accepted: %#v", resolution)
	}
}

func TestInteractiveAnswerTerminalSeparatesMachineValuesFromProse(t *testing.T) {
	request := agentsdk.InteractiveRequest{OutputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"recalled_fact": map[string]any{"type": "string"}},
		"required": []any{"recalled_fact"}, "additionalProperties": false,
	}}
	run := agentsdk.ConversationRun{Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{InteractiveOutputSchema: request.OutputSchema}}}
	contract, err := interactiveTerminalTestContract(t, request, run)
	if err != nil {
		t.Fatal(err)
	}
	description := contract.definitions[0].Description
	for _, fragment := range []string{"complete answer", "never replace requested content", "Structured fields are machine outputs", "without labels, explanations, citations"} {
		if !strings.Contains(description, fragment) {
			t.Fatalf("answer terminal omitted %q: %s", fragment, description)
		}
	}
}

func TestInteractiveTerminalRouteToolsExposeDistinctLifecycleSemantics(t *testing.T) {
	request := agentsdk.InteractiveRequest{
		Candidates: []agentsdk.RouteCandidate{
			{RouteType: agentsdk.AgentRouteTask, TargetKey: "vendor.review", Version: "v1", InputSchema: map[string]any{"type": "object"}},
			{RouteType: agentsdk.AgentRouteWorkflow, TargetKey: "vendor.onboard", Version: "v2", InputSchema: map[string]any{"type": "object"}},
			{RouteType: agentsdk.AgentRouteProposal, TargetKey: "vendor.submit", ObjectKey: "vendor", InputSchema: map[string]any{"type": "object"}},
		},
	}
	run := agentsdk.ConversationRun{Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{}}}
	contract, err := interactiveTerminalTestContract(t, request, run)
	if err != nil {
		t.Fatal(err)
	}
	definitions := map[string]string{}
	for _, definition := range contract.definitions {
		definitions[definition.Key] = definition.Description
	}
	checks := map[string][]string{
		"domainry_interactive_route_task_000":     {"durable asynchronous agent task", "never replace it with a direct proposal"},
		"domainry_interactive_route_workflow_001": {"published workflow", "not an agent task"},
		"domainry_interactive_route_proposal_002": {"draft proposal", "does not start an agent task", "never rediscover them through business_catalog", "instead of rereading it"},
	}
	for key, fragments := range checks {
		description, ok := definitions[key]
		if !ok {
			t.Fatalf("missing semantic route tool %q: %#v", key, definitions)
		}
		for _, fragment := range fragments {
			if !strings.Contains(description, fragment) {
				t.Fatalf("route tool %q omitted %q: %s", key, fragment, description)
			}
		}
	}
}
