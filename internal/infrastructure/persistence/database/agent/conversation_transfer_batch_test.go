package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func TestTransferContractValidationUsesTwoStableBatchQueriesForOneTenAndHundredSources(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("sources_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewConversationStore(store)
			producer := conversationTestAuthority()
			reader := producer
			reader.UserID, reader.RoleKey = "transfer-contract-reader", "transfer-reader-role"
			now := time.Now().UTC().Truncate(time.Millisecond)
			refs := make([]sdk.ConversationRunReference, 0, size)
			for index := 0; index < size; index++ {
				conversationID := fmt.Sprintf("conversation_transfer_source_%03d", index)
				runID := fmt.Sprintf("run_transfer_source_%03d", index)
				refs = append(refs, sdk.ConversationRunReference{ConversationID: conversationID, RunID: runID, BeforeStep: 2})
				statement, args, buildErr := query.NewInsertBuilder(store.Renderer(), agentRunTable).Columns(
					"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "status", "payload_json", "created_at", "updated_at",
				).Values(agentRunKindConversation, conversationRunScopeKey(producer, conversationID), conversationRunTenantKey(producer), runID, "message_"+runID, conversationOwner(producer), conversationID, producer.RuntimeID, producer.TenantID, producer.UserID, producer.RoleKey, "completed", []byte(`{}`), now.UnixMilli(), now.UnixMilli()).Build()
				if buildErr != nil {
					t.Fatal(buildErr)
				}
				if _, err := database.ExecContext(t.Context(), statement, args...); err != nil {
					t.Fatal(err)
				}
			}
			delegation := sdk.ConversationDelegation{ID: "delegation_transfer_batch", OwnerUserID: producer.UserID}
			delegation.Requirements.Sources = refs
			if err := repository.transaction(t.Context(), func(tx *sql.Tx) error {
				return repository.saveSourceReleasesForReaders(t.Context(), tx, delegation.ID, "contract", producer, []sdk.ConversationAuthority{reader}, refs)
			}); err != nil {
				t.Fatal(err)
			}

			readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = readTx.Rollback() })
			counting := &countingConversationDB{conversationDB: readTx}
			fixture.postgresql.ResetStatementCount()
			if err = repository.validateTransferContractPublications(t.Context(), counting, delegation, reader); err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); counting.queries != 2 || statements != 2 {
				t.Fatalf("sources=%d queries=%d PostgreSQL statements=%d want=2", size, counting.queries, statements)
			}
		})
	}
}
