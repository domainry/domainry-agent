package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
)

func TestExecutionDelegationsUseTwoStableBatchQueries(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("delegations_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewConversationStore(store)
			source := conversationTestAuthority()
			executor := source
			executor.UserID = "batch-executor"
			now := time.Now().UTC().Truncate(time.Millisecond)
			for index := 0; index < size; index++ {
				id := fmt.Sprintf("delegation_batch_%03d", index)
				createdAt := now.Add(time.Duration(index) * time.Millisecond)
				delegation := sdk.ConversationDelegation{
					ID: id, OwnerUserID: source.UserID, ConversationID: fmt.Sprintf("conversation_batch_%03d", index),
					SourceConversationID: fmt.Sprintf("source_batch_%03d", index), RootConversationID: fmt.Sprintf("root_batch_%03d", index), Status: "accepted", Revision: 1,
					ExecutionSubject: &sdk.ConversationExecutionSubject{RuntimeID: executor.RuntimeID, TenantID: executor.TenantID, UserID: executor.UserID},
					CreatedAt:        createdAt, UpdatedAt: createdAt,
				}
				payload, encodeErr := marshalDurableJSON(newConversationDelegationPayload(delegation))
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				if _, err := database.ExecContext(t.Context(), `INSERT INTO `+store.Renderer().Table(conversationDelegationSubjectTable)+`(owner_key,delegation_id,execution_owner_key,revision,runtime_id,tenant_id,source_user_id,source_role_key,execution_user_id,execution_role_key,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, conversationOwner(source), id, conversationOwner(executor), int64(1), source.RuntimeID, source.TenantID, source.UserID, source.RoleKey, executor.UserID, executor.RoleKey, createdAt.UnixMilli()); err != nil {
					t.Fatal(err)
				}
				if _, err := database.ExecContext(t.Context(), `INSERT INTO `+store.Renderer().Table(conversationPeerLinkTable)+`(link_kind,owner_key,link_id,scope_key,owner_user_id,conversation_id,source_conversation_id,root_conversation_id,status,revision,created_at,updated_at,payload_json) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`, conversationPeerLinkKindDelegation, conversationOwner(source), id, delegation.ConversationID, source.UserID, delegation.ConversationID, delegation.SourceConversationID, delegation.RootConversationID, delegation.Status, delegation.Revision, createdAt.UnixMilli(), createdAt.UnixMilli(), payload); err != nil {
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
			delegations, err := repository.executionDelegationsFrom(t.Context(), counting, executor)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(delegations) != size || counting.queries != 2 || statements != 2 {
				t.Fatalf("delegations=%d/%d queries=%d PostgreSQL statements=%d want=2", len(delegations), size, counting.queries, statements)
			}
			for index, delegation := range delegations {
				want := fmt.Sprintf("delegation_batch_%03d", size-index-1)
				if delegation.ID != want || delegation.OwnerUserID != source.UserID {
					t.Fatalf("delegation %d lost order/owner: %#v want=%s", index, delegation, want)
				}
			}
		})
	}
}
