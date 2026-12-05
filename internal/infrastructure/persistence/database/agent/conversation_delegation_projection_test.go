package agent

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func insertConversationDelegationProjectionFixture(t *testing.T, store *Store, database *sql.DB, authority sdk.ConversationAuthority, delegation sdk.ConversationDelegation) {
	t.Helper()
	if delegation.OwnerUserID == "" {
		delegation.OwnerUserID = authority.UserID
	}
	if delegation.SourceConversationID == "" {
		delegation.SourceConversationID = "source_" + delegation.ID
	}
	if delegation.RootConversationID == "" {
		delegation.RootConversationID = delegation.SourceConversationID
	}
	if delegation.ConversationID == "" {
		delegation.ConversationID = "conversation_" + delegation.ID
	}
	if delegation.Status == "" {
		delegation.Status = "accepted"
	}
	if delegation.Revision == 0 {
		delegation.Revision = 1
	}
	if delegation.CreatedAt.IsZero() {
		delegation.CreatedAt = time.Now().UTC().Truncate(time.Millisecond)
	}
	if delegation.UpdatedAt.IsZero() {
		delegation.UpdatedAt = delegation.CreatedAt
	}
	payload, err := marshalDurableJSON(newConversationDelegationPayload(delegation))
	if err != nil {
		t.Fatal(err)
	}
	statement, args, err := query.NewInsertBuilder(store.Renderer(), conversationPeerLinkTable).
		Columns("link_kind", "owner_key", "link_id", "scope_key", "owner_user_id", "conversation_id", "source_conversation_id", "root_conversation_id", "status", "revision", "created_at", "updated_at", "payload_json").
		Values(conversationPeerLinkKindDelegation, conversationOwner(authority), delegation.ID, delegation.ConversationID, delegation.OwnerUserID, delegation.ConversationID, delegation.SourceConversationID, delegation.RootConversationID, delegation.Status, delegation.Revision, delegation.CreatedAt.UnixMilli(), delegation.UpdatedAt.UnixMilli(), payload).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
}

func TestConversationDelegationHotFactsArePhysicalOnly(t *testing.T) {
	store, database := openAgentStore(t)
	authority := conversationTestAuthority()
	now := time.Now().UTC().Truncate(time.Millisecond)
	delegation := sdk.ConversationDelegation{
		ID: "delegation_physical", OwnerUserID: authority.UserID,
		SourceConversationID: "source_physical", RootConversationID: "root_physical", ConversationID: "conversation_physical",
		FromAgentID: "source-agent", ToAgentID: "target-agent", Status: "accepted", Revision: 7,
		CreatedAt: now, UpdatedAt: now,
	}
	insertConversationDelegationProjectionFixture(t, store, database, authority, delegation)

	var raw []byte
	if err := database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_peer_links WHERE link_kind=? AND owner_key=? AND link_id=?`, conversationPeerLinkKindDelegation, conversationOwner(authority), delegation.ID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	for _, hot := range []string{"id", "owner_user_id", "conversation_id", "source_conversation_id", "root_conversation_id", "status", "revision", "created_at", "updated_at"} {
		if _, exists := payload[hot]; exists {
			t.Fatalf("Delegation hot fact %q leaked into cold payload: %s", hot, raw)
		}
	}

	repository := NewConversationStore(store)
	loaded, err := repository.ownedConversationDelegation(t.Context(), database, delegation.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ID != delegation.ID || loaded.Status != delegation.Status || loaded.Revision != delegation.Revision || loaded.SourceConversationID != delegation.SourceConversationID || loaded.RootConversationID != delegation.RootConversationID {
		t.Fatalf("Delegation physical projection was not restored: %#v", loaded)
	}
}
