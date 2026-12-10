package agent

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

type countingTaskSystemDatabase struct {
	modulehost.Database
	queries int
	beginTx int
}

func (database *countingTaskSystemDatabase) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	database.queries++
	return database.Database.QueryContext(ctx, statement, args...)
}

func (database *countingTaskSystemDatabase) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	database.beginTx++
	return database.Database.BeginTx(ctx, options)
}

func TestTaskSystemWorkerUsesConstantDatabaseStagesAcrossTenants(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("tasks_%d", size), func(t *testing.T) {
			fixture := newPostgresAgentTaskFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := NewAgentTaskRunStore(store)
			now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
			for index := 0; index < size; index++ {
				id := fmt.Sprintf("system-task-%03d", index)
				run := agentmodel.AgentTaskRun{
					ID: id, TenantID: fmt.Sprintf("tenant-%03d", index), TaskKey: "review", TaskVersion: "1",
					Status: agentmodel.AgentTaskRunPending, IdempotencyKey: id, MaxAttempts: 1,
					CreatedAt: now.Add(time.Duration(index) * time.Millisecond), UpdatedAt: now.Add(time.Duration(index) * time.Millisecond),
				}
				if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
					t.Fatalf("create %s replayed=%t err=%v", id, replayed, err)
				}
			}
			counting := &countingTaskSystemDatabase{Database: database}
			repository.db = counting
			scope := agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "constant-stage test"}
			fixture.postgresql.ResetStatementCount()
			runs, err := repository.ListAgentTaskRunsForWorker(t.Context(), scope, agentpersistence.AgentTaskRunFilter{
				Statuses: []agentmodel.AgentTaskRunStatus{agentmodel.AgentTaskRunPending}, Limit: size,
			})
			if err != nil {
				t.Fatal(err)
			}
			// Fixed stages load Runs, Provider Effect attempts, Memory candidate
			// receipts, Tool receipts and operator actions. The count is identical
			// for 1/10/100 Runs.
			if statements := fixture.postgresql.StatementCount(); len(runs) != size || counting.queries != 5 || counting.beginTx != 0 || statements != 5 {
				t.Fatalf("listed=%d/%d queries=%d transactions=%d PostgreSQL statements=%d", len(runs), size, counting.queries, counting.beginTx, statements)
			}

			counting.queries, counting.beginTx = 0, 0
			fixture.postgresql.ResetStatementCount()
			claim, found, err := repository.ClaimNextAgentTaskRunForWorker(t.Context(), scope, "system-worker", now, time.Minute)
			if err != nil || !found || claim.Run.ID == "" {
				t.Fatalf("claim=%+v found=%t err=%v", claim, found, err)
			}
			if counting.beginTx != 1 || counting.queries != 0 {
				t.Fatalf("system claim stages transactions=%d out-of-transaction-queries=%d", counting.beginTx, counting.queries)
			}
			if statements := fixture.postgresql.StatementCount(); statements != 14 {
				t.Fatalf("system claim batch size=%d PostgreSQL statements=%d want=14 including the bounded recovery probe and ready projection", size, statements)
			}
		})
	}
}

func TestTaskSystemWorkerSkipsRecoveryProbeUntilIntervalExpires(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repository := newTestAgentTaskRunStore(t, fixture.store)
	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	for index := 0; index < 2; index++ {
		id := fmt.Sprintf("system-probe-task-%d", index)
		run := agentmodel.AgentTaskRun{
			ID: id, TenantID: fmt.Sprintf("system-probe-tenant-%d", index), TaskKey: "review", TaskVersion: "1",
			Status: agentmodel.AgentTaskRunPending, IdempotencyKey: id, MaxAttempts: 1,
			CreatedAt: now.Add(time.Duration(index) * time.Millisecond), UpdatedAt: now.Add(time.Duration(index) * time.Millisecond),
		}
		if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
			t.Fatalf("create %s replayed=%t err=%v", id, replayed, err)
		}
	}
	scope := agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "recovery probe interval test"}
	fixture.postgresql.ResetStatementCount()
	if _, found, err := repository.ClaimNextAgentTaskRunForWorker(t.Context(), scope, "system-probe-worker-1", now, time.Minute); err != nil || !found {
		t.Fatalf("initial claim found=%t err=%v", found, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 14 {
		t.Fatalf("initial system claim statements=%d want=14", statements)
	}

	fixture.postgresql.ResetStatementCount()
	if _, found, err := repository.ClaimNextAgentTaskRunForWorker(t.Context(), scope, "system-probe-worker-2", now.Add(time.Millisecond), time.Minute); err != nil || !found {
		t.Fatalf("steady-state claim found=%t err=%v", found, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 5 {
		t.Fatalf("steady-state system claim statements=%d want=5 for preflight, locked candidate, atomic claim and transaction", statements)
	}
}

func TestTaskSystemWorkerClaimsDistinctRowsConcurrently(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repository := NewAgentTaskRunStore(fixture.store)
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)
	const workers = 32
	for index := 0; index < workers; index++ {
		id := fmt.Sprintf("concurrent-system-task-%02d", index)
		run := agentmodel.AgentTaskRun{
			ID: id, TenantID: "concurrent-system-tenant", TaskKey: "review", TaskVersion: "1",
			Status: agentmodel.AgentTaskRunPending, IdempotencyKey: id, MaxAttempts: 1,
			CreatedAt: now.Add(time.Duration(index) * time.Millisecond), UpdatedAt: now.Add(time.Duration(index) * time.Millisecond),
		}
		if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
			t.Fatalf("create %s replayed=%t err=%v", id, replayed, err)
		}
	}
	clock := fixture.store.Renderer().Table(agentRunSchedulerClockTable)
	if _, err := fixture.postgresql.Database().ExecContext(t.Context(), "UPDATE "+clock+" SET last_recovery_at=$1 WHERE queue_key=$2", now.UnixMilli(), runReadyQueueKey(agentRunKindTask, "")); err != nil {
		t.Fatal(err)
	}

	type claimResult struct {
		id    string
		found bool
		err   error
	}
	results := make(chan claimResult, workers)
	start := make(chan struct{})
	var group sync.WaitGroup
	fixture.postgresql.ResetStatementCount()
	for index := 0; index < workers; index++ {
		index := index
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			claim, found, err := repository.ClaimNextAgentTaskRunForWorker(
				t.Context(),
				agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "concurrent locked claim test"},
				fmt.Sprintf("concurrent-system-worker-%02d", index), now.Add(time.Second), time.Minute,
			)
			results <- claimResult{id: claim.Run.ID, found: found, err: err}
		}()
	}
	close(start)
	group.Wait()
	close(results)

	claimed := make(map[string]bool, workers)
	for result := range results {
		if result.err != nil || !result.found || result.id == "" {
			t.Fatalf("concurrent claim id=%q found=%t err=%v", result.id, result.found, result.err)
		}
		if claimed[result.id] {
			t.Fatalf("Task %q was claimed twice", result.id)
		}
		claimed[result.id] = true
	}
	if len(claimed) != workers {
		t.Fatalf("distinct claims=%d want=%d", len(claimed), workers)
	}
	if statements := fixture.postgresql.StatementCount(); statements != workers*5 {
		t.Fatalf("concurrent system claim statements=%d want=%d", statements, workers*5)
	}
}

func TestTaskSystemWorkerTakesOverExpiredLeaseWhenRecoveryProbeIsDue(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repository := NewAgentTaskRunStore(fixture.store)
	now := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{
		ID: "system-expired-task", TenantID: "system-expired-tenant", TaskKey: "review", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "system-expired-task", MaxAttempts: 2,
		CreatedAt: now, UpdatedAt: now,
	}
	if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
		t.Fatalf("create expired task replayed=%t err=%v", replayed, err)
	}
	initial, found, err := repository.ClaimNext(t.Context(), run.TenantID, "expired-owner", now, time.Second)
	if err != nil || !found {
		t.Fatalf("initial tenant claim found=%t err=%v", found, err)
	}

	scope := agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "expired lease takeover test"}
	fixture.postgresql.ResetStatementCount()
	taken, found, err := repository.ClaimNextAgentTaskRunForWorker(t.Context(), scope, "recovery-owner", now.Add(2*time.Second), time.Minute)
	if err != nil || !found {
		t.Fatalf("takeover claim found=%t err=%v", found, err)
	}
	if taken.Run.ID != run.ID || taken.Lease.Owner != "recovery-owner" || taken.Lease.FencingToken != initial.Lease.FencingToken+1 {
		t.Fatalf("takeover claim=%+v initial_fence=%d", taken, initial.Lease.FencingToken)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 15 {
		t.Fatalf("lease takeover statements=%d want=15", statements)
	}
	heartbeat, err := repository.Heartbeat(t.Context(), run.TenantID, run.ID, initial.Lease.Owner, initial.Lease.FencingToken, now.Add(2*time.Second), time.Minute)
	if err != nil || !heartbeat.Lost {
		t.Fatalf("superseded Task heartbeat=%+v err=%v", heartbeat, err)
	}
	lease := fixture.store.leaseRuntime.snapshot().Task
	if lease.Takeovers != 1 || lease.Recovery.Samples != 1 || lease.Recovery.P50Milliseconds != 1000 || lease.Heartbeats != 1 || lease.LeaseLost != 1 {
		t.Fatalf("physical Task lease recovery=%+v", lease)
	}
}

func TestTaskReadyQueueProjectionFollowsAdmissionClaimAndRetry(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repository := newTestAgentTaskRunStore(t, fixture.store)
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{
		ID: "ready-projection-task", TenantID: "ready-projection-tenant", TaskKey: "review", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "ready-projection-task", MaxAttempts: 2,
		CreatedAt: now, UpdatedAt: now,
	}
	if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
		t.Fatalf("create ready projection task replayed=%t err=%v", replayed, err)
	}
	assertReadyRows := func(want int) {
		t.Helper()
		var count int
		if err := fixture.postgresql.Database().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+fixture.store.Renderer().Table(agentTaskReadyQueueTable)+" WHERE tenant_id=$1 AND run_id=$2", run.TenantID, run.ID).Scan(&count); err != nil || count != want {
			t.Fatalf("ready projection rows=%d want=%d err=%v", count, want, err)
		}
	}
	assertReadyRows(1)

	first, found, err := repository.ClaimNext(t.Context(), run.TenantID, "ready-worker-1", now, time.Minute)
	if err != nil || !found {
		t.Fatalf("initial claim found=%t err=%v", found, err)
	}
	assertReadyRows(0)

	retryAt := now.Add(time.Minute)
	retry := first.Run
	retry.Status, retry.NextAttemptAt, retry.UpdatedAt = agentmodel.AgentTaskRunRetryScheduled, &retryAt, now.Add(time.Second)
	scheduleAgentTestTaskRetry(t, repository, retry, retryAt)
	assertReadyRows(1)
	if _, found, err = repository.ClaimNext(t.Context(), run.TenantID, "ready-worker-early", retryAt.Add(-time.Millisecond), time.Minute); err != nil || found {
		t.Fatalf("early retry claim found=%t err=%v", found, err)
	}
	second, found, err := repository.ClaimNext(t.Context(), run.TenantID, "ready-worker-2", retryAt, time.Minute)
	if err != nil || !found {
		t.Fatalf("due retry claim found=%t err=%v", found, err)
	}
	if second.Lease.FencingToken != first.Lease.FencingToken+1 {
		t.Fatalf("retry fence=%d want=%d", second.Lease.FencingToken, first.Lease.FencingToken+1)
	}
	assertReadyRows(0)
}
