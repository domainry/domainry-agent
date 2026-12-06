package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func TestConversationDelegationBatchUsesThreeFixedQueryStages(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("delegations_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			queries := make([]dataaccess.ConversationDelegationQuery, 0, size+1)
			for index := 0; index < size; index++ {
				id := fmt.Sprintf("delegation_authorization_batch_%03d", index)
				conversationID := fmt.Sprintf("conversation_authorization_batch_%03d", index)
				insertConversationDelegationProjectionFixture(t, store, database, authority, agentsdk.ConversationDelegation{
					ID: id, OwnerUserID: authority.UserID, ConversationID: conversationID, SourceConversationID: conversationID,
					RootConversationID: conversationID, Status: "running", AgreementRevision: 1, Revision: 1, CreatedAt: now, UpdatedAt: now,
				})
				queries = append(queries, dataaccess.ConversationDelegationQuery{DelegationID: id, Authority: authority})
			}
			queries = append(queries, dataaccess.ConversationDelegationQuery{DelegationID: "missing", Authority: authority})

			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			counting := &countingConversationDB{conversationDB: tx}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.conversationDelegationBatch(t.Context(), counting, queries)
			if err != nil || len(results) != len(queries) {
				t.Fatalf("results=%d want=%d err=%v", len(results), len(queries), err)
			}
			if statements := fixture.postgresql.StatementCount(); counting.queries != 3 || statements != 3 {
				t.Fatalf("batch width %d used %d queries/%d PostgreSQL statements, want 3", size, counting.queries, statements)
			}
			for index := 0; index < size; index++ {
				if results[index].Query != queries[index] || results[index].Err != nil || results[index].Delegation.ID != queries[index].DelegationID {
					t.Fatalf("result %d lost identity: %+v", index, results[index])
				}
			}
			if results[size].Query != queries[size] || results[size].Err == nil {
				t.Fatalf("missing item did not retain ordered error: %+v", results[size])
			}
		})
	}
}

func TestConversationDelegationBatchRejectsOversizeBeforeSQL(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	tx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	counting := &countingConversationDB{conversationDB: tx}
	queries := make([]dataaccess.ConversationDelegationQuery, conversationDelegationBatchLimit+1)
	if _, err = repository.conversationDelegationBatch(t.Context(), counting, queries); err == nil || counting.queries != 0 {
		t.Fatalf("oversize delegation batch err=%v queries=%d", err, counting.queries)
	}
}
