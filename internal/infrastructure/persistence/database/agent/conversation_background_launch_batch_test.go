package agent

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

type countingConversationDB struct {
	conversationDB
	queries int
	execs   int
}

func (database *countingConversationDB) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	database.queries++
	return database.conversationDB.QueryContext(ctx, statement, args...)
}

func (database *countingConversationDB) ExecContext(ctx context.Context, statement string, args ...any) (sql.Result, error) {
	database.execs++
	return database.conversationDB.ExecContext(ctx, statement, args...)
}

func TestBackgroundLaunchBatchUsesFixedQueryStagesPerKeysetPage(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("candidates_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			insertBackgroundBatchFixtures(t, store, database, authority, now, size)

			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			counting := &countingConversationDB{conversationDB: tx}
			reader := newBackgroundLaunchBatchReader(repository)
			var cursor backgroundLaunchCursor
			resolved := 0
			fixture.postgresql.ResetStatementCount()
			for {
				batch, next, exhausted, readErr := reader.Read(t.Context(), counting, authority.RuntimeID, cursor)
				if readErr != nil {
					t.Fatal(readErr)
				}
				queriesBeforeResolve := counting.queries
				for _, candidate := range batch.candidates {
					_, eligible, resolveErr := batch.Resolve(candidate)
					if resolveErr != nil || !eligible {
						t.Fatalf("resolve candidate %s: eligible=%t err=%v", candidate.row.task.ID, eligible, resolveErr)
					}
					resolved++
				}
				if counting.queries != queriesBeforeResolve {
					t.Fatalf("in-memory resolution issued SQL: before=%d after=%d", queriesBeforeResolve, counting.queries)
				}
				if exhausted {
					break
				}
				cursor = next
			}

			pages := (size + backgroundLaunchBatchSize - 1) / backgroundLaunchBatchSize
			wantQueries := pages * 3 // candidates + Conversations + source Runs
			if statements := fixture.postgresql.StatementCount(); resolved != size || counting.queries != wantQueries || statements != int64(wantQueries) {
				t.Fatalf("resolved=%d/%d queries=%d PostgreSQL statements=%d want=%d", resolved, size, counting.queries, statements, wantQueries)
			}
		})
	}
}

func insertBackgroundBatchFixtures(t *testing.T, store *Store, database *sql.DB, authority agentsdk.ConversationAuthority, now time.Time, size int) {
	t.Helper()
	for index := 0; index < size; index++ {
		conversationID := fmt.Sprintf("conv_background_batch_%03d", index)
		runID := fmt.Sprintf("crun_background_batch_%03d", index)
		taskID := fmt.Sprintf("task_background_batch_%03d", index)
		conversation := agentsdk.Conversation{
			ID: conversationID, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID,
			Revision: 1, CreatedAt: now, UpdatedAt: now,
		}
		insertConversationProjectionFixture(t, store, database, authority, conversation, "client_"+conversationID, "request_"+conversationID)

		run := conversationRunRow{Authority: authority, Run: agentsdk.ConversationRun{
			ID: runID, ConversationID: conversationID, ClientMessageID: "message_" + runID,
			RequestHash: "request_" + runID, Status: "completed", CreatedAt: now, UpdatedAt: now,
		}}
		runRaw, encodeErr := conversationRunPayload(run)
		if encodeErr != nil {
			t.Fatal(encodeErr)
		}
		statement, args, buildErr := query.NewInsertBuilder(store.Renderer(), agentRunTable).Columns(
			"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "conversation_agent_id", "request_hash", "status", "lease_owner", "fencing_token", "lease_expires_at", "event_seq", "conversation_eligible_at", "created_at", "updated_at", "payload_json",
		).Values(agentRunKindConversation, conversationRunScopeKey(authority, conversationID), conversationRunTenantKey(authority), runID, run.Run.ClientMessageID, conversationOwner(authority), conversationID, authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey, conversationRunAgentID(run.Run), run.Run.RequestHash, run.Run.Status, "", int64(0), int64(0), int64(0), now.UnixMilli(), now.UnixMilli(), now.UnixMilli(), runRaw).Build()
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		if _, err := database.ExecContext(t.Context(), statement, args...); err != nil {
			t.Fatal(err)
		}

		task := agentsdk.ConversationTask{
			ID: taskID, Status: agentsdk.ConversationTaskStatusQueued, Goal: "batch launch", SourceConversationID: conversationID, SourceRunID: runID,
			CreatedAt: now, UpdatedAt: now,
		}
		insertConversationTaskProjectionFixture(t, store, authority, task, "request_"+taskID)
	}
}
