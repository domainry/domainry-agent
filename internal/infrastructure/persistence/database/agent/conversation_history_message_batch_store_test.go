package agent

import (
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationHistoryMessageBatchKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("messages_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			conversationID := "history-batch-conversation"
			createdAt := time.Now().UTC().Truncate(time.Millisecond)
			queries := make([]dataaccess.ConversationHistoryMessageQuery, size)
			insert := query.NewInsertBuilder(fixture.store.Renderer(), conversationItemTable).Columns(
				"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq",
				"message_role", "message_has_content", "created_at", "search_text", "payload_json",
			)
			for index := range queries {
				message := agentsdk.ConversationMessage{
					ID: fmt.Sprintf("history-batch-message-%03d", index), ConversationID: conversationID,
					RunID: "history-batch-run", Seq: int64(index + 1), Role: "assistant",
					Content: fmt.Sprintf("answer-%03d", index), CreatedAt: createdAt.Add(time.Duration(index) * time.Millisecond),
				}
				insert.Values(
					conversationOwner(authority), conversationID, conversationItemMessage, fmt.Sprintf("%d", message.Seq),
					message.ID, message.RunID, message.Seq, message.Role, true, message.CreatedAt.UnixMilli(),
					conversationMessageSearchText(message), conversationMessagePayloadParam(message),
				)
				queries[index] = dataaccess.ConversationHistoryMessageQuery{ConversationID: conversationID, MessageID: message.ID, Authority: authority}
			}
			statement, args, err := insert.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationHistoryMessages(t.Context(), queries)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("History messages=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != queries[index] || result.Err != nil || result.Message.ID != queries[index].MessageID || result.Message.ConversationID != queries[index].ConversationID {
					t.Fatalf("History message result %d changed identity: %+v", index, result)
				}
			}
		})
	}
}
