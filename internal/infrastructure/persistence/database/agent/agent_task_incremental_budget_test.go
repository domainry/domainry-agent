package agent

import (
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	"github.com/domainry/domainry-agent/internal/harness"
)

func TestPostgreSQLTaskComplexPathIncrementalStatementBudgets(t *testing.T) {
	t.Run("tool_reservation", func(t *testing.T) {
		fixture, repository, _, claim := preparePostgreSQLIncrementalBudgetTask(t, "tool", harness.NoRetryPolicy(), 1)
		start := agentpersistence.AgentToolCallStart{
			TenantID: claim.Run.TenantID, TaskRunID: claim.Run.ID, Tool: "records_read", InputHash: "tool-budget-input",
			Owner: claim.Lease.Owner, FencingToken: claim.Lease.FencingToken, MaxToolCalls: 2, CostUnits: 1, MaxCostUnits: 2,
		}
		fixture.postgresql.ResetStatementCount()
		callRef, count, err := repository.BeginAgentToolCall(t.Context(), start)
		if err != nil || count != 1 {
			t.Fatalf("reserve Tool call count=%d err=%v", count, err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 6 {
			t.Fatalf("Tool reservation statements=%d want=6", statements)
		}
		fixture.postgresql.ResetStatementCount()
		err = repository.FinishAgentToolCall(t.Context(), agentpersistence.AgentToolCallFinish{
			TenantID: start.TenantID, TaskRunID: start.TaskRunID, CallRef: callRef, Status: "executed",
			Owner: start.Owner, FencingToken: start.FencingToken,
		})
		if err != nil {
			t.Fatal(err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 6 {
			t.Fatalf("Tool settlement statements=%d want=6", statements)
		}
	})

	t.Run("memory_freeze", func(t *testing.T) {
		fixture, _, service, claim := preparePostgreSQLIncrementalBudgetTask(t, "memory", harness.NoRetryPolicy(), 1)
		snapshot := agentsdk.MemoryContextSnapshot{
			ID: "incremental-budget-memory", Consumer: agentsdk.AgentMemoryConsumerTask,
			QueryHash: "incremental-budget-query", ContentHash: "incremental-budget-content",
			Receipts: []agentsdk.MemoryContextReceipt{{
				ProviderKey: "personal", MemoryID: "incremental-budget-item", Revision: "1",
				Decision: agentsdk.AgentMemoryDecisionSelected, Reasons: []string{"relevant"}, ContentHash: "incremental-budget-item-content",
			}},
			FrozenAt: time.Date(2026, 12, 11, 12, 0, 2, 0, time.UTC),
		}
		fixture.postgresql.ResetStatementCount()
		frozen, err := service.FreezeMemoryContext(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, snapshot)
		if err != nil || frozen.Evidence.Memory == nil || frozen.Evidence.Memory.SnapshotID != snapshot.ID {
			t.Fatalf("freeze Memory snapshot=%+v err=%v", frozen.Evidence.Memory, err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 4 {
			t.Fatalf("Memory freeze statements=%d want=4", statements)
		}
	})

	t.Run("approval_wait_and_resolution", func(t *testing.T) {
		fixture, _, service, claim := preparePostgreSQLIncrementalBudgetTask(t, "approval", harness.NoRetryPolicy(), 1)
		fixture.postgresql.ResetStatementCount()
		waiting, err := service.WaitForApproval(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, "incremental-budget-proposal", claim.Run.Evidence)
		if err != nil || waiting.Status != agentmodel.AgentTaskRunWaitingApproval {
			t.Fatalf("wait for approval status=%s err=%v", waiting.Status, err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 8 {
			t.Fatalf("approval wait statements=%d want=8", statements)
		}
		fixture.postgresql.ResetStatementCount()
		resolved, replayed, err := service.ResolveApproval(t.Context(), waiting.TenantID, waiting.ID, agentpersistence.AgentTaskApprovalResolution{
			ProposalID: "incremental-budget-proposal", Decision: "approved", Actor: "reviewer",
			Execution: map[string]any{"status": "completed"},
		})
		if err != nil || replayed || resolved.Status != agentmodel.AgentTaskRunSucceeded {
			t.Fatalf("resolve approval status=%s replayed=%t err=%v", resolved.Status, replayed, err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 16 {
			t.Fatalf("approval resolution statements=%d want=16", statements)
		}
	})

	t.Run("terminal_failure", func(t *testing.T) {
		fixture, _, service, claim := preparePostgreSQLIncrementalBudgetTask(t, "terminal-failure", harness.NoRetryPolicy(), 1)
		fixture.postgresql.ResetStatementCount()
		failed, err := service.FailAttempt(
			t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken,
			string(harness.FailureClassTerminal), "provider_rejected", false, time.Time{},
		)
		if err != nil || !failed.Status.Terminal() {
			t.Fatalf("terminal failure status=%s err=%v", failed.Status, err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 11 {
			t.Fatalf("terminal failure statements=%d want=11", statements)
		}
	})

	t.Run("retry_schedule", func(t *testing.T) {
		policy, err := harness.NewRetryPolicy(harness.RetryPolicySpec{
			MaxAttempts: 2, BaseDelayMillis: 10, MaxDelayMillis: 10, MaxElapsedMillis: 60_000,
		})
		if err != nil {
			t.Fatal(err)
		}
		fixture, _, service, claim := preparePostgreSQLIncrementalBudgetTask(t, "retry", policy, 2)
		fixture.postgresql.ResetStatementCount()
		failed, err := service.FailAttempt(
			t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken,
			string(harness.FailureClassRetryable), "provider_unavailable", true, time.Time{},
		)
		if err != nil || failed.Status != agentmodel.AgentTaskRunRetryScheduled || failed.NextAttemptAt == nil {
			t.Fatalf("retry failure status=%s next=%v err=%v", failed.Status, failed.NextAttemptAt, err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 10 {
			t.Fatalf("retry schedule statements=%d want=10", statements)
		}
	})
}

func preparePostgreSQLIncrementalBudgetTask(
	t *testing.T,
	suffix string,
	policy harness.RetryPolicy,
	maxAttempts int,
) (*postgresHarnessFixture, *AgentTaskRunStore, *agentapplication.TaskStateService, agentpersistence.AgentTaskClaim) {
	t.Helper()
	fixture := newPostgresAgentTaskFixture(t)
	repository := newTestAgentTaskRunStore(t, fixture.store)
	now := time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	service := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	runID := "incremental-budget-" + suffix
	run := agentmodel.AgentTaskRun{
		ID: runID, TenantID: "incremental-budget-tenant-" + suffix, TaskKey: "review", TaskVersion: "1",
		IdempotencyKey: runID, MaxAttempts: maxAttempts, MaxToolCalls: 2, MaxCostUnits: 2,
	}
	created, replayed, err := service.CreateTaskRun(t.Context(), run, agentTestRunEnvelopeWithRetry(t, runID, harness.RunModeTask, policy))
	if err != nil || replayed {
		t.Fatalf("create incremental budget Task replayed=%t err=%v", replayed, err)
	}
	now = now.Add(time.Second)
	claim, found, err := service.ClaimTask(t.Context(), created.TenantID, created.ID, "incremental-budget-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim incremental budget Task found=%t err=%v", found, err)
	}
	return fixture, repository, service, claim
}
