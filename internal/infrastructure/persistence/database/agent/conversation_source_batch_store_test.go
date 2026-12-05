package agent

import (
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func TestConversationSourceSnapshotsBatchPreservesOrderAndItemErrors(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("runs_%d", count), func(t *testing.T) {
			fixture := newPostgresAgentTaskFixture(t)
			store := fixture.store
			repo := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			for index := 0; index < count; index++ {
				conversation, err := repo.Create(t.Context(), sdk.ConversationCreate{ClientID: fmt.Sprintf("batch-source-%d", index)}, authority)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = repo.Enqueue(t.Context(), conversation.ID, sdk.ConversationSend{ClientMessageID: fmt.Sprintf("message-%d", index), Message: "inspect source"}, authority); err != nil {
					t.Fatal(err)
				}
			}

			queries := make([]dataaccess.ConversationSourceSnapshotQuery, 0, count+2)
			for index := 0; index < count; index++ {
				claim, found, err := repo.Claim(t.Context(), authority.RuntimeID, fmt.Sprintf("batch-worker-%d", index), time.Minute)
				if err != nil || !found {
					t.Fatalf("claim %d found=%t err=%v", index, found, err)
				}
				root := sdk.ConversationRunReference{ConversationID: fmt.Sprintf("evidence-%d", index), RunID: fmt.Sprintf("evidence-run-%d", index), BeforeStep: 2}
				model := sdk.ConversationModelRequest{Messages: []sdk.ConversationModelMessage{{Role: "user", Content: "inspect source"}}, Sources: &sdk.ConversationSources{Version: 1, Runs: []sdk.ConversationRunReference{root}}, Purpose: "reply"}
				if _, found, err = repo.ModelInput(t.Context(), claim, &model); err != nil || !found {
					t.Fatalf("model input %d found=%t err=%v", index, found, err)
				}
				step := executionStoreInput()
				step.ContextSources = []sdk.ConversationRunReference{root}
				if _, found, err = repo.ExecutionStep(t.Context(), claim, 0, &step); err != nil || !found {
					t.Fatalf("step %d found=%t err=%v", index, found, err)
				}
				// Reverse the requested order to prove that result order follows the
				// caller rather than database row order.
				queries = append([]dataaccess.ConversationSourceSnapshotQuery{{Reference: sdk.ConversationRunReference{ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, BeforeStep: 1}, Authority: authority}}, queries...)
			}
			queries = append(queries,
				dataaccess.ConversationSourceSnapshotQuery{Reference: sdk.ConversationRunReference{ConversationID: "missing-conversation", RunID: "missing-run"}, Authority: authority},
				dataaccess.ConversationSourceSnapshotQuery{Reference: sdk.ConversationRunReference{ConversationID: "", RunID: "invalid"}, Authority: authority},
			)

			fixture.postgresql.ResetStatementCount()
			results, err := repo.ConversationSourceSnapshots(t.Context(), queries)
			if err != nil || len(results) != len(queries) {
				t.Fatalf("batch results=%d want=%d err=%v", len(results), len(queries), err)
			}
			if statements := fixture.postgresql.StatementCount(); statements != 8 {
				t.Fatalf("source snapshot batch size=%d PostgreSQL statements=%d want=8", count, statements)
			}
			for index := 0; index < count; index++ {
				result := results[index]
				if result.Query != queries[index] || result.Err != nil || result.Snapshot.Run.ID != queries[index].Reference.RunID || result.Snapshot.Run.ConversationID != queries[index].Reference.ConversationID || result.Snapshot.Authority != authority {
					t.Fatalf("result %d did not preserve query/run: query=%+v run=%+v authority=%+v err=%v", index, result.Query, result.Snapshot.Run, result.Snapshot.Authority, result.Err)
				}
				if result.Snapshot.Input == nil || result.Snapshot.Input.Sources == nil || len(result.Snapshot.Input.Sources.Runs) != 1 || len(result.Snapshot.Steps) != 1 || len(result.Snapshot.StepSources) != 1 || result.Snapshot.StepSources[0].Step != 0 {
					t.Fatalf("result %d lost frozen source projection: %+v", index, result.Snapshot)
				}
			}
			for index := count; index < len(results); index++ {
				if results[index].Query != queries[index] || results[index].Err == nil {
					t.Fatalf("item error %d was not isolated: %+v", index, results[index])
				}
			}

			authorityQueries := make([]dataaccess.ConversationSourceAuthorityQuery, len(queries))
			for index, item := range queries {
				authorityQueries[index] = dataaccess.ConversationSourceAuthorityQuery{Reference: item.Reference, Authority: item.Authority}
			}
			fixture.postgresql.ResetStatementCount()
			authorities, err := repo.ConversationSourceAuthorities(t.Context(), authorityQueries)
			if err != nil || len(authorities) != len(authorityQueries) {
				t.Fatalf("authority batch results=%d want=%d err=%v", len(authorities), len(authorityQueries), err)
			}
			if statements := fixture.postgresql.StatementCount(); statements != 1 {
				t.Fatalf("source authority batch size=%d PostgreSQL statements=%d want=1", count, statements)
			}
			for index := 0; index < count; index++ {
				if authorities[index].Query != authorityQueries[index] || authorities[index].Err != nil || authorities[index].Authority != authority {
					t.Fatalf("authority result %d changed order/value: %+v", index, authorities[index])
				}
			}
			for index := count; index < len(authorities); index++ {
				if authorities[index].Query != authorityQueries[index] || authorities[index].Err == nil {
					t.Fatalf("authority item error %d was not isolated: %+v", index, authorities[index])
				}
			}
		})
	}
}

func TestConversationSourceSnapshotsRejectsOversizedBatchBeforeDatabaseWork(t *testing.T) {
	store, _ := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	queries := make([]dataaccess.ConversationSourceSnapshotQuery, conversationSourceSnapshotBatchLimit+1)
	if results, err := repo.ConversationSourceSnapshots(t.Context(), queries); err == nil || results != nil {
		t.Fatalf("oversized source batch accepted: results=%d err=%v", len(results), err)
	}
}

var _ persistence.ConversationSourceRepository = (*ConversationStore)(nil)
