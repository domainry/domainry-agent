package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationContractPublicationsUsesFixedQueryStages(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("contracts_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			insertContractPublicationBatchFixtures(t, store, database, authority, size)

			queries := make([]dataaccess.ConversationContractPublicationQuery, 0, size+2)
			for index := size - 1; index >= 0; index-- {
				queries = append(queries, dataaccess.ConversationContractPublicationQuery{DelegationID: fmt.Sprintf("delegation_contract_batch_%03d", index), Revision: 1, Reader: authority})
			}
			queries = append(queries,
				dataaccess.ConversationContractPublicationQuery{DelegationID: "missing_contract", Revision: 1, Reader: authority},
				dataaccess.ConversationContractPublicationQuery{DelegationID: "invalid_contract", Revision: 0, Reader: authority},
			)

			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			counting := &countingConversationDB{conversationDB: tx}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.conversationContractPublications(t.Context(), counting, queries)
			if err != nil || len(results) != len(queries) {
				t.Fatalf("results=%d want=%d err=%v", len(results), len(queries), err)
			}
			if statements := fixture.postgresql.StatementCount(); counting.queries != 4 || statements != 4 { // subjects, delegations, participants, agreements
				t.Fatalf("batch width %d used %d SQL queries and %d PostgreSQL statements, want 4", size, counting.queries, statements)
			}
			for index := 0; index < size; index++ {
				result := results[index]
				if result.Query != queries[index] || result.Err != nil || result.Delegation.ID != queries[index].DelegationID || result.Record.Agreement.Revision != 1 || result.Record.Agreement.Requirements == nil {
					t.Fatalf("result %d did not preserve query/current aggregate/revision: %+v", index, result)
				}
			}
			for index := size; index < len(results); index++ {
				if results[index].Query != queries[index] || results[index].Err == nil {
					t.Fatalf("item error %d was not isolated: %+v", index, results[index])
				}
			}
		})
	}
}

func TestConversationContractPublicationsRejectsOversizedBatchBeforeSQL(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	tx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback() })
	counting := &countingConversationDB{conversationDB: tx}
	queries := make([]dataaccess.ConversationContractPublicationQuery, conversationContractPublicationBatchLimit+1)
	if _, err = repository.conversationContractPublications(t.Context(), counting, queries); err == nil || counting.queries != 0 {
		t.Fatalf("oversized contract batch err=%v queries=%d", err, counting.queries)
	}
}

func insertContractPublicationBatchFixtures(t *testing.T, store *Store, database *sql.DB, authority agentsdk.ConversationAuthority, size int) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Millisecond)
	owner := conversationOwner(authority)
	for index := 0; index < size; index++ {
		delegationID := fmt.Sprintf("delegation_contract_batch_%03d", index)
		conversationID := fmt.Sprintf("conversation_contract_batch_%03d", index)
		delegation := agentsdk.ConversationDelegation{
			ID: delegationID, OwnerUserID: authority.UserID, ConversationID: conversationID, SourceConversationID: conversationID,
			RootConversationID: conversationID, Status: "running", AgreementRevision: 1, Revision: 1, CreatedAt: now, UpdatedAt: now,
		}
		agreement := agentsdk.ConversationAgreementRevision{
			Revision: 1, Brief: agentsdk.ConversationTaskBrief{Version: 1, Goal: delegationID},
			Requirements: &agentsdk.ConversationAgentRequirements{TaskType: "batch-contract"}, CreatedAt: now,
		}
		insertConversationDelegationProjectionFixture(t, store, database, authority, delegation)
		reference := delegationHistoryReference(conversationItemDelegationAgreement, delegationID, "", 1)
		statement, args, err := query.NewInsertBuilder(store.Renderer(), conversationItemTable).
			Columns("owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "subject_id", "run_id", "seq", "payload_json").
			Values(owner, conversationID, conversationItemDelegationAgreement, reference, reference, delegationHistorySubject(delegationID, ""), "", int64(1), conversationJSONParam(agreement)).Build()
		if err != nil {
			t.Fatal(err)
		}
		if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
			t.Fatal(err)
		}
	}
}
