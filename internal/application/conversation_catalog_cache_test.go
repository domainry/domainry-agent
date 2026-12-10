package application

import (
	"context"
	"encoding/json"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type testToolArgumentValidator struct{}

func (testToolArgumentValidator) ValidateConversationToolArguments(context.Context, agentsdk.ConversationToolRequest) error {
	return nil
}

func TestCatalogEvaluationCachesOnlyWithinItsAuthorityAndLifetime(t *testing.T) {
	calls, starts, ends := 0, 0, 0
	host := catalogOnlyHost{definitions: []agentsdk.ConversationToolDefinition{agentsdk.PersonalConversationTools()[1]}, inspectContext: func(context.Context) { calls++ }}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolHost: host, ToolDefinitions: host.definitions, BeginToolCatalogScope: func(ctx context.Context) (context.Context, func()) { starts++; return ctx, func() { ends++ } }}}})
	ctx, end := s.beginCatalogEvaluation(t.Context())
	a := agentsdk.ConversationAuthority{UserID: "one"}
	first, compiled, err := s.registeredExecutionCatalog(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	firstSchema := compiled[first[0].Key].input
	delete(compiled, first[0].Key)
	first[0].InputSchema[0] = 'X'
	second, compiled, err := s.registeredExecutionCatalog(ctx, a)
	if err != nil || second[0].InputSchema[0] != '{' || len(compiled) != 1 || compiled[second[0].Key].input != firstSchema || calls != 1 {
		t.Fatalf("snapshot/schema cache invalid: %v calls=%d", err, calls)
	}
	a.UserID = "two"
	if _, _, err := s.registeredExecutionCatalog(ctx, a); err != nil || calls != 2 {
		t.Fatal("cache crossed users", err, calls)
	}
	end()
	if starts != 1 || ends != 1 {
		t.Fatal("scope not balanced", starts, ends)
	}
	if _, _, err := s.registeredExecutionCatalog(ctx, a); err != nil || calls != 3 || starts != 2 || ends != 2 {
		t.Fatal("closed scope survived", err, calls, starts, ends)
	}
	if len(s.catalogCache) != 1 {
		t.Fatal("identical schemas were compiled into multiple cache entries")
	}
}

func TestCatalogSchemaCacheIsolatesChangedRegisteredContracts(t *testing.T) {
	definition := agentsdk.PersonalConversationTools()[1]
	host := catalogOnlyHost{definitions: []agentsdk.ConversationToolDefinition{definition}}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolHost: host, ToolDefinitions: host.definitions}}})
	_, first, err := s.executionCatalog(t.Context(), agentsdk.ConversationAuthority{})
	if err != nil {
		t.Fatal(err)
	}
	host.definitions[0].InputSchema = []byte(`{"type":"object","properties":{"new_required":{"type":"string"}},"required":["new_required"]}`)
	definitions, compiled, err := s.executionCatalog(t.Context(), agentsdk.ConversationAuthority{})
	if err != nil || len(definitions) != 0 || len(compiled) != 0 {
		t.Fatalf("changed schema was not isolated: definitions=%+v compiled=%d err=%v", definitions, len(compiled), err)
	}
	host.definitions[0] = definition
	host.definitions[0].Version = definition.Version + ".next"
	definitions, compiled, err = s.executionCatalog(t.Context(), agentsdk.ConversationAuthority{})
	if err != nil || len(definitions) != 0 || len(compiled) != 0 {
		t.Fatalf("changed version was not isolated: definitions=%+v compiled=%d err=%v", definitions, len(compiled), err)
	}
	if first[definition.Key].input == nil {
		t.Fatal("registered schema was not compiled")
	}
}

func TestCatalogSchemaCacheUsesCanonicalContractIdentity(t *testing.T) {
	definition := agentsdk.PersonalConversationTools()[1]
	host := catalogOnlyHost{definitions: []agentsdk.ConversationToolDefinition{definition}}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolHost: host, ToolDefinitions: host.definitions}}})
	_, first, err := s.executionCatalog(t.Context(), agentsdk.ConversationAuthority{})
	if err != nil {
		t.Fatal(err)
	}
	var schema map[string]any
	if err = json.Unmarshal(definition.InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	reordered, err := json.Marshal(schema)
	if err != nil {
		t.Fatal(err)
	}
	host.definitions[0].InputSchema = reordered
	_, second, err := s.executionCatalog(t.Context(), agentsdk.ConversationAuthority{})
	if err != nil {
		t.Fatal(err)
	}
	if first[definition.Key].input != second[definition.Key].input || len(s.catalogCache) != 1 {
		t.Fatal("semantic schema identity missed the immutable cache entry")
	}
}

func TestCatalogOpaqueInputRequiresSemanticValidator(t *testing.T) {
	definition := agentsdk.ConversationToolDefinition{
		Key: "opaque_lookup", Version: "1", Description: "Lookup an opaque payload", ActionKey: "test.opaque_lookup",
		Effect: "read", Idempotency: "natural", TimeoutMillis: 1000, MaxOutputBytes: 1024,
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"payload":{"x-domainry-opaque":{"max_bytes":128,"max_depth":4,"max_keys":8,"max_items":8}}},"required":["payload"],"additionalProperties":false}`),
		OutputSchema: json.RawMessage(`{"type":"object","additionalProperties":false}`),
	}
	raw, err := json.Marshal([]agentsdk.ConversationToolDefinition{definition})
	if err != nil {
		t.Fatal(err)
	}
	without := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{}})
	if _, _, err = without.compileCatalogSnapshot(raw); err == nil {
		t.Fatal("opaque input catalog was published without semantic validation")
	}
	with := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{options: ConversationOptions{ToolArgumentValidator: testToolArgumentValidator{}}}})
	if _, compiled, err := with.compileCatalogSnapshot(raw); err != nil || !compiled[definition.Key].input.HasOpaqueValues() {
		t.Fatalf("bounded opaque contract with semantic validator was rejected: %v", err)
	}
}
