package agent

import (
	"encoding/json"
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
)

func TestConversationAgentHotFieldsUsePhysicalProjection(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	owner := conversationTestAuthority()
	viewer := owner
	viewer.UserID = "projection-viewer"
	shared := []string{viewer.UserID}
	input := sdk.ConversationAgentWrite{
		ClientID: "physical-projection", Name: "Reviewer", Description: "Checks evidence", Instructions: "Review carefully",
		DefinitionKey: "reviewer", DefinitionVersion: "v3", DefinitionDigest: "sha256:definition",
		Tools: []string{"time_now"}, SkillKeys: []string{"review"}, ModelKey: "model-a", ReasoningEffort: "high",
		Enabled: true, MaxConcurrent: 3, SharedWithUserIDs: &shared,
	}
	written, err := repository.WriteConversationAgent(t.Context(), "", input, owner)
	if err != nil {
		t.Fatal(err)
	}

	var payload []byte
	var ownerUserID, modelKey, reasoningEffort, definitionKey, definitionVersion, definitionDigest string
	var enabled, external bool
	var maxConcurrent int
	if err = database.QueryRowContext(t.Context(), `SELECT owner_user_id,agent_enabled,agent_max_concurrent,agent_model_key,agent_reasoning_effort,agent_definition_key,agent_definition_version,agent_definition_digest,agent_external,payload_json FROM _agent_peer_links WHERE link_kind=? AND owner_key=? AND link_id=? AND peer_key=''`, conversationPeerLinkKindInstance, conversationOwner(owner), written.ID).
		Scan(&ownerUserID, &enabled, &maxConcurrent, &modelKey, &reasoningEffort, &definitionKey, &definitionVersion, &definitionDigest, &external, &payload); err != nil {
		t.Fatal(err)
	}
	if ownerUserID != owner.UserID || !enabled || maxConcurrent != 3 || modelKey != "model-a" || reasoningEffort != "high" || definitionKey != "reviewer" || definitionVersion != "v3" || definitionDigest != "sha256:definition" || external {
		t.Fatalf("wrong physical Agent projection: owner=%q enabled=%t max=%d model=%q effort=%q definition=%q/%q/%q external=%t", ownerUserID, enabled, maxConcurrent, modelKey, reasoningEffort, definitionKey, definitionVersion, definitionDigest, external)
	}
	var cold map[string]json.RawMessage
	if err = json.Unmarshal(payload, &cold); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{"payload_version": true, "external": true, "name": true, "description": true, "instructions": true, "tools": true, "skill_keys": true}
	for key := range cold {
		if !allowed[key] {
			t.Errorf("Conversation Agent hot field %q leaked into cold payload: %s", key, payload)
		}
	}
	for _, required := range []string{"payload_version", "name", "description", "instructions", "tools", "skill_keys"} {
		if _, ok := cold[required]; !ok {
			t.Errorf("Conversation Agent cold payload missing %q: %s", required, payload)
		}
	}
	var granteeUserID string
	if err = database.QueryRowContext(t.Context(), `SELECT grantee_user_id FROM _agent_peer_links WHERE link_kind=? AND owner_key=? AND link_id=?`, conversationPeerLinkKindUseGrant, conversationOwner(owner), written.ID).Scan(&granteeUserID); err != nil {
		t.Fatal(err)
	}
	if granteeUserID != viewer.UserID {
		t.Fatalf("grant grantee physical projection=%q want=%q", granteeUserID, viewer.UserID)
	}

	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_peer_links SET agent_enabled=0,agent_max_concurrent=7,agent_model_key='model-physical' WHERE link_kind=? AND owner_key=? AND link_id=? AND peer_key=''`, conversationPeerLinkKindInstance, conversationOwner(owner), written.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := repository.ConversationAgent(t.Context(), written.ID, owner)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Enabled || stored.MaxConcurrent != 7 || stored.ModelKey != "model-physical" {
		t.Fatalf("physical Agent projection was not authoritative: %+v", stored)
	}
}

func TestSharedConversationAgentsUseFixedQueryStages(t *testing.T) {
	for _, size := range []int{1, 10, 64} {
		t.Run(fmt.Sprintf("agents_%d", size), func(t *testing.T) {
			fixture := newPostgresAgentTaskFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			applyOperationMigrations(t, database, sharedoperation.AdaptDialect(store.Renderer()))
			repository := newTestConversationStore(t, store)
			owner := conversationTestAuthority()
			viewer := owner
			viewer.UserID = "batch-viewer"
			shared := []string{viewer.UserID}
			for index := 0; index < size; index++ {
				_, err := repository.WriteConversationAgent(t.Context(), "", sdk.ConversationAgentWrite{
					ClientID: fmt.Sprintf("batch-shared-%03d", index), Name: "Shared", Instructions: "Review", ModelKey: "default", Enabled: true, MaxConcurrent: 1, SharedWithUserIDs: &shared,
				}, owner)
				if err != nil {
					t.Fatal(err)
				}
			}
			counting := &countingConversationDB{conversationDB: database}
			fixture.postgresql.ResetStatementCount()
			agents, err := repository.sharedConversationAgents(t.Context(), counting, viewer)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(agents) != size || counting.queries != 2 || statements != 2 {
				t.Fatalf("shared agents=%d/%d queries=%d PostgreSQL statements=%d want=2", len(agents), size, counting.queries, statements)
			}
		})
	}
}
