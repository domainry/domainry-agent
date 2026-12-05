package application

import (
	"encoding/json"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func TestConversationModelMemoryBaselineRemovesOnlyExactFrozenFragment(t *testing.T) {
	digest := agentharness.NewDigest([]byte("memory-snapshot-content"))
	fragment, err := agentharness.FreezeContextFragment(agentharness.ContextFragmentSpec{
		ID: "memory-fragment", Kind: agentharness.ContextKindData, Trust: agentharness.ContextTrustUntrustedData,
		Origin:      agentharness.ContextOrigin{Class: agentharness.ContextOriginExternalData, Locator: "memory-snapshot:snapshot-1", Revision: string(digest), Digest: agentharness.NewDigest([]byte("payload"))},
		ScopeDigest: agentharness.NewDigest([]byte("scope")),
	}, map[string]any{"context_type": "memory_snapshot", "snapshot_id": "snapshot-1"})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := agentharness.NewContextObjectEnvelope(fragment)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	full := agentsdk.ConversationModelRequest{
		MemoryContext: &agentsdk.MemoryContextSnapshot{ID: "snapshot-1", ContentHash: string(digest), Items: []agentsdk.MemoryContextItem{{ID: "memory-1"}}},
		Messages:      []agentsdk.ConversationModelMessage{{Role: "system", Content: "policy"}, {Role: agentharness.ContextDataRole, Content: string(raw)}, {Role: "user", Content: "question"}},
	}
	selection := enterpriseconversation.ModelMemorySelection{SnapshotID: "snapshot-1", ContentHash: string(digest), Selected: []enterpriseconversation.ModelMemoryIdentity{{ProviderKey: "memory.fixture", MemoryID: "memory-1", Revision: "1", ContentHash: string(agentharness.NewDigest([]byte("item")))}}}
	baseline, err := conversationModelMemoryBaseline(full, selection)
	if err != nil {
		t.Fatal(err)
	}
	if baseline.MemoryContext != nil || len(baseline.Messages) != 2 || baseline.Messages[0].Content != "policy" || baseline.Messages[1].Content != "question" {
		t.Fatalf("baseline retained or removed the wrong input: %+v", baseline)
	}
	full.Messages = append(full.Messages, agentsdk.ConversationModelMessage{Role: agentharness.ContextDataRole, Content: string(raw)})
	if _, err = conversationModelMemoryBaseline(full, selection); err == nil {
		t.Fatal("duplicate frozen Memory fragments were accepted")
	}
}
