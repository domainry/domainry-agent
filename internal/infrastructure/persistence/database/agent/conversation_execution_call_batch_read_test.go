package agent

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func TestConversationExecutionCallBatchReadKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("calls_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			claim := persistence.ConversationClaim{Authority: authority, Run: sdk.ConversationRun{ConversationID: "receipt-conversation", ID: "receipt-run"}}
			now := time.Now().UTC().Truncate(time.Millisecond)
			records := make([]persistence.ConversationToolExecution, size)
			queries := make([]dataaccess.ConversationExecutionCallQuery, size)
			for index := range records {
				callID := fmt.Sprintf("receipt-call-%03d", index)
				records[index] = persistence.ConversationToolExecution{
					Step:           0,
					Call:           sdk.ConversationToolCall{ID: callID, Name: "records_read", Arguments: `{}`},
					Definition:     sdk.ConversationToolDefinition{Key: "records_read", Version: "1", ActionKey: "records.read", Effect: "read", Idempotency: "natural", TimeoutMillis: 1000, MaxOutputBytes: 4096},
					IdempotencyKey: fmt.Sprintf("receipt:%03d", index),
					Authorization:  sdk.ConversationToolAuthorization{Granted: true, Revision: "current"},
					State:          "completed", Result: &sdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"ok":true}`)},
					CreatedAt: now, UpdatedAt: now,
				}
				queries[index] = dataaccess.ConversationExecutionCallQuery{ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: 0, CallID: callID, Authority: authority}
			}
			if err := repository.insertConversationToolBatch(t.Context(), fixture.postgresql.Database(), claim, 0, records); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationExecutionCalls(t.Context(), queries)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("execution call results=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != queries[index] || result.Err != nil || result.Record.Call.ID != queries[index].CallID {
					t.Fatalf("execution call result %d changed identity: %+v", index, result)
				}
			}
		})
	}
}
