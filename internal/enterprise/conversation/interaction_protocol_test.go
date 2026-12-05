package conversation

import (
	"encoding/json"
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func interactionTestDefinition() agentsdk.ConversationToolDefinition {
	return agentsdk.ConversationToolDefinition{
		Key: "request_input", Version: "1", ActionKey: "conversation.input", Effect: "read", Idempotency: "natural",
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"question":{"type":"string"}},"required":["question"],"additionalProperties":false}`),
		OutputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: 1000, MaxOutputBytes: 4096,
	}
}

func TestInteractionRegistryFreezesDefinitionAndInputHandlerRoundTripsAnswer(t *testing.T) {
	definition := interactionTestDefinition()
	handler, err := NewInputInteractionHandler(definition)
	if err != nil {
		t.Fatal(err)
	}
	registry, err := NewInteractionRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	resolved, found, err := registry.Resolve(definition)
	if err != nil || !found {
		t.Fatalf("resolve found=%t err=%v", found, err)
	}
	prompt, err := resolved.PrepareInteraction(agentsdk.ConversationToolCall{ID: "call-1", Name: definition.Key, Arguments: `{"question":"Which quarter?","choices":["Q1","Q2"]}`})
	if err != nil || prompt.Kind() != "input" || prompt.Question() != "Which quarter?" || len(prompt.Choices()) != 2 || !resolved.DescribeInteraction().Exclusive() {
		t.Fatalf("prompt=%+v err=%v", prompt, err)
	}
	result, err := resolved.CompleteInteraction(agentsdk.ConversationInteraction{ID: "interaction-1", Kind: "input", Tool: definition.Key, ToolVersion: definition.Version, Status: "answered", Answer: "Q2"})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := resolved.PrincipalAnswer(result)
	if err != nil || answer != "Q2" {
		t.Fatalf("answer=%q err=%v", answer, err)
	}

	changed := definition
	changed.ActionKey = "conversation.changed"
	if _, found, err = registry.Resolve(changed); !found || !errors.Is(err, ErrInteractionContractChanged) {
		t.Fatalf("changed definition found=%t err=%v", found, err)
	}
}

func TestInteractionRegistryRejectsDuplicateAndInvalidInput(t *testing.T) {
	handler, err := NewInputInteractionHandler(interactionTestDefinition())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = NewInteractionRegistry(handler, handler); !errors.Is(err, ErrInteractionRegistryInvalid) {
		t.Fatalf("duplicate registry error=%v", err)
	}
	if _, err = handler.PrepareInteraction(agentsdk.ConversationToolCall{Name: interactionTestDefinition().Key, Arguments: `{"question":""}`}); !errors.Is(err, ErrInteractionInputInvalid) {
		t.Fatalf("invalid prompt error=%v", err)
	}
}
