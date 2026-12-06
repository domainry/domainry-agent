package agent

import (
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationRecordBatchReadKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("conversations_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			queries := make([]dataaccess.ConversationRecordQuery, size)
			builder := query.NewInsertBuilder(fixture.store.Renderer(), "_agent_conversations").Columns(conversationInsertColumns...)
			for index := range queries {
				id := fmt.Sprintf("batch-conversation-%03d", index)
				conversation := sdk.Conversation{
					ID: id, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID,
					Title: "Batch Conversation", Revision: 1, CreatedAt: now.Add(time.Duration(index) * time.Millisecond), UpdatedAt: now.Add(time.Duration(index) * time.Millisecond),
				}
				builder.Values(conversationInsertProjectionValues(conversationOwner(authority), fmt.Sprintf("client-%03d", index), conversationHash(id), id, conversation)...)
				queries[index] = dataaccess.ConversationRecordQuery{ConversationID: id, Authority: authority}
			}
			statement, args, err := builder.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationRecords(t.Context(), queries)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("Conversation results=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != queries[index] || result.Err != nil || result.Conversation.ID != queries[index].ConversationID {
					t.Fatalf("Conversation result %d changed identity: %+v", index, result)
				}
			}
		})
	}
}
