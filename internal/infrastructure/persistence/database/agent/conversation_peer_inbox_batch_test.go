package agent

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func TestPeerInboxBatchUsesFixedQueryStagesPerKeysetPage(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("messages_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			conversationID := insertPeerInboxBatchFixtures(t, store, database, authority, now, size)

			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			counting := &countingConversationDB{conversationDB: tx}
			reader := newPeerInboxBatchReader(repository)
			var cursor peerInboxCursor
			readyCount := 0
			fixture.postgresql.ResetStatementCount()
			for {
				batch, next, exhausted, readErr := reader.Read(t.Context(), counting, conversationID, authority, cursor)
				if readErr != nil {
					t.Fatal(readErr)
				}
				queriesBeforeReady := counting.queries
				for _, candidate := range batch.candidates {
					ready, readyErr := batch.Ready(candidate.message, authority)
					if readyErr != nil || !ready {
						t.Fatalf("ready peer %s: ready=%t err=%v", candidate.message.ID, ready, readyErr)
					}
					readyCount++
				}
				if counting.queries != queriesBeforeReady {
					t.Fatalf("in-memory inbox readiness issued SQL: before=%d after=%d", queriesBeforeReady, counting.queries)
				}
				if exhausted {
					break
				}
				cursor = next
			}

			pages := (size + peerInboxBatchSize - 1) / peerInboxBatchSize
			wantQueries := pages * 3 // message candidates + delegation subjects + Delegations
			if statements := fixture.postgresql.StatementCount(); readyCount != size || counting.queries != wantQueries || statements != int64(wantQueries) {
				t.Fatalf("ready=%d/%d queries=%d PostgreSQL statements=%d want=%d", readyCount, size, counting.queries, statements, wantQueries)
			}
		})
	}
}

func TestPeerInboxConsumptionUsesFixedReadStagesAndOneBatchUpdate(t *testing.T) {
	for _, size := range []int{1, 8} {
		t.Run(fmt.Sprintf("messages_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			conversationID := insertPeerInboxBatchFixtures(t, store, database, authority, time.Now().UTC().Truncate(time.Millisecond), size)
			ids := make([]string, size)
			for index := range ids {
				ids[index] = fmt.Sprintf("peer_inbox_message_%03d", index)
			}
			claim := persistence.ConversationClaim{Authority: authority, Run: agentsdk.ConversationRun{ID: "crun_peer_consumer", ConversationID: conversationID}}
			tx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			counting := &countingConversationDB{conversationDB: tx}
			reader := newPeerInboxBatchReader(repository)
			fixture.postgresql.ResetStatementCount()
			consumption, err := reader.PrepareConsumption(t.Context(), counting, claim, ids, 2)
			if err != nil {
				t.Fatal(err)
			}
			if counting.queries != 3 {
				t.Fatalf("prepare queries=%d want=3", counting.queries)
			}
			if err = consumption.Commit(t.Context(), counting, repository); err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); counting.queries != 3 || counting.execs != 1 || statements != 4 {
				t.Fatalf("queries=%d execs=%d PostgreSQL statements=%d want queries=3 execs=1 statements=4", counting.queries, counting.execs, statements)
			}
		})
	}
}

type fixedRowsResult int64

func (result fixedRowsResult) LastInsertId() (int64, error) { return 0, nil }
func (result fixedRowsResult) RowsAffected() (int64, error) { return int64(result), nil }

type peerInboxStatementDB struct {
	conversationDB
	execs     int
	rows      int64
	statement string
}

func (database *peerInboxStatementDB) ExecContext(_ context.Context, statement string, _ ...any) (sql.Result, error) {
	database.execs++
	database.statement = statement
	return fixedRowsResult(database.rows), nil
}

func TestPeerInboxConsumptionBatchUpdateIsOneStatementForOneTenAndHundredItems(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	claim := persistence.ConversationClaim{Authority: authority, Run: agentsdk.ConversationRun{ID: "crun_peer_batch_update", ConversationID: "conv_peer_batch_update"}}
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			consumedAt := time.Now().UTC().Truncate(time.Millisecond)
			consumption := peerInboxConsumption{claim: claim, messages: make([]agentsdk.ConversationAgentMessage, size)}
			for index := range consumption.messages {
				consumption.messages[index].ID = fmt.Sprintf("peer_update_%03d", index)
				consumption.messages[index].ConsumedByRunID = claim.Run.ID
				consumption.messages[index].ConsumedAt = &consumedAt
			}
			executor := &peerInboxStatementDB{conversationDB: database, rows: int64(size)}
			if err := consumption.Commit(t.Context(), executor, repository); err != nil {
				t.Fatal(err)
			}
			if executor.execs != 1 || !strings.Contains(executor.statement, "CASE") {
				t.Fatalf("size=%d execs=%d statement=%s", size, executor.execs, executor.statement)
			}
		})
	}
}

func insertPeerInboxBatchFixtures(t *testing.T, store *Store, database *sql.DB, authority agentsdk.ConversationAuthority, now time.Time, size int) string {
	t.Helper()
	conversationID := "conv_peer_inbox_batch"
	conversation := agentsdk.Conversation{
		ID: conversationID, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: authority.UserID,
		Revision: 1, CreatedAt: now, UpdatedAt: now,
	}
	insertConversationProjectionFixture(t, store, database, authority, conversation, "client_"+conversationID, "request_"+conversationID)

	for index := 0; index < size; index++ {
		delegationID := fmt.Sprintf("delegation_peer_inbox_%03d", index)
		taskID := fmt.Sprintf("task_peer_inbox_%03d", index)
		messageID := fmt.Sprintf("peer_inbox_message_%03d", index)
		executionConversationID := fmt.Sprintf("conv_peer_inbox_execution_%03d", index)
		brief := agentsdk.DefaultConversationTaskBrief("peer inbox batch")
		delegation := agentsdk.ConversationDelegation{
			ID: delegationID, FromAgentID: "source-agent", ToAgentID: "execution-agent", SourceConversationID: conversationID,
			RootConversationID: conversationID, ConversationID: executionConversationID, TaskID: taskID, Brief: brief, AgreementRevision: 1,
			Status: "accepted", Revision: 1, OwnerUserID: authority.UserID, CreatedAt: now, UpdatedAt: now,
		}
		insertConversationDelegationProjectionFixture(t, store, database, authority, delegation)
		message := agentsdk.ConversationAgentMessage{
			ID: messageID, DelegationID: delegationID, ConversationID: conversationID, FromAgentID: delegation.ToAgentID,
			ToAgentID: delegation.FromAgentID, Kind: "progress", Content: "progress", BriefVersion: brief.Version,
			AgreementRevision: delegation.AgreementRevision, CreatedAt: now,
		}
		insertPeerMessageFixture(t, store, database, authority, nil, message)
	}
	return conversationID
}
