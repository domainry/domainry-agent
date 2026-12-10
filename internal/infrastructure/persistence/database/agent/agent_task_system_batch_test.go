package agent

import (
	"context"
	"database/sql"
	"fmt"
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
			if statements := fixture.postgresql.StatementCount(); statements != 13 {
				t.Fatalf("system claim batch size=%d PostgreSQL statements=%d want=13", size, statements)
			}
		})
	}
}
