package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func TestAssignmentHandoffFactsUseThreeStableBatchQueriesForOneTenAndHundredRuns(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("runs_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewConversationStore(store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			delegation := sdk.ConversationDelegation{ID: "delegation_assignment_batch", OwnerUserID: authority.UserID}
			assignment := sdk.ConversationDelegationAssignment{
				Number: 1, TaskID: "task_assignment_batch", ConversationID: "conversation_assignment_batch",
				AgentID: "agent_assignment_batch", AgentRevision: 3,
			}
			record := conversationAssignmentRecord{ConversationDelegationAssignment: assignment, ExecutionAuthority: &authority}
			agent := sdk.ConversationAgentSnapshot{ID: assignment.AgentID, Revision: assignment.AgentRevision}
			task := sdk.ConversationTask{
				ID: assignment.TaskID, DelegationID: delegation.ID, ExecutionConversationID: assignment.ConversationID,
				SourceConversationID: "conversation_assignment_source", Status: sdk.ConversationTaskStatusCompleted,
				Goal: "verify batch handoff", Agent: &agent, CreatedAt: now, UpdatedAt: now,
			}
			insertConversationTaskProjectionFixture(t, store, authority, task, "request_assignment_batch")

			for index := 0; index < size; index++ {
				runID := fmt.Sprintf("run_assignment_batch_%03d", index)
				run := conversationRunRow{Authority: authority, Run: sdk.ConversationRun{
					ID: runID, ConversationID: assignment.ConversationID, ClientMessageID: "message_" + runID,
					RequestHash: "request_" + runID, Status: "completed", Agent: &agent,
					BackgroundTask: &sdk.ConversationTaskExecution{TaskID: assignment.TaskID, DelegationID: delegation.ID},
					CreatedAt:      now.Add(time.Duration(index) * time.Millisecond), UpdatedAt: now.Add(time.Duration(index) * time.Millisecond),
				}}
				raw, encodeErr := conversationRunPayload(run)
				if encodeErr != nil {
					t.Fatal(encodeErr)
				}
				statement, args, buildErr := query.NewInsertBuilder(store.Renderer(), agentRunTable).Columns(
					"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "owner_key", "conversation_id", "runtime_id", "authority_tenant_id", "user_id", "role_key", "conversation_agent_id", "request_hash", "status", "lease_owner", "fencing_token", "lease_expires_at", "event_seq", "conversation_eligible_at", "created_at", "updated_at", "payload_json",
				).Values(agentRunKindConversation, conversationRunScopeKey(authority, assignment.ConversationID), conversationRunTenantKey(authority), runID, run.Run.ClientMessageID, conversationOwner(authority), assignment.ConversationID, authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey, conversationRunAgentID(run.Run), run.Run.RequestHash, run.Run.Status, "", int64(0), int64(0), int64(0), run.Run.CreatedAt.UnixMilli(), run.Run.CreatedAt.UnixMilli(), run.Run.UpdatedAt.UnixMilli(), raw).Build()
				if buildErr != nil {
					t.Fatal(buildErr)
				}
				if _, err := database.ExecContext(t.Context(), statement, args...); err != nil {
					t.Fatal(err)
				}
			}

			readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = readTx.Rollback() })
			counting := &countingConversationDB{conversationDB: readTx}
			fixture.postgresql.ResetStatementCount()
			resolved, err := repository.resolveAssignmentAuthorities(t.Context(), counting, delegation, []conversationAssignmentRecord{record}, authority)
			if err != nil {
				t.Fatal(err)
			}
			runs, err := repository.loadAssignmentRuns(t.Context(), counting, delegation, resolved)
			if err != nil {
				t.Fatal(err)
			}
			tools, err := repository.loadAssignmentTools(t.Context(), counting, runs)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(runs) != size || len(tools) != 0 || counting.queries != 3 || statements != 3 {
				t.Fatalf("runs=%d/%d tool-groups=%d queries=%d PostgreSQL statements=%d want=3", len(runs), size, len(tools), counting.queries, statements)
			}
		})
	}
}
