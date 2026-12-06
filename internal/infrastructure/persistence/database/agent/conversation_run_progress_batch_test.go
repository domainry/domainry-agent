package agent

import (
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func TestConversationRunProgressBatchKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 32} {
		t.Run(fmt.Sprintf("progress_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: fmt.Sprintf("progress-%d", size)}, authority)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: fmt.Sprintf("progress-%d", size), Message: "Finalize the plan"}, authority); err != nil {
				t.Fatal(err)
			}
			claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, fmt.Sprintf("progress-worker-%d", size), time.Minute)
			if err != nil || !found {
				t.Fatalf("claim Conversation Run: found=%t err=%v", found, err)
			}
			now := time.Now().UTC()
			stages := make([]agentsdk.ConversationRunPlanStep, size)
			items := make([]dataaccess.ConversationRunProgressAppend, size)
			for index := range stages {
				key := fmt.Sprintf("step_%02d", index)
				stages[index] = agentsdk.ConversationRunPlanStep{Key: key, Label: "Optional step", Optional: true, Binding: agentsdk.ConversationRunPlanBinding{Kind: "tool", Tools: []string{"lookup"}}}
				items[index] = dataaccess.ConversationRunProgressAppend{Attempt: claim.Run.Attempt, ProgressKey: key, Status: agentsdk.ConversationRunProgressSkipped, UpdatedAt: now.Add(time.Duration(index+1) * time.Millisecond)}
			}
			if err = repository.AppendEvent(t.Context(), claim, "run.plan.created", map[string]any{
				"attempt": claim.Run.Attempt, "key": "batch_plan", "label": "Batch plan", "stages": stages, "updated_at": now,
			}); err != nil {
				t.Fatal(err)
			}

			fixture.postgresql.ResetStatementCount()
			if err = repository.AppendConversationRunProgressBatch(t.Context(), claim, items); err != nil {
				t.Fatal(err)
			}
			// The PostgreSQL counter includes BEGIN and COMMIT around the claim
			// read, one multi-row event INSERT, and one fenced Run UPDATE.
			if statements := fixture.postgresql.StatementCount(); statements != 5 {
				t.Fatalf("Run progress batch size=%d PostgreSQL statements=%d want=5", size, statements)
			}
		})
	}
}

func TestConversationRunProgressBatchRollsBackEveryItemOnProjectionFailure(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "progress-rollback"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "progress-rollback", Message: "Finalize the plan"}, authority); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "progress-rollback-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim Conversation Run: found=%t err=%v", found, err)
	}
	now := time.Now().UTC()
	stages := []agentsdk.ConversationRunPlanStep{
		{Key: "first", Label: "First", Optional: true, Binding: agentsdk.ConversationRunPlanBinding{Kind: "tool", Tools: []string{"lookup"}}},
		{Key: "second", Label: "Second", Optional: true, Binding: agentsdk.ConversationRunPlanBinding{Kind: "tool", Tools: []string{"lookup"}}},
	}
	if err = repository.AppendEvent(t.Context(), claim, "run.plan.created", map[string]any{
		"attempt": claim.Run.Attempt, "key": "rollback_plan", "label": "Rollback plan", "stages": stages, "updated_at": now,
	}); err != nil {
		t.Fatal(err)
	}
	err = repository.AppendConversationRunProgressBatch(t.Context(), claim, []dataaccess.ConversationRunProgressAppend{
		{Attempt: claim.Run.Attempt, ProgressKey: "first", Status: agentsdk.ConversationRunProgressSkipped, UpdatedAt: now.Add(time.Millisecond)},
		{Attempt: claim.Run.Attempt, ProgressKey: "missing", Status: agentsdk.ConversationRunProgressSkipped, UpdatedAt: now.Add(2 * time.Millisecond)},
	})
	requireConversationCode(t, err, "run_progress_not_planned")

	run, err := repository.Run(t.Context(), conversation.ID, claim.Run.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	if run.Plan == nil || run.Plan.Steps[0].Status != agentsdk.ConversationRunProgressPlanned || run.Plan.Steps[1].Status != agentsdk.ConversationRunProgressPlanned {
		t.Fatalf("failed batch partially changed Run Plan: %+v", run.Plan)
	}
}
