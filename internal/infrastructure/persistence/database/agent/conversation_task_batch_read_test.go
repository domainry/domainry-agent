package agent

import (
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationTaskBatchReadKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("tasks_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			queries := make([]dataaccess.ConversationTaskQuery, size)
			builder := query.NewInsertBuilder(fixture.store.Renderer(), conversationTaskTable)
			for index := range queries {
				task := sdk.ConversationTask{
					ID: fmt.Sprintf("batch-task-%03d", index), Status: sdk.ConversationTaskStatusQueued,
					Goal: "Batch Task", Input: "input", SourceConversationID: "source-conversation", SourceRunID: fmt.Sprintf("source-run-%03d", index),
					CreatedAt: now.Add(time.Duration(index) * time.Millisecond), UpdatedAt: now.Add(time.Duration(index) * time.Millisecond),
				}
				columns, values := conversationTaskInsertProjection(authority, task, conversationHash(task.ID))
				if index == 0 {
					builder.Columns(columns...)
				}
				builder.Values(values...)
				queries[index] = dataaccess.ConversationTaskQuery{TaskID: task.ID, Authority: authority}
			}
			statement, args, err := builder.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationTaskBatch(t.Context(), queries)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("Task results=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != queries[index] || result.Err != nil || result.Task.ID != queries[index].TaskID {
					t.Fatalf("Task result %d changed identity: %+v", index, result)
				}
			}
		})
	}
}
