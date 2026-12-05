package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	harnessRetentionSoakDurationEnvironment = "DOMAINRY_HARNESS_RETENTION_SOAK_DURATION"
	harnessRetentionSoakEvidenceEnvironment = "DOMAINRY_HARNESS_RETENTION_SOAK_EVIDENCE"
)

type harnessRetentionSoakWorkerResult struct {
	batchDurations []time.Duration
	batches        int64
	rows           int64
	err            error
}

type harnessRetentionSoakEvidence struct {
	SchemaVersion                 int       `json:"schema_version"`
	Status                        string    `json:"status"`
	PostgreSQLVersion             string    `json:"postgresql_version"`
	StartedAt                     time.Time `json:"started_at"`
	CompletedAt                   time.Time `json:"completed_at"`
	ConfiguredDuration            string    `json:"configured_duration"`
	ActualDurationMilliseconds    int64     `json:"actual_duration_milliseconds"`
	BatchSize                     int       `json:"batch_size"`
	CleanupChunkSize              int       `json:"cleanup_chunk_size"`
	SeededOrphanRows              int64     `json:"seeded_orphan_rows"`
	CleanupCheckpoints            int64     `json:"cleanup_checkpoints"`
	CleanupDeletedRows            int64     `json:"cleanup_deleted_rows"`
	CleanupP95Milliseconds        float64   `json:"cleanup_p95_milliseconds"`
	CleanupP99Milliseconds        float64   `json:"cleanup_p99_milliseconds"`
	CleanupMaximumMilliseconds    float64   `json:"cleanup_maximum_milliseconds"`
	AdmissionBatches              int64     `json:"admission_batches"`
	SettlementBatches             int64     `json:"settlement_batches"`
	CommittedTransitions          int64     `json:"committed_transitions"`
	SettlementP95Milliseconds     float64   `json:"settlement_p95_milliseconds"`
	SettlementP99Milliseconds     float64   `json:"settlement_p99_milliseconds"`
	SettlementMaximumMilliseconds float64   `json:"settlement_maximum_milliseconds"`
	RemainingOrphanRows           int64     `json:"remaining_orphan_rows"`
	ActiveJournalRows             int64     `json:"active_journal_rows"`
	DatabaseDeadlocks             int64     `json:"database_deadlocks"`
	DatabaseRollbacks             int64     `json:"database_rollbacks"`
	PoolMaximumConnections        int       `json:"pool_maximum_connections"`
	PoolWaitCount                 int64     `json:"pool_wait_count"`
	PoolWaitMilliseconds          int64     `json:"pool_wait_milliseconds"`
}

type harnessRetentionSoakRunner struct {
	fixture   *postgresHarnessFixture
	retention *HarnessRetentionStore
	requests  []harness.CommitRequest
	duration  time.Duration
	chunkSize int
}

func TestHarnessRetentionPolicyRejectsUnboundedConfiguration(t *testing.T) {
	for _, value := range []struct {
		ttl   time.Duration
		chunk int
	}{{0, 100}, {time.Hour, 0}, {time.Hour, 5001}} {
		if _, err := NewHarnessRetentionPolicy(value.ttl, value.chunk); err == nil {
			t.Fatalf("invalid retention policy ttl=%s chunk=%d was accepted", value.ttl, value.chunk)
		}
	}
}

func TestHarnessRetentionPostgreSQLReturnsCheckpointCause(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	policy, err := NewHarnessRetentionPolicy(time.Hour, 100)
	if err != nil {
		t.Fatal(err)
	}
	retention, err := NewHarnessRetentionStore(fixture.store, policy)
	if err != nil {
		t.Fatal(err)
	}
	journal := fixture.store.Renderer().Table(harnessRunJournalTable)
	if _, err = fixture.store.Database().ExecContext(t.Context(), "DROP TABLE "+journal); err != nil {
		t.Fatalf("remove isolated retention test Journal: %v", err)
	}
	_, err = retention.Cleanup(t.Context(), time.Now().UTC())
	var postgresError *pgconn.PgError
	if err == nil || !strings.Contains(err.Error(), "clean Harness retention checkpoint") || !errors.As(err, &postgresError) {
		t.Fatalf("retention checkpoint did not preserve PostgreSQL cause and operation context: %v", err)
	}
}

func TestHarnessRetentionPostgreSQLUsesOneBoundedStatementAndPreservesParentEvidence(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	now := time.Now().UTC()

	retained := fixture.prepareDispatchRequests(t, "retention-retained", 1, 1)[0]
	retained.Outbox = []harness.OutboxMessage{{
		ID: "retention-retained-outbox", Topic: "run.changed",
		Payload: harnessCommitTestInput(t, "test.retention.outbox", map[string]any{"run": "retained"}),
	}}
	if _, err := fixture.commits.CommitDecision(t.Context(), retained); err != nil {
		t.Fatalf("commit retained Harness evidence: %v", err)
	}
	retainedScope, retainedRunID := retained.ScopeKey, string(retained.Decision.Transition.After.RunID())
	if _, err := fixture.store.Database().ExecContext(t.Context(),
		"UPDATE "+fixture.store.Renderer().Table(harnessRunOutboxTable)+" SET delivered_at=$1 WHERE scope_key=$2 AND run_id=$3",
		now.Add(-2*time.Hour).UnixMilli(), retainedScope, retainedRunID,
	); err != nil {
		t.Fatalf("age delivered retained Outbox: %v", err)
	}

	orphan := fixture.prepareDispatchRequests(t, "retention-orphan", 1, 1)[0]
	orphan.Outbox = []harness.OutboxMessage{{
		ID: "retention-orphan-outbox", Topic: "run.changed",
		Payload: harnessCommitTestInput(t, "test.retention.outbox", map[string]any{"run": "orphan"}),
	}}
	if _, err := fixture.commits.CommitDecision(t.Context(), orphan); err != nil {
		t.Fatalf("commit orphan Harness evidence: %v", err)
	}
	orphanScope, orphanRunID := orphan.ScopeKey, string(orphan.Decision.Transition.After.RunID())
	if _, err := fixture.store.Database().ExecContext(t.Context(),
		"INSERT INTO "+fixture.store.Renderer().Table(harnessRunEffectDependencyTable)+" (run_namespace,scope_key,run_id,effect_id,dependency_effect_id,dependency_index) VALUES ($1,$2,$3,$4,$5,$6)",
		agentRunKindConversation, orphanScope, orphanRunID, "retention-orphan-effect-000", "retention-orphan-dependency", 0,
	); err != nil {
		t.Fatalf("insert orphan Effect dependency evidence: %v", err)
	}
	if _, err := fixture.store.Database().ExecContext(t.Context(),
		"DELETE FROM "+fixture.store.Renderer().Table(agentRunTable)+" WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3",
		agentRunKindConversation, orphanScope, orphanRunID,
	); err != nil {
		t.Fatalf("remove retained parent Run: %v", err)
	}

	policy, err := NewHarnessRetentionPolicy(time.Hour, 100)
	if err != nil {
		t.Fatal(err)
	}
	retention, err := NewHarnessRetentionStore(fixture.store, policy)
	if err != nil {
		t.Fatal(err)
	}
	fixture.postgresql.ResetStatementCount()
	report, err := retention.Cleanup(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("retention SQL statements = %d, want 1", statements)
	}
	if report.Outbox != 2 || report.EffectDependencies != 1 || report.Effects != 1 || report.Journal != 2 || report.DeletedRows() != 6 || report.MayHaveMore {
		t.Fatalf("retention report = %+v", report)
	}

	statement := fmt.Sprintf(`SELECT
        (SELECT COUNT(*) FROM %s WHERE scope_key=$1 AND run_id=$2),
        (SELECT COUNT(*) FROM %s WHERE scope_key=$1 AND run_id=$2),
        (SELECT COUNT(*) FROM %s),
        (SELECT COUNT(*) FROM %s WHERE scope_key=$3 AND run_id=$4),
        (SELECT COUNT(*) FROM %s WHERE scope_key=$3 AND run_id=$4),
        (SELECT COUNT(*) FROM %s WHERE scope_key=$3 AND run_id=$4)`,
		fixture.store.Renderer().Table(harnessRunJournalTable),
		fixture.store.Renderer().Table(harnessRunEffectTable),
		fixture.store.Renderer().Table(harnessRunOutboxTable),
		fixture.store.Renderer().Table(harnessRunJournalTable),
		fixture.store.Renderer().Table(harnessRunEffectTable),
		fixture.store.Renderer().Table(harnessRunEffectDependencyTable),
	)
	var retainedJournal, retainedEffects, outboxRows, orphanJournal, orphanEffects, orphanDependencies int
	if err = fixture.store.Database().QueryRowContext(t.Context(), statement, retainedScope, retainedRunID, orphanScope, orphanRunID).Scan(
		&retainedJournal, &retainedEffects, &outboxRows, &orphanJournal, &orphanEffects, &orphanDependencies,
	); err != nil {
		t.Fatalf("verify retained Harness evidence: %v", err)
	}
	if retainedJournal != 2 || retainedEffects != 1 || outboxRows != 0 || orphanJournal != 0 || orphanEffects != 0 || orphanDependencies != 0 {
		t.Fatalf("retained/orphan evidence = journal %d effects %d outbox %d orphan journal/effects/dependencies %d/%d/%d", retainedJournal, retainedEffects, outboxRows, orphanJournal, orphanEffects, orphanDependencies)
	}
}

func TestHarnessOutboxDeliveryPostgreSQLPlanUsesPhysicalIndex(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	now := time.Now().UTC().UnixMilli()
	outbox := fixture.store.Renderer().Table(harnessRunOutboxTable)
	seed := `INSERT INTO ` + outbox + `
		(run_namespace,scope_key,run_id,message_id,topic,payload_json,created_revision,created_at,delivery_status,next_attempt_at,delivered_at)
		SELECT 'conversation','outbox-plan-scope','outbox-plan-run-' || value,
		       'outbox-plan-message-' || value,'run.changed','{}',1,$1::bigint-value::bigint,'pending',
		       CASE WHEN value <= 128 THEN $1::bigint-1000 ELSE $1::bigint+3600000 END,
		       $1::bigint-(value::bigint*1000)
        FROM generate_series(1,20000) AS value`
	if _, err := fixture.store.Database().ExecContext(t.Context(), seed, now); err != nil {
		t.Fatalf("seed Outbox plan rows: %v", err)
	}
	if _, err := fixture.store.Database().ExecContext(t.Context(), "ANALYZE "+outbox); err != nil {
		t.Fatalf("analyze Outbox plan rows: %v", err)
	}
	analyzer, err := newPostgresAgentRunWideTableAnalyzer(fixture, 1)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := analyzer.explain(t.Context(), "delivered_outbox", `SELECT id FROM `+outbox+` WHERE delivered_at IS NOT NULL AND delivered_at <= $1 ORDER BY delivered_at,created_at,id LIMIT 64`, now-time.Second.Milliseconds())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(plan.Indexes, "idx_agent_run_outbox_delivery_v1") {
		t.Fatalf("delivered Outbox plan indexes=%v nodes=%v", plan.Indexes, plan.NodeTypes)
	}
	if plan.RootActualRows != 64 || plan.SharedHitBlocks+plan.SharedReadBlocks == 0 {
		t.Fatalf("delivered Outbox plan = %+v", plan)
	}
	t.Logf("delivered Outbox plan index=%v estimated_rows=%.0f actual_rows=%.0f shared_hit=%d shared_read=%d execution_ms=%.3f", plan.Indexes, plan.RootEstimatedRows, plan.RootActualRows, plan.SharedHitBlocks, plan.SharedReadBlocks, plan.ExecutionMilliseconds)
	claimPlan, err := analyzer.explain(t.Context(), "claimable_outbox", `SELECT id FROM `+outbox+` WHERE (delivery_status IN ('pending','retry') AND next_attempt_at <= $1) OR (delivery_status='delivering' AND claim_expires_at <= $1) ORDER BY created_at,id LIMIT 64`, now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(claimPlan.Indexes, "idx_agent_run_outbox_claim_v1") || claimPlan.RootActualRows != 64 {
		t.Fatalf("claimable Outbox plan = %+v", claimPlan)
	}
	t.Logf("claimable Outbox plan index=%v estimated_rows=%.0f actual_rows=%.0f shared_hit=%d shared_read=%d execution_ms=%.3f", claimPlan.Indexes, claimPlan.RootEstimatedRows, claimPlan.RootActualRows, claimPlan.SharedHitBlocks, claimPlan.SharedReadBlocks, claimPlan.ExecutionMilliseconds)
}

func TestHarnessEffectRecoveryPostgreSQLPlanUsesPhysicalIndex(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	request := fixture.prepareDispatchRequests(t, "effect-recovery-plan", 1, 200)[0]
	if _, err := fixture.commits.CommitDecision(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	effects := fixture.store.Renderer().Table(harnessRunEffectTable)
	if _, err := fixture.store.Database().ExecContext(t.Context(), "ANALYZE "+effects); err != nil {
		t.Fatal(err)
	}
	analyzer, err := newPostgresAgentRunWideTableAnalyzer(fixture, 1)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := analyzer.explain(t.Context(), "unsettled_effects", `SELECT id FROM `+effects+` WHERE status='prepared' ORDER BY uncertain_at,updated_at LIMIT 64`)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(prepared.Indexes, "idx_agent_run_effect_recovery_v1") || prepared.RootActualRows != 64 {
		t.Fatalf("unsettled Effect plan = %+v", prepared)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), `UPDATE `+effects+` SET status='uncertain',uncertain_at=$1 WHERE id IN (SELECT id FROM `+effects+` ORDER BY id LIMIT 10)`, time.Now().UTC().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), "ANALYZE "+effects); err != nil {
		t.Fatal(err)
	}
	uncertain, err := analyzer.explain(t.Context(), "uncertain_effects", `SELECT id FROM `+effects+` WHERE status='uncertain' ORDER BY uncertain_at,updated_at LIMIT 64`)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(uncertain.Indexes, "idx_agent_run_effect_recovery_v1") || uncertain.RootActualRows != 10 {
		t.Fatalf("uncertain Effect plan = %+v", uncertain)
	}
	t.Logf("Effect recovery plans prepared_index=%v prepared_ms=%.3f uncertain_index=%v uncertain_ms=%.3f", prepared.Indexes, prepared.ExecutionMilliseconds, uncertain.Indexes, uncertain.ExecutionMilliseconds)
}

func TestHarnessRetentionPostgreSQLDoesNotBlockBatchCommit(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	journal := fixture.store.Renderer().Table(harnessRunJournalTable)
	seed := `INSERT INTO ` + journal + `
        (run_namespace,scope_key,run_id,sequence,signal_kind,decision_digest,commit_digest,commit_json,occurred_at)
        SELECT 'conversation','orphan-retention-' || value,'orphan-retention-run-' || value,
               1,'start',repeat('a',64),repeat('b',64),'{}',$1
        FROM generate_series(1,5000) AS value`
	if _, err := fixture.store.Database().ExecContext(t.Context(), seed, time.Now().Add(-2*time.Hour).UnixMilli()); err != nil {
		t.Fatalf("seed concurrent orphan Journal rows: %v", err)
	}
	analyzer, err := newPostgresAgentRunWideTableAnalyzer(fixture, 1)
	if err != nil {
		t.Fatal(err)
	}
	requests, _, _, err := analyzer.prepareDecisionBatch(t.Context(), 100, "retention-concurrent")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewHarnessRetentionPolicy(time.Hour, 1000)
	if err != nil {
		t.Fatal(err)
	}
	retention, err := NewHarnessRetentionStore(fixture.store, policy)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	start := make(chan struct{})
	var wait sync.WaitGroup
	wait.Add(2)
	var cleanupReport HarnessRetentionReport
	var cleanupErr, commitErr error
	startedAt := time.Now()
	go func() {
		defer wait.Done()
		<-start
		cleanupReport, cleanupErr = retention.Cleanup(ctx, time.Now().UTC())
	}()
	go func() {
		defer wait.Done()
		<-start
		var receipts []harness.CommitReceipt
		receipts, commitErr = fixture.commits.CommitDecisionBatch(ctx, requests)
		if commitErr == nil && len(receipts) != len(requests) {
			commitErr = fmt.Errorf("batch receipts=%d want=%d", len(receipts), len(requests))
		}
	}()
	close(start)
	wait.Wait()
	duration := time.Since(startedAt)
	if err = errors.Join(cleanupErr, commitErr); err != nil {
		t.Fatal(err)
	}
	if cleanupReport.Journal != 1000 || !cleanupReport.MayHaveMore {
		t.Fatalf("concurrent cleanup report = %+v", cleanupReport)
	}
	if duration >= 10*time.Second {
		t.Fatalf("concurrent cleanup and batch commit took %s", duration)
	}
	t.Logf("concurrent retention deleted=%d batch_commits=%d elapsed=%s pool_waits=%d", cleanupReport.DeletedRows(), len(requests), duration, fixture.postgresql.Database().Stats().WaitCount)
}

func TestHarnessRetentionPostgreSQLSoakDoesNotBlockSettlement(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	const (
		orphanRows = 20_000
		batchSize  = 100
		chunkSize  = 500
	)
	journal := fixture.store.Renderer().Table(harnessRunJournalTable)
	seed := `INSERT INTO ` + journal + `
        (run_namespace,scope_key,run_id,sequence,signal_kind,decision_digest,commit_digest,commit_json,occurred_at)
        SELECT 'conversation','retention-soak-orphan-' || value,'retention-soak-orphan-run-' || value,
               1,'start',repeat('a',64),repeat('b',64),'{}',$1
        FROM generate_series(1,$2) AS value`
	if _, err := fixture.store.Database().ExecContext(t.Context(), seed, time.Now().Add(-2*time.Hour).UnixMilli(), orphanRows); err != nil {
		t.Fatalf("seed retention soak orphan Journal rows: %v", err)
	}
	analyzer, err := newPostgresAgentRunWideTableAnalyzer(fixture, 1)
	if err != nil {
		t.Fatal(err)
	}
	requests, _, _, err := analyzer.prepareDecisionBatch(t.Context(), batchSize, "retention-soak-active")
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewHarnessRetentionPolicy(time.Hour, chunkSize)
	if err != nil {
		t.Fatal(err)
	}
	retention, err := NewHarnessRetentionStore(fixture.store, policy)
	if err != nil {
		t.Fatal(err)
	}
	runner := &harnessRetentionSoakRunner{
		fixture: fixture, retention: retention, requests: requests,
		duration: harnessRetentionSoakDuration(t), chunkSize: chunkSize,
	}
	evidence, runErr := runner.Run(t.Context(), orphanRows)
	emitErr := emitHarnessRetentionSoakEvidence(evidence, harnessRetentionSoakEvidencePath(t))
	if err = errors.Join(runErr, emitErr); err != nil {
		t.Fatal(err)
	}
	t.Logf("Harness retention PostgreSQL soak evidence: cleanup=%d deleted=%d settlement_batches=%d p99_cleanup=%.3fms p99_settlement=%.3fms pool_waits=%d",
		evidence.CleanupCheckpoints, evidence.CleanupDeletedRows, evidence.SettlementBatches,
		evidence.CleanupP99Milliseconds, evidence.SettlementP99Milliseconds, evidence.PoolWaitCount,
	)
}

func (runner *harnessRetentionSoakRunner) Run(ctx context.Context, seededOrphans int64) (harnessRetentionSoakEvidence, error) {
	if runner == nil || runner.fixture == nil || runner.fixture.store == nil || runner.retention == nil || len(runner.requests) < 1 || runner.duration <= 0 || runner.chunkSize < 1 || seededOrphans < 1 {
		return harnessRetentionSoakEvidence{}, fmt.Errorf("Harness retention soak runner is invalid")
	}
	var postgresVersion string
	if err := runner.fixture.store.Database().QueryRowContext(ctx, "SHOW server_version").Scan(&postgresVersion); err != nil {
		return harnessRetentionSoakEvidence{}, fmt.Errorf("read Harness retention soak PostgreSQL version: %w", err)
	}
	beforeDeadlocks, beforeRollbacks, err := harnessRetentionDatabaseCounters(ctx, runner.fixture)
	if err != nil {
		return harnessRetentionSoakEvidence{}, err
	}
	beforePool := runner.fixture.postgresql.Database().Stats()
	startedAt := time.Now()
	scheduleContext, stop := context.WithTimeout(ctx, runner.duration)
	defer stop()
	start := make(chan struct{})
	cleanupResults := make(chan harnessRetentionSoakWorkerResult, 1)
	settlementResults := make(chan harnessRetentionSoakWorkerResult, 1)
	go func() { cleanupResults <- runner.runCleanupWorker(ctx, scheduleContext, start) }()
	go func() { settlementResults <- runner.runSettlementWorker(ctx, scheduleContext, start) }()
	close(start)
	cleanup := <-cleanupResults
	settlement := <-settlementResults
	completedAt := time.Now()
	afterPool := runner.fixture.postgresql.Database().Stats()
	afterDeadlocks, afterRollbacks, counterErr := harnessRetentionDatabaseCounters(ctx, runner.fixture)
	remainingOrphans, activeJournal, countErr := runner.journalCounts(ctx)

	evidence := harnessRetentionSoakEvidence{
		SchemaVersion: 1, PostgreSQLVersion: postgresVersion,
		StartedAt: startedAt.UTC(), CompletedAt: completedAt.UTC(),
		ConfiguredDuration: runner.duration.String(), ActualDurationMilliseconds: completedAt.Sub(startedAt).Milliseconds(),
		BatchSize: len(runner.requests), CleanupChunkSize: runner.chunkSize, SeededOrphanRows: seededOrphans,
		CleanupCheckpoints: cleanup.batches, CleanupDeletedRows: cleanup.rows,
		CommittedTransitions: settlement.rows, RemainingOrphanRows: remainingOrphans, ActiveJournalRows: activeJournal,
		DatabaseDeadlocks: afterDeadlocks - beforeDeadlocks, DatabaseRollbacks: afterRollbacks - beforeRollbacks,
		PoolMaximumConnections: afterPool.MaxOpenConnections,
		PoolWaitCount:          afterPool.WaitCount - beforePool.WaitCount,
		PoolWaitMilliseconds:   (afterPool.WaitDuration - beforePool.WaitDuration).Milliseconds(),
	}
	if settlement.batches > 0 {
		evidence.AdmissionBatches = 1
		evidence.SettlementBatches = settlement.batches - 1
	}
	evidence.CleanupP95Milliseconds, evidence.CleanupP99Milliseconds, evidence.CleanupMaximumMilliseconds = harnessRetentionDurationMetrics(cleanup.batchDurations)
	evidence.SettlementP95Milliseconds, evidence.SettlementP99Milliseconds, evidence.SettlementMaximumMilliseconds = harnessRetentionDurationMetrics(settlement.batchDurations)
	runErr := errors.Join(cleanup.err, settlement.err, counterErr, countErr)
	if validationErr := validateHarnessRetentionSoakEvidence(evidence); validationErr != nil {
		runErr = errors.Join(runErr, validationErr)
	}
	if runErr != nil {
		evidence.Status = "failed"
		return evidence, runErr
	}
	evidence.Status = "passed"
	return evidence, nil
}

func (runner *harnessRetentionSoakRunner) runCleanupWorker(parent, schedule context.Context, start <-chan struct{}) harnessRetentionSoakWorkerResult {
	result := harnessRetentionSoakWorkerResult{}
	<-start
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-schedule.Done():
			return result
		default:
		}
		operationContext, cancel := context.WithTimeout(parent, 5*time.Second)
		startedAt := time.Now()
		report, err := runner.retention.Cleanup(operationContext, time.Now().UTC())
		cancel()
		result.batchDurations = append(result.batchDurations, time.Since(startedAt))
		if err != nil {
			result.err = fmt.Errorf("run Harness retention soak cleanup checkpoint %d: %w", result.batches+1, err)
			return result
		}
		result.batches++
		result.rows += report.DeletedRows()
		select {
		case <-schedule.Done():
			return result
		case <-ticker.C:
		}
	}
}

func (runner *harnessRetentionSoakRunner) runSettlementWorker(parent, schedule context.Context, start <-chan struct{}) harnessRetentionSoakWorkerResult {
	result := harnessRetentionSoakWorkerResult{}
	<-start
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-schedule.Done():
			return result
		default:
		}
		operationContext, cancel := context.WithTimeout(parent, 5*time.Second)
		startedAt := time.Now()
		err := runner.commitSettlementBatch(operationContext)
		cancel()
		result.batchDurations = append(result.batchDurations, time.Since(startedAt))
		if err != nil {
			result.err = fmt.Errorf("run Harness retention soak settlement batch %d: %w", result.batches+1, err)
			return result
		}
		result.batches++
		result.rows += int64(len(runner.requests))
		select {
		case <-schedule.Done():
			return result
		case <-ticker.C:
		}
	}
}

func (runner *harnessRetentionSoakRunner) commitSettlementBatch(ctx context.Context) error {
	receipts, err := runner.fixture.commits.CommitDecisionBatch(ctx, runner.requests)
	if err != nil {
		return fmt.Errorf("commit %d Harness retention soak transitions: %w", len(runner.requests), err)
	}
	if len(receipts) != len(runner.requests) {
		return fmt.Errorf("Harness retention soak received %d commit receipts, want %d", len(receipts), len(runner.requests))
	}
	next := make([]harness.CommitRequest, len(runner.requests))
	for index, request := range runner.requests {
		if !receipts[index].Valid() || receipts[index].Duplicate {
			return fmt.Errorf("Harness retention soak commit receipt %d is invalid", index)
		}
		state := request.Decision.Transition.After
		sequence := state.Sequence() + 1
		occurredAt := max(time.Now().UnixMilli(), state.UpdatedAtUnixMilli())
		var decision harness.Decision
		if state.Wait() == harness.WaitStateNone {
			decision, err = runner.fixture.kernel.Advance(state, harness.WaitSignal{Sequence: sequence, OccurredAt: occurredAt, Reason: harness.WaitStateInteraction})
		} else {
			decision, err = runner.fixture.kernel.Advance(state, harness.ResumeSignal{Sequence: sequence, OccurredAt: occurredAt, Reason: harness.WaitStateInteraction})
		}
		if err != nil {
			return fmt.Errorf("advance Harness retention soak Run %q: %w", state.RunID(), err)
		}
		next[index] = harnessCommitTestRequest(request.ScopeKey, request.Fence, decision)
	}
	runner.requests = next
	return nil
}

func (runner *harnessRetentionSoakRunner) journalCounts(ctx context.Context) (int64, int64, error) {
	journal := runner.fixture.store.Renderer().Table(harnessRunJournalTable)
	statement := `SELECT
        COUNT(*) FILTER (WHERE scope_key LIKE 'retention-soak-orphan-%'),
        COUNT(*) FILTER (WHERE scope_key LIKE 'retention-soak-active-scope-%')
        FROM ` + journal
	var orphanRows, activeRows int64
	if err := runner.fixture.store.Database().QueryRowContext(ctx, statement).Scan(&orphanRows, &activeRows); err != nil {
		return 0, 0, fmt.Errorf("count Harness retention soak Journal rows: %w", err)
	}
	return orphanRows, activeRows, nil
}

func harnessRetentionDatabaseCounters(ctx context.Context, fixture *postgresHarnessFixture) (int64, int64, error) {
	var deadlocks, rollbacks int64
	if err := fixture.store.Database().QueryRowContext(ctx, `SELECT deadlocks,xact_rollback FROM pg_stat_database WHERE datname=current_database()`).Scan(&deadlocks, &rollbacks); err != nil {
		return 0, 0, fmt.Errorf("read Harness retention soak database counters: %w", err)
	}
	return deadlocks, rollbacks, nil
}

func harnessRetentionDurationMetrics(values []time.Duration) (float64, float64, float64) {
	if len(values) == 0 {
		return 0, 0, 0
	}
	ordered := append([]time.Duration(nil), values...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left] < ordered[right] })
	return float64(percentileDuration(ordered, .95).Microseconds()) / 1000,
		float64(percentileDuration(ordered, .99).Microseconds()) / 1000,
		float64(ordered[len(ordered)-1].Microseconds()) / 1000
}

func validateHarnessRetentionSoakEvidence(evidence harnessRetentionSoakEvidence) error {
	var failures []error
	if evidence.PostgreSQLVersion == "" || evidence.CleanupCheckpoints < 2 || evidence.AdmissionBatches != 1 || evidence.SettlementBatches < 1 || evidence.CommittedTransitions < int64(evidence.BatchSize*2) {
		failures = append(failures, fmt.Errorf("Harness retention soak workload is incomplete: cleanup=%d admission=%d settlement=%d transitions=%d",
			evidence.CleanupCheckpoints, evidence.AdmissionBatches, evidence.SettlementBatches, evidence.CommittedTransitions))
	}
	if evidence.CleanupDeletedRows+evidence.RemainingOrphanRows != evidence.SeededOrphanRows || evidence.RemainingOrphanRows != 0 {
		failures = append(failures, fmt.Errorf("Harness retention soak orphan accounting deleted=%d remaining=%d seeded=%d",
			evidence.CleanupDeletedRows, evidence.RemainingOrphanRows, evidence.SeededOrphanRows))
	}
	if evidence.ActiveJournalRows != evidence.CommittedTransitions {
		failures = append(failures, fmt.Errorf("Harness retention soak active Journal rows=%d committed transitions=%d", evidence.ActiveJournalRows, evidence.CommittedTransitions))
	}
	if evidence.CleanupMaximumMilliseconds >= 5000 || evidence.SettlementMaximumMilliseconds >= 5000 {
		failures = append(failures, fmt.Errorf("Harness retention soak exceeded the 5s lock-timeout bound: cleanup=%.3fms settlement=%.3fms", evidence.CleanupMaximumMilliseconds, evidence.SettlementMaximumMilliseconds))
	}
	if evidence.DatabaseDeadlocks != 0 || evidence.DatabaseRollbacks != 0 {
		failures = append(failures, fmt.Errorf("Harness retention soak database deadlocks=%d rollbacks=%d", evidence.DatabaseDeadlocks, evidence.DatabaseRollbacks))
	}
	if evidence.PoolMaximumConnections != 8 || evidence.PoolWaitCount != 0 || evidence.PoolWaitMilliseconds != 0 {
		failures = append(failures, fmt.Errorf("Harness retention soak pool max=%d waits=%d wait_ms=%d", evidence.PoolMaximumConnections, evidence.PoolWaitCount, evidence.PoolWaitMilliseconds))
	}
	return errors.Join(failures...)
}

func harnessRetentionSoakDuration(t testing.TB) time.Duration {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(harnessRetentionSoakDurationEnvironment))
	if raw == "" {
		return 5 * time.Second
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration < time.Second || duration > 30*time.Minute {
		t.Fatalf("%s must be between 1s and 30m", harnessRetentionSoakDurationEnvironment)
	}
	return duration
}

func harnessRetentionSoakEvidencePath(t testing.TB) string {
	t.Helper()
	path := strings.TrimSpace(os.Getenv(harnessRetentionSoakEvidenceEnvironment))
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("%s must be an absolute path", harnessRetentionSoakEvidenceEnvironment)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil || !info.IsDir() {
		t.Fatalf("%s parent directory is invalid: %v", harnessRetentionSoakEvidenceEnvironment, err)
	}
	return path
}

func emitHarnessRetentionSoakEvidence(evidence harnessRetentionSoakEvidence, path string) error {
	if path == "" {
		return nil
	}
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Harness retention soak evidence: %w", err)
	}
	if err = os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
		return fmt.Errorf("write Harness retention soak evidence %q: %w", path, err)
	}
	return nil
}
