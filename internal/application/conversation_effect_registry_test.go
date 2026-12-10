package application

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

func conversationEffectRegistryDefinition(key string) agentsdk.ConversationToolDefinition {
	return agentsdk.ConversationToolDefinition{
		Key: key, Version: "1", Description: "Read a registered test value", ActionKey: "test." + key, Effect: "read", Idempotency: "natural",
		InputSchema: []byte(`{"type":"object","additionalProperties":false}`), OutputSchema: []byte(`{"type":"object","additionalProperties":false}`), TimeoutMillis: 1000, MaxOutputBytes: 4096,
	}
}

func TestConversationEffectRegistryCompilesOnceAtStartup(t *testing.T) {
	first, second := conversationEffectRegistryDefinition("first_read"), conversationEffectRegistryDefinition("second_read")
	host := runPlannerToolHost{definition: first}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{second, first}, ExternalCallTimeout: 10 * time.Second}}})
	if err := service.assembleConversationEffectRuntime(); err != nil {
		t.Fatal(err)
	}
	if service.effectRegistry == nil || service.effectDispatcher == nil || service.effectRuntime == nil {
		t.Fatal("Conversation Effect Runtime was not assembled")
	}
	snapshot, err := service.effectRegistry.Snapshot()
	if err != nil || !snapshot.Valid() || len(snapshot.Descriptors()) != 4 {
		t.Fatalf("Registry snapshot=%+v err=%v", snapshot, err)
	}
	descriptors := snapshot.Descriptors()
	if descriptors[0].HandlerKey() != enterpriseconversation.MemoryEffectHandlerKey || descriptors[1].HandlerKey() != enterpriseconversation.MemorySnapshotEffectHandlerKey || descriptors[2].HandlerKey() != "conversation_tool.first_read" || descriptors[3].HandlerKey() != "conversation_tool.second_read" {
		t.Fatalf("Registry snapshot is not stable-sorted: %+v", descriptors)
	}
}

func TestConversationEffectRegistryRejectsDuplicateAndInvalidRegistrations(t *testing.T) {
	definition := conversationEffectRegistryDefinition("duplicate_read")
	host := runPlannerToolHost{definition: definition}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{definition, definition}, ExternalCallTimeout: time.Second}}})
	if err := service.assembleConversationEffectRuntime(); !errors.Is(err, harnessports.ErrEffectRegistryInvalid) {
		t.Fatalf("duplicate registration error=%v", err)
	}
	invalid := definition
	invalid.Effect, invalid.Idempotency = "write", "natural"
	service = bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolHost: host, ToolDefinitions: []agentsdk.ConversationToolDefinition{invalid}, ExternalCallTimeout: time.Second}}})
	if err := service.assembleConversationEffectRuntime(); err == nil {
		t.Fatal("invalid write Handler registration was accepted")
	}
}

func TestConversationToolCompilerReportsEveryInvalidBatchItem(t *testing.T) {
	first := agentsdk.ConversationPlanUpdateTool()
	first.Key = ""
	second := agentsdk.ConversationPlanUpdateTool()
	second.Key = "second"
	second.Effect = "write"
	second.Idempotency = "natural"

	_, err := compileConversationTools(standardConversationToolProtocolRegistry(), []agentsdk.ConversationToolDefinition{first, second})
	if err == nil {
		t.Fatal("invalid Tool batch compiled")
	}
	for _, path := range []string{"tools[0]", "tools[1].second"} {
		if !strings.Contains(err.Error(), path) {
			t.Errorf("Tool batch diagnostics omitted %s: %v", path, err)
		}
	}
}

func TestConversationToolRegistrationCatalogFreezesCompletionContract(t *testing.T) {
	definition := agentsdk.ConversationTaskCompletionSubmitTool()
	protocols := standardConversationToolProtocolRegistry()
	catalog, err := newConversationToolRegistrationCatalog(protocols, []agentsdk.ConversationToolDefinition{definition})
	if err != nil {
		t.Fatal(err)
	}
	if !catalog.accepts(definition) {
		t.Fatalf("completion registration digest=%s current=%s", conversationRegisteredToolDefinitionDigest(protocols, catalog.byKey[definition.Key]), conversationRegisteredToolDefinitionDigest(protocols, definition))
	}
}

func TestConversationCompletionSubmitUsesDedicatedProtocol(t *testing.T) {
	protocols := standardConversationToolProtocolRegistry()
	definitions := []agentsdk.ConversationToolDefinition{agentsdk.ConversationTaskCompletionSubmitTool()}
	for _, schema := range []json.RawMessage{nil, json.RawMessage(`{"type":"object","properties":{"verified":{"const":true}},"required":["verified"],"additionalProperties":false}`)} {
		definition, err := conversationTaskCompletionSubmitDefinition(schema)
		if err != nil {
			t.Fatal(err)
		}
		definitions = append(definitions, definition)
	}
	direct, err := conversationTaskCompletionSubmitContract(agentsdk.ConversationRun{ID: "run", BackgroundTask: &agentsdk.ConversationTaskExecution{
		TaskID: "task", CompletionMode: agentsdk.ConversationTaskCompletionModeAssessed,
	}})
	if err != nil {
		t.Fatal(err)
	}
	definitions = append(definitions, direct.Definition())
	for _, definition := range definitions {
		if !conversationToolUsesDedicatedTerminalProtocol(protocols, definition) || !conversationToolUsesDedicatedProtocol(protocols, definition) {
			t.Fatal("completion_submit was routed into the generic Effect Registry")
		}
		changed := definition
		changed.ActionKey += ".changed"
		if conversationToolUsesDedicatedProtocol(protocols, changed) {
			t.Fatal("changed completion_submit contract retained dedicated protocol ownership")
		}
	}
}

func TestConversationEffectRegistryCoversPublishedExecutableRegistrations(t *testing.T) {
	first, second := conversationEffectRegistryDefinition("first_read"), conversationEffectRegistryDefinition("second_read")
	interactionRegistry, err := assembleConversationInteractionRegistry()
	if err != nil {
		t.Fatal(err)
	}
	definitions := []agentsdk.ConversationToolDefinition{first, second, agentsdk.ConversationTaskCompletionSubmitTool()}
	for _, definition := range agentPersonalConversationTools() {
		if definition.Key == conversationInputInteractionToolKey {
			definitions = append(definitions, definition)
			break
		}
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{interactionRegistry: interactionRegistry,
		options: ConversationOptions{ToolHost: runPlannerToolHost{definition: first}, ToolDefinitions: definitions, ExternalCallTimeout: time.Second}},
	})
	if err = service.assembleConversationEffectRuntime(); err != nil {
		t.Fatal(err)
	}
	snapshot, err := service.effectRegistry.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	keys := make(map[string]bool)
	for _, descriptor := range snapshot.Descriptors() {
		keys[descriptor.HandlerKey()] = true
	}
	for _, definition := range []agentsdk.ConversationToolDefinition{first, second} {
		if !service.registeredTools.accepts(definition) || !keys["conversation_tool."+definition.Key] {
			t.Fatalf("published executable Tool %q has no frozen Effect Handler", definition.Key)
		}
	}
	if keys["conversation_tool."+conversationInputInteractionToolKey] || keys["conversation_tool.completion_submit"] {
		t.Fatalf("Interaction or terminal protocol was registered as an external Effect Handler: %+v", keys)
	}
}
