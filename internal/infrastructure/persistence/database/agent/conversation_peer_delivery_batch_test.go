package agent

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func TestPeerMessageRecordBatchUsesOneUpdate(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("messages_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewConversationStore(store)
			authority := conversationTestAuthority()
			owner := conversationOwner(authority)
			messages := make([]sdk.ConversationAgentMessage, size)
			now := time.Now().UTC().Truncate(time.Millisecond)
			for index := range messages {
				messages[index] = sdk.ConversationAgentMessage{ID: fmt.Sprintf("message_batch_%03d", index), DelegationID: "delegation_batch", ConversationID: "conversation_batch", Kind: "message", DeliveryMode: "next_step", CreatedAt: now}
				insertPeerMessageFixture(t, store, database, authority, map[string]any{}, messages[index])
				messages[index].Superseded = true
			}

			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
			if err != nil {
				t.Fatal(err)
			}
			counting := &countingConversationDB{conversationDB: tx}
			fixture.postgresql.ResetStatementCount()
			if err = repository.updatePeerMessageRecords(t.Context(), counting, query.Equal("owner_key", owner), messages, "test_superseded"); err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); counting.execs != 1 || statements != 1 {
				_ = tx.Rollback()
				t.Fatalf("messages=%d updates=%d PostgreSQL statements=%d want=1", size, counting.execs, statements)
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			var updated int
			if err = database.QueryRowContext(t.Context(), `SELECT count(*) FROM `+store.Renderer().Table(conversationAgentMessageTable)+` WHERE owner_key=$1 AND delivery_status='superseded' AND terminal_code='test_superseded' AND consumed_run_id=''`, owner).Scan(&updated); err != nil || updated != size {
				t.Fatalf("updated=%d/%d err=%v", updated, size, err)
			}
		})
	}
}

func TestPeerQuestionAnswerBatchUsesOneUpdate(t *testing.T) {
	store, database := openAgentStore(t)
	repository := NewConversationStore(store)
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("questions_%d", size), func(t *testing.T) {
			ids := make([]string, size)
			for index := range ids {
				ids[index] = fmt.Sprintf("question_batch_%03d", index)
			}
			executor := &peerInboxStatementDB{conversationDB: database, rows: int64(size)}
			if err := repository.answerPeerMessages(t.Context(), executor, query.Equal("owner_key", "owner"), ids, "reply"); err != nil {
				t.Fatal(err)
			}
			if executor.execs != 1 || !strings.Contains(executor.statement, "answered_by_id") || strings.Contains(executor.statement, "payload_json") {
				t.Fatalf("questions=%d execs=%d statement=%s", size, executor.execs, executor.statement)
			}
		})
	}
}
