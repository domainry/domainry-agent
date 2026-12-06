package agent

import (
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
)

func TestExpireConversationInteractionsKeepsPostgreSQLStatementCountConstant(t *testing.T) {
	const expectedStatements int64 = 21
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("interactions_%d", size), func(t *testing.T) {
			fixture := newPostgresAgentTaskFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			for index := 0; index < size; index++ {
				claim := interactionFixture(t, repository, fmt.Sprintf("expiry-batch-%03d-%03d", size, index))
				if _, err := repository.WaitExecution(t.Context(), claim, agentpersistence.ConversationWait{
					Step: 0, CallID: "call", Kind: "confirmation", Question: "Expire this interaction?", TTL: time.Millisecond,
				}); err != nil {
					t.Fatalf("wait for interaction %d: %v", index, err)
				}
			}
			time.Sleep(5 * time.Millisecond)
			fixture.postgresql.ResetStatementCount()
			count, err := repository.ExpireInteractions(t.Context(), conversationTestAuthority().RuntimeID, 100)
			if err != nil {
				t.Fatalf("expire %d Conversation Interactions: %v", size, err)
			}
			if count != size {
				t.Fatalf("expired=%d want=%d", count, size)
			}
			statements := fixture.postgresql.StatementCount()
			t.Logf("expiry batch size=%d PostgreSQL statements=%d", size, statements)
			if statements != expectedStatements {
				t.Fatalf("expiry batch size=%d PostgreSQL statements=%d want=%d", size, statements, expectedStatements)
			}

			var failedRuns, expiredInteractions int
			database := fixture.postgresql.Database()
			if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+fixture.store.Renderer().Table(agentRunTable)+` WHERE run_kind = 'conversation' AND status = 'failed' AND conversation_error_code = 'interaction_expired'`).Scan(&failedRuns); err != nil {
				t.Fatalf("count failed Conversation Runs: %v", err)
			}
			if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+fixture.store.Renderer().Table(interactionTable)+` WHERE status = 'expired'`).Scan(&expiredInteractions); err != nil {
				t.Fatalf("count expired Conversation Interactions: %v", err)
			}
			if failedRuns != size || expiredInteractions != size {
				t.Fatalf("failed_runs=%d expired_interactions=%d want=%d", failedRuns, expiredInteractions, size)
			}
		})
	}
}

func TestExpireConversationInteractionsInterruptsGeneratedMessagesInBatch(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "expiry-generated-message"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "expiry-generated-message", Message: "Create one"}, authority); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "expiry-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim expiry Run found=%v err=%v", found, err)
	}
	if err = repository.AppendDelta(t.Context(), claim, 0, "Waiting for confirmation"); err != nil {
		t.Fatal(err)
	}
	input := executionStoreInput()
	if _, _, err = repository.ExecutionStep(t.Context(), claim, 0, &input); err != nil {
		t.Fatal(err)
	}
	if err = repository.CompleteExecutionStep(t.Context(), claim, 0, agentsdk.ConversationStepResult{
		Message:      agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "call", Name: "create_thing", Arguments: `{"name":"one"}`}}},
		FinishReason: "tool_calls",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = repository.WaitExecution(t.Context(), claim, agentpersistence.ConversationWait{
		Step: 0, CallID: "call", Kind: "confirmation", Question: "Expire this interaction?", TTL: time.Millisecond,
	}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	if count, expireErr := repository.ExpireInteractions(t.Context(), authority.RuntimeID, 100); expireErr != nil || count != 1 {
		t.Fatalf("expired=%d err=%v", count, expireErr)
	}
	messages, err := repository.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages.Items) != 2 || messages.Items[1].Generation == nil || messages.Items[1].Generation.Status != "interrupted" {
		t.Fatalf("expired Run left generated message active: %+v", messages.Items)
	}
}
