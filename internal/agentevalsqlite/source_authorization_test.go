package agentevalsqlite

import (
	"encoding/json"
	"fmt"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestEvaluationSourceAuthorizationUsesOneBoundedCollectionOperation(t *testing.T) {
	definition := evidenceProgressToolDefinitions()[0]
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			ids := make([]string, size)
			requests := make([]agentsdk.ConversationToolRequest, size)
			results := make([]agentsdk.ConversationToolResult, size)
			for index := range ids {
				ids[index] = fmt.Sprintf("source-%d", index)
				requests[index] = agentsdk.ConversationToolRequest{Call: agentsdk.ConversationToolCall{Name: definition.Key}, Definition: definition}
				results[index] = agentsdk.ConversationToolResult{Status: "completed"}
			}
			resultIDs, available, authorizations, itemErrors, err := authorizeStaticEvaluationSources(t.Context(), ids, requests, results, []agentsdk.ConversationToolDefinition{definition}, "revision-1")
			if err != nil || len(resultIDs) != size || len(available) != size || len(authorizations) != size || len(itemErrors) != size {
				t.Fatalf("batch size %d shape failed: ids=%d available=%d authorizations=%d errors=%d err=%v", size, len(resultIDs), len(available), len(authorizations), len(itemErrors), err)
			}
			for index := range ids {
				if resultIDs[index] != ids[index] || !available[index] || !authorizations[index].Granted || authorizations[index].Revision != "revision-1" || itemErrors[index] != nil {
					t.Fatalf("batch item %d was not authorized exactly: id=%q available=%v authorization=%+v err=%v", index, resultIDs[index], available[index], authorizations[index], itemErrors[index])
				}
			}
		})
	}
}

func TestEvaluationSourceAuthorizationTreatsSchemaObjectOrderAsNonSemantic(t *testing.T) {
	definition := evidenceProgressToolDefinitions()[0]
	reordered := definition
	reordered.InputSchema = json.RawMessage(`{"additionalProperties":false,"required":["key"],"properties":{"key":{"type":"string"}},"type":"object"}`)
	reordered.OutputSchema = json.RawMessage(`{"required":["status"],"type":"object","additionalProperties":false,"properties":{"status":{"type":"string"}}}`)
	_, available, authorizations, itemErrors, err := authorizeStaticEvaluationSources(
		t.Context(),
		[]string{"source-1"},
		[]agentsdk.ConversationToolRequest{{Call: agentsdk.ConversationToolCall{Name: definition.Key}, Definition: reordered}},
		[]agentsdk.ConversationToolResult{{Status: "completed"}},
		[]agentsdk.ConversationToolDefinition{definition},
		"revision-1",
	)
	if err != nil || !available[0] || !authorizations[0].Granted || itemErrors[0] != nil {
		t.Fatalf("semantically identical Schema order was rejected: available=%v authorization=%+v itemErr=%v callErr=%v", available[0], authorizations[0], itemErrors[0], err)
	}
}

func TestEvaluationSourceAuthorizationRejectsChangedDefinitionPerItem(t *testing.T) {
	definition := evidenceProgressToolDefinitions()[0]
	changed := definition
	changed.ActionKey += ".changed"
	_, available, authorizations, itemErrors, err := authorizeStaticEvaluationSources(
		t.Context(),
		[]string{"source-1"},
		[]agentsdk.ConversationToolRequest{{Call: agentsdk.ConversationToolCall{Name: definition.Key}, Definition: changed}},
		[]agentsdk.ConversationToolResult{{Status: "completed"}},
		[]agentsdk.ConversationToolDefinition{definition},
		"revision-1",
	)
	if err != nil || available[0] || authorizations[0].Granted || itemErrors[0] == nil {
		t.Fatalf("changed definition was not isolated: available=%v authorization=%+v itemErr=%v callErr=%v", available[0], authorizations[0], itemErrors[0], err)
	}
}
