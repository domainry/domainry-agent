package agent

import (
	"database/sql"
	"fmt"
	"testing"
)

func TestVisibleConversationAgentCountsUseTwoBatchQueries(t *testing.T) {
	for _, size := range []int{1, 10, 64} {
		t.Run(fmt.Sprintf("viewers_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewConversationStore(store)
			owners := make([]any, size)
			for index := range owners {
				owners[index] = fmt.Sprintf("viewer-owner-%03d", index)
			}
			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			counting := &countingConversationDB{conversationDB: tx}
			fixture.postgresql.ResetStatementCount()
			counts, err := repository.visibleConversationAgentCounts(t.Context(), counting, owners)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(counts) != 0 || counting.queries != 2 || statements != 2 {
				t.Fatalf("counts=%v queries=%d PostgreSQL statements=%d want=2", counts, counting.queries, statements)
			}
		})
	}
}
