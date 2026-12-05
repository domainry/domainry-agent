package agent

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

func TestPostgreSQLTaskBudgetReservationsAreAtomicAndFenced(t *testing.T) {
	store := newPostgresAgentTaskFixture(t).store
	repo := NewAgentTaskRunStore(store)
	now := time.Now().UTC()
	run := agentmodel.AgentTaskRun{ID: "budget", TenantID: "tenant", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "budget", MaxAttempts: 1, MaxToolCalls: 4, MaxCostUnits: 5, CreatedAt: now, UpdatedAt: now}
	if _, _, err := createAgentTestTaskRun(t, repo, run); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repo.ClaimNextAgentTaskRunForWorker(t.Context(), persistence.SystemScope{Kind: persistence.AgentSystemScopeKindGlobal, Purpose: "budget test"}, "worker", now, time.Minute)
	if err != nil || !found {
		t.Fatal(err)
	}
	start := persistence.AgentToolCallStart{TenantID: run.TenantID, TaskRunID: run.ID, Tool: "query_records", InputHash: "budget-input", Owner: claim.Lease.Owner, FencingToken: claim.Lease.FencingToken, MaxToolCalls: 4, MaxCostUnits: 5, CostUnits: 2}
	wrong := start
	wrong.FencingToken++
	if _, _, err := repo.BeginAgentToolCall(t.Context(), wrong); err == nil {
		t.Fatal("foreign worker reserved budget")
	}
	var successes atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := repo.BeginAgentToolCall(t.Context(), start); err == nil {
				successes.Add(1)
			} else {
				var coded *agentsdk.Error
				if !errors.As(err, &coded) || coded.Code != "agent.task.cost_budget_exceeded" {
					t.Errorf("unexpected rejection: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 2 {
		t.Fatalf("cost budget admitted %d concurrent calls", successes.Load())
	}
	// Reopen the repository over the same committed state: the budget is not
	// an in-memory counter that a service restart resets.
	repo = NewAgentTaskRunStore(store)
	if _, count, err := repo.BeginAgentToolCall(t.Context(), start); err == nil || count != 2 {
		t.Fatalf("restart lost durable usage: count=%d err=%v", count, err)
	}
	firstAttempt, found, err := repo.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found {
		t.Fatalf("load first attempt: found=%v err=%v", found, err)
	}
	terminalAt := now.Add(time.Second)
	firstAttempt.Status = agentmodel.AgentTaskRunCancelled
	firstAttempt.Outcome = "cancelled"
	firstAttempt.CompletedAt = &terminalAt
	firstAttempt.UpdatedAt = terminalAt
	firstAttempt.Revision++
	if err := repo.SaveRunning(t.Context(), firstAttempt, claim.Lease.Owner, claim.Lease.FencingToken); err != nil {
		t.Fatalf("finish first attempt: %v", err)
	}
	terminal, found, err := repo.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found {
		t.Fatalf("load terminal task: found=%v err=%v", found, err)
	}
	expectedRevision := terminal.Revision
	terminal.Status = agentmodel.AgentTaskRunPending
	terminal.Outcome = ""
	terminal.CompletedAt = nil
	terminal.UpdatedAt = terminalAt.Add(time.Second)
	terminal.Revision++
	if err := repo.SaveOperationalTransition(t.Context(), terminal, agentmodel.AgentTaskRunCancelled, expectedRevision); err != nil {
		t.Fatalf("schedule manual retry: %v", err)
	}
	secondClaim, found, err := repo.ClaimAgentTaskRun(t.Context(), run.TenantID, run.ID, "worker-2", terminalAt.Add(2*time.Second), time.Minute)
	if err != nil || !found || secondClaim.Run.Attempt != 2 {
		t.Fatalf("claim second attempt: claim=%+v found=%v err=%v", secondClaim, found, err)
	}
	secondStart := start
	secondStart.Owner = secondClaim.Lease.Owner
	secondStart.FencingToken = secondClaim.Lease.FencingToken
	for wantCount := 3; wantCount <= 4; wantCount++ {
		if _, count, err := repo.BeginAgentToolCall(t.Context(), secondStart); err != nil || count != wantCount {
			t.Fatalf("second attempt reservation count=%d want=%d err=%v", count, wantCount, err)
		}
	}
	if _, count, err := repo.BeginAgentToolCall(t.Context(), secondStart); err == nil || count != 4 {
		t.Fatalf("second attempt exceeded fresh budget: count=%d err=%v", count, err)
	}
	stored, found, err := repo.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found {
		t.Fatalf("load aggregate ledger: found=%v err=%v", found, err)
	}
	if stored.ToolCallCount != 4 || len(stored.Evidence.ToolInvocations) != 4 {
		t.Fatalf("aggregate ledger lost calls: count=%d evidence=%+v", stored.ToolCallCount, stored.Evidence.ToolInvocations)
	}
	for index, invocation := range stored.Evidence.ToolInvocations {
		wantAttempt := 1
		if index >= 2 {
			wantAttempt = 2
		}
		if invocation.Attempt != wantAttempt {
			t.Fatalf("invocation %d attempt=%d want=%d evidence=%+v", index, invocation.Attempt, wantAttempt, stored.Evidence.ToolInvocations)
		}
	}
}
