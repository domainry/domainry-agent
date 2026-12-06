package agent

import (
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationTaskCompletionBatchKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("completions_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			owner := conversationOwner(authority)
			now := time.Now().UTC().Truncate(time.Millisecond)
			queries := make([]dataaccess.ConversationTaskCompletionQuery, size)
			insert := query.NewInsertBuilder(fixture.store.Renderer(), conversationItemTable).Columns(
				"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "subject_id", "run_id", "seq", "payload_json",
			)
			for index := range queries {
				taskID := fmt.Sprintf("completion-batch-task-%03d", index)
				revision := int64(index + 1)
				source := agentsdk.ConversationRunReference{ConversationID: "completion-conversation", RunID: "completion-run", BeforeStep: 1}
				completion := agentsdk.ConversationTaskCompletionRecord{
					Revision: revision, Kind: "agent_assessment", RecordedAt: now,
					Submission: agentsdk.ConversationTaskCompletionSubmission{
						AgreementRevision: 1, Summary: "Completion checked", Source: &source,
						Artifacts: []agentsdk.ConversationArtifactReference{},
					},
				}
				stored := storedConversationTaskCompletion{Completion: completion, Task: agentsdk.ConversationTask{ID: taskID}}
				insert.Values(
					owner, source.ConversationID, conversationItemCompletion, conversationTaskCompletionItemKey(taskID, revision),
					conversationTaskItemReference(taskID, fmt.Sprintf("client-%03d", index)), taskID, source.RunID, revision, conversationJSONParam(stored),
				)
				queries[index] = dataaccess.ConversationTaskCompletionQuery{TaskID: taskID, Revision: revision, Authority: authority}
			}
			statement, args, err := insert.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationTaskCompletions(t.Context(), queries)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("Task completions=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != queries[index] || result.Err != nil || result.Completion.Revision != queries[index].Revision {
					t.Fatalf("Task completion result %d changed identity: %+v", index, result)
				}
			}
		})
	}
}
