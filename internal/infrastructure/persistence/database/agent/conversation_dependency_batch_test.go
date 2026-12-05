package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
)

func TestDependencyClosureUsesOneQueryPerBreadthLevelForOneTenAndHundredSeeds(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("dependencies_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewConversationStore(store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			seeds := make([]string, 0, size)
			for index := 0; index < size; index++ {
				parentID := fmt.Sprintf("delegation_dependency_parent_%03d", index)
				childID := fmt.Sprintf("delegation_dependency_child_%03d", index)
				seeds = append(seeds, parentID)
				parent := sdk.ConversationDelegation{
					ID: parentID, OwnerUserID: authority.UserID, Status: "accepted",
					SourceConversationID: "source_" + parentID, RootConversationID: "root_dependency_batch", ConversationID: "conversation_" + parentID,
					Dependencies: []sdk.ConversationTaskDependency{{ConversationDependencyInput: sdk.ConversationDependencyInput{DelegationID: childID}}},
					Revision:     1, CreatedAt: now, UpdatedAt: now,
				}
				child := sdk.ConversationDelegation{ID: childID, OwnerUserID: authority.UserID, SourceConversationID: "source_" + childID, RootConversationID: "root_dependency_batch", ConversationID: "conversation_" + childID, Status: "accepted", Revision: 1, CreatedAt: now, UpdatedAt: now}
				for _, delegation := range []sdk.ConversationDelegation{parent, child} {
					insertConversationDelegationProjectionFixture(t, store, database, authority, delegation)
				}
			}

			readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = readTx.Rollback() })
			counting := &countingConversationDB{conversationDB: readTx}
			fixture.postgresql.ResetStatementCount()
			graph, err := repository.dependencyClosure(t.Context(), counting, seeds, authority, maxDependencyBatchSize)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(graph) != size*2 || counting.queries != 2 || statements != 2 {
				t.Fatalf("dependencies=%d/%d queries=%d PostgreSQL statements=%d want=2", len(graph), size*2, counting.queries, statements)
			}
		})
	}
}
