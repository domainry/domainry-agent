package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
)

func TestParticipantDelegationsUseTwoStableBatchQueries(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("delegations_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewConversationStore(store)
			owner := conversationTestAuthority()
			viewer := owner
			viewer.UserID = "batch-participant"
			now := time.Now().UTC().Truncate(time.Millisecond)
			for index := 0; index < size; index++ {
				id := fmt.Sprintf("participant_batch_%03d", index)
				createdAt := now.Add(time.Duration(index) * time.Millisecond)
				delegation := sdk.ConversationDelegation{
					ID: id, OwnerUserID: owner.UserID, ConversationID: fmt.Sprintf("participant_conversation_%03d", index),
					SourceConversationID: fmt.Sprintf("participant_source_%03d", index), RootConversationID: fmt.Sprintf("participant_root_%03d", index), Status: "accepted", Revision: 1,
					Participants: []sdk.ConversationDelegationParticipant{{UserID: viewer.UserID, Operations: []string{"view"}, Revision: 1}},
					CreatedAt:    createdAt, UpdatedAt: createdAt,
				}
				payload, err := marshalDurableJSON(newConversationDelegationPayload(delegation))
				if err != nil {
					t.Fatal(err)
				}
				if _, err = database.ExecContext(t.Context(), `INSERT INTO `+store.Renderer().Table(conversationPeerLinkTable)+`(link_kind,owner_key,link_id,scope_key,owner_user_id,conversation_id,source_conversation_id,root_conversation_id,status,revision,created_at,updated_at,payload_json) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, conversationPeerLinkKindDelegation, conversationOwner(owner), id, delegation.ConversationID, owner.UserID, delegation.ConversationID, delegation.SourceConversationID, delegation.RootConversationID, delegation.Status, delegation.Revision, createdAt.UnixMilli(), createdAt.UnixMilli(), payload); err != nil {
					t.Fatal(err)
				}
				if _, err = database.ExecContext(t.Context(), `INSERT INTO `+store.Renderer().Table(conversationPeerLinkTable)+`(link_kind,owner_key,link_id,peer_key,scope_key,owner_user_id,revision,created_at,updated_at,payload_json) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, conversationPeerLinkKindParticipant, conversationOwner(owner), id, conversationOwner(viewer), id, owner.UserID, int64(1), createdAt.UnixMilli(), createdAt.UnixMilli(), `{}`); err != nil {
					t.Fatal(err)
				}
			}

			readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = readTx.Rollback() })
			counting := &countingConversationDB{conversationDB: readTx}
			fixture.postgresql.ResetStatementCount()
			delegations, err := repository.participantDelegationsFrom(t.Context(), counting, viewer)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(delegations) != size || counting.queries != 2 || statements != 2 {
				t.Fatalf("delegations=%d/%d queries=%d PostgreSQL statements=%d want=2", len(delegations), size, counting.queries, statements)
			}
			for index, delegation := range delegations {
				want := fmt.Sprintf("participant_batch_%03d", size-index-1)
				if delegation.ID != want || delegation.OwnerUserID != owner.UserID {
					t.Fatalf("delegation %d lost order/owner: %#v want=%s", index, delegation, want)
				}
			}
		})
	}
}
