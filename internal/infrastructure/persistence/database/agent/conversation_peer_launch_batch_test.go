package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestPeerLaunchBatchUsesFixedQueryStagesPerKeysetPage(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("candidates_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			insertPeerBatchFixtures(t, store, database, authority, now, size)

			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			counting := &countingConversationDB{conversationDB: tx}
			reader := newPeerLaunchBatchReader(repository)
			var cursor peerLaunchCursor
			resolved := 0
			fixture.postgresql.ResetStatementCount()
			for {
				batch, next, exhausted, readErr := reader.Read(t.Context(), counting, authority.RuntimeID, cursor)
				if readErr != nil {
					t.Fatal(readErr)
				}
				queriesBeforeResolve := counting.queries
				for _, candidate := range batch.candidates {
					_, eligible, resolveErr := batch.Resolve(candidate, authority.RuntimeID)
					if resolveErr != nil || !eligible {
						t.Fatalf("resolve peer %s: eligible=%t err=%v", candidate.message.ID, eligible, resolveErr)
					}
					resolved++
				}
				if counting.queries != queriesBeforeResolve {
					t.Fatalf("in-memory peer resolution issued SQL: before=%d after=%d", queriesBeforeResolve, counting.queries)
				}
				if exhausted {
					break
				}
				cursor = next
			}

			pages := (size + peerLaunchBatchSize - 1) / peerLaunchBatchSize
			wantQueries := pages * 8 // candidate + subject + delegation + Conversation + Run + active + assignment + Task
			if statements := fixture.postgresql.StatementCount(); resolved != size || counting.queries != wantQueries || statements != int64(wantQueries) {
				t.Fatalf("resolved=%d/%d queries=%d PostgreSQL statements=%d want=%d", resolved, size, counting.queries, statements, wantQueries)
			}
		})
	}
}

func insertPeerBatchFixtures(t *testing.T, store *Store, database *sql.DB, authority agentsdk.ConversationAuthority, now time.Time, size int) {
	t.Helper()
	for index := 0; index < size; index++ {
		delegationID := fmt.Sprintf("delegation_peer_batch_%03d", index)
		sourceConversationID := fmt.Sprintf("conv_peer_batch_source_%03d", index)
		executionConversationID := fmt.Sprintf("conv_peer_batch_execution_%03d", index)
		taskID := fmt.Sprintf("task_peer_batch_%03d", index)
		messageID := fmt.Sprintf("peer_batch_message_%03d", index)
		brief := agentsdk.DefaultConversationTaskBrief("peer batch")
		delegation := agentsdk.ConversationDelegation{
			ID: delegationID, FromAgentID: "source-agent", ToAgentID: "execution-agent", SourceConversationID: sourceConversationID,
			RootConversationID: sourceConversationID, ConversationID: executionConversationID, TaskID: taskID, Brief: brief, AgreementRevision: 1,
			Status: "accepted", Revision: 1, OwnerUserID: authority.UserID, CreatedAt: now, UpdatedAt: now,
		}
		insertConversationDelegationProjectionFixture(t, store, database, authority, delegation)

		conversation := agentsdk.Conversation{
			ID: sourceConversationID, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID,
			Revision: 1, CreatedAt: now, UpdatedAt: now,
		}
		insertConversationProjectionFixture(t, store, database, authority, conversation, "client_"+sourceConversationID, "request_"+sourceConversationID)

		task := agentsdk.ConversationTask{
			ID: taskID, Status: agentsdk.ConversationTaskStatusQueued, SourceConversationID: sourceConversationID,
			ExecutionConversationID: executionConversationID, DelegationID: delegationID,
			Agent: &agentsdk.ConversationAgentSnapshot{ID: delegation.ToAgentID, Revision: 1}, Brief: &brief, CreatedAt: now, UpdatedAt: now,
		}
		insertConversationTaskProjectionFixture(t, store, authority, task, "request_"+taskID)

		message := agentsdk.ConversationAgentMessage{
			ID: messageID, DelegationID: delegationID, ConversationID: sourceConversationID, FromAgentID: delegation.ToAgentID,
			ToAgentID: delegation.FromAgentID, Kind: "progress", Content: "progress", BriefVersion: brief.Version,
			AgreementRevision: delegation.AgreementRevision, CreatedAt: now,
		}
		insertPeerMessageFixture(t, store, database, authority, (*agentsdk.ConversationAgentSnapshot)(nil), message)
	}
}
