package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/testsupport/databasetest"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
)

type observedToolLedgerDB struct {
	*sql.DB
	started chan struct{}
	once    sync.Once
}

func (s *observedToolLedgerDB) BeginTx(ctx context.Context, options *sql.TxOptions) (*sql.Tx, error) {
	tx, err := s.DB.BeginTx(ctx, options)
	s.once.Do(func() { close(s.started) })
	return tx, err
}

func TestPostgreSQLToolLedgerWaitsForRunRowLockAndChargesOnce(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	store, db := fixture.store, fixture.postgresql.Database()
	repository := NewAgentTaskRunStore(store)
	now := time.Now().UTC()
	const tenant, runID, worker = "tenant-a", "tool-ledger", "worker"
	run := agentmodel.AgentTaskRun{ID: runID, TenantID: tenant, TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: runID, MaxAttempts: 2, CreatedAt: now, UpdatedAt: now}
	if _, _, err := createAgentTestTaskRun(t, repository, run); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repository.ClaimAgentTaskRun(t.Context(), tenant, runID, worker, now, time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v error=%v", found, err)
	}
	start := agentpersistence.AgentToolCallStart{
		TenantID: tenant, TaskRunID: runID, Tool: "get_record", InputHash: "synthetic-input",
		Owner: worker, FencingToken: claim.Lease.FencingToken, MaxToolCalls: 1, CostUnits: 2, MaxCostUnits: 2,
		Authorization: agentmodel.AgentAuthorizationEvidence{Decision: "allowed", Code: "tool_allowed", AuthorizationRevision: "tool-auth-fixture"},
	}
	var callRef string
	var count int
	withCompetingToolLedgerWrite(t, repository, store, db, tenant, runID, func() error {
		var err error
		callRef, count, err = repository.BeginAgentToolCall(t.Context(), start)
		return err
	})
	if callRef == "" || count != 1 {
		t.Fatalf("call=%q count=%d", callRef, count)
	}
	finish := agentpersistence.AgentToolCallFinish{TenantID: tenant, TaskRunID: runID, CallRef: callRef, Status: "executed", Owner: worker, FencingToken: claim.Lease.FencingToken}
	withCompetingToolLedgerWrite(t, repository, store, db, tenant, runID, func() error {
		return repository.FinishAgentToolCall(t.Context(), finish)
	})
	if err := repository.FinishAgentToolCall(t.Context(), finish); err != nil {
		t.Fatalf("replay finish: %v", err)
	}
	if _, _, err := repository.BeginAgentToolCall(t.Context(), start); err == nil || err.Error() != "agent.task.tool_call_limit" {
		t.Fatalf("begin beyond tool budget: %v", err)
	}
	stale := start
	stale.FencingToken++
	if _, _, err := repository.BeginAgentToolCall(t.Context(), stale); err == nil || err.Error() != "agent.task.tool_fence_rejected" {
		t.Fatalf("begin under a different fence: %v", err)
	}
	stored, found, err := repository.Get(t.Context(), tenant, runID)
	if err != nil || !found {
		t.Fatalf("stored task found=%v error=%v", found, err)
	}
	invocations := stored.Evidence.ToolInvocations
	if stored.ToolCallCount != 1 || len(invocations) != 1 || invocations[0].Ref != callRef || invocations[0].Attempt != 1 || invocations[0].Status != "executed" || invocations[0].CostUnits != 2 {
		t.Fatalf("tool ledger count=%d invocations=%+v", stored.ToolCallCount, invocations)
	}
	if len(stored.Evidence.Authorization) != 1 || stored.Evidence.Authorization[0].AuthorizationRevision != "tool-auth-fixture" {
		t.Fatalf("Tool authorization was not hydrated from the ledger: %+v", stored.Evidence.Authorization)
	}
	var raw []byte
	if err := db.QueryRowContext(t.Context(), `SELECT payload_json FROM `+store.Renderer().Table(agentRunTable)+` WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3`, agentRunKindTask, tenant, runID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var snapshot struct {
		Evidence map[string]json.RawMessage `json:"evidence"`
	}
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	if _, found := snapshot.Evidence["tool_invocations"]; found {
		t.Fatal("Task Tool invocations remained duplicated in payload_json")
	}
	if _, found := snapshot.Evidence["tool_invocation_refs"]; found {
		t.Fatal("Task Tool invocation references remained duplicated in payload_json")
	}
	if _, found := snapshot.Evidence["authorization"]; found {
		t.Fatal("Task Tool authorization remained duplicated in payload_json")
	}
	var attempt, cost, finishedAt int
	var status, inputHash string
	if err := db.QueryRowContext(t.Context(), `SELECT attempt_number,status,input_hash,cost_units,finished_at FROM `+store.Renderer().Table(agentTaskToolCallTable)+` WHERE scope_key=$1 AND run_id=$2 AND call_ref=$3`, tenant, runID, callRef).
		Scan(&attempt, &status, &inputHash, &cost, &finishedAt); err != nil {
		t.Fatal(err)
	}
	if attempt != 1 || status != "executed" || inputHash != start.InputHash || cost != start.CostUnits || finishedAt <= 0 {
		t.Fatalf("physical Tool receipt attempt=%d status=%q input=%q cost=%d finished=%d", attempt, status, inputHash, cost, finishedAt)
	}
}

func newPostgresAgentTaskFixture(t testing.TB) *postgresHarnessFixture {
	t.Helper()
	fixture := newPostgresHarnessFixture(t)
	migrations, err := sharedworkerscope.SchemaMigrationsForDialect(fixture.store.Renderer())
	if err != nil {
		t.Fatalf("compile PostgreSQL worker-scope schema: %v", err)
	}
	if err = (databasetest.PostgreSQLMigrationBatch{}).Apply(t.Context(), fixture.postgresql.Database(), migrations); err != nil {
		t.Fatalf("apply PostgreSQL worker-scope migration batch: %v", err)
	}
	return fixture
}

func withCompetingToolLedgerWrite(t *testing.T, repository *AgentTaskRunStore, store *Store, db *sql.DB, tenantID, runID string, operation func() error) {
	t.Helper()
	tx, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			t.Errorf("rollback PostgreSQL Tool ledger blocker: %v", rollbackErr)
		}
	}()
	if _, err := tx.ExecContext(t.Context(), "UPDATE "+store.Renderer().Table(agentRunTable)+" SET updated_at=updated_at+1 WHERE tenant_id=$1 AND run_id=$2", tenantID, runID); err != nil {
		t.Fatal(err)
	}
	observed := &observedToolLedgerDB{DB: db, started: make(chan struct{})}
	repository.db = observed
	defer func() { repository.db = db }()
	finished := make(chan error, 1)
	go func() { finished <- operation() }()
	<-observed.started
	// Hold the target Run row longer than the ledger's full snapshot-retry
	// backoff so the PostgreSQL row-lock behavior is observable.
	select {
	case err := <-finished:
		t.Fatalf("ledger returned before the writer released its transaction: %v", err)
	case <-time.After(650 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		<-finished
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatalf("ledger after write contention: %v", err)
	}
}
