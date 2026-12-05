package agent

import (
	"encoding/json"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationMemoryCurrentPayloadContainsOnlyColdValueFields(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	created, err := repository.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{
		ID: "cold-memory", Kind: agentsdk.ConversationMemoryKindProjectFact, Title: "Runtime", Content: "Use SQLite",
		Enabled: true, Status: agentsdk.AgentMemoryStatusActive, DoNotMention: true,
		Scope:     agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeProject, ProjectID: "project-a"},
		AppliesTo: []string{"storage"}, Uncertainty: "deployment pending", Importance: 0.8, Confidence: 0.9,
		Source: &agentsdk.ConversationMemorySource{Kind: "manual", ConversationID: "conversation-a", MessageID: "message-a", CapturedAt: time.Unix(10, 0).UTC()},
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_user_memories WHERE owner_key=? AND memory_id=?`, conversationOwner(authority), created.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var cold map[string]json.RawMessage
	if err = json.Unmarshal(payload, &cold); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"payload_version": true, "title": true, "content": true, "applies_to": true, "correction": true, "uncertainty": true}
	for key := range cold {
		if !allowed[key] {
			t.Errorf("Memory hot field %q leaked into current cold payload: %s", key, payload)
		}
	}
	for _, required := range []string{"payload_version", "title", "content", "applies_to", "uncertainty"} {
		if _, ok := cold[required]; !ok {
			t.Errorf("Memory cold payload missing %q: %s", required, payload)
		}
	}
	stored, err := repository.Memory(t.Context(), created.ID, authority)
	if err != nil || stored.ID != created.ID || stored.Scope.ProjectID != "project-a" || stored.Source == nil || stored.Source.MessageID != "message-a" || stored.Revision != 1 {
		t.Fatalf("Memory was not reconstructed from physical projection and cold payload: memory=%+v err=%v", stored, err)
	}
}
