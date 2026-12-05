//go:build soak

package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	ormdriver "github.com/domainry/domainry-orm/driver"
	"github.com/domainry/domainry-orm/query"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

const (
	postgresHarnessSoakDurationEnvironment       = "DOMAINRY_HARNESS_SOAK_DURATION"
	postgresHarnessSoakWorkersEnvironment        = "DOMAINRY_HARNESS_SOAK_WORKERS"
	postgresHarnessSoakBatchSizeEnvironment      = "DOMAINRY_HARNESS_SOAK_BATCH_SIZE"
	postgresHarnessSoakIntervalEnvironment       = "DOMAINRY_HARNESS_SOAK_INTERVAL"
	postgresHarnessSoakSampleIntervalEnvironment = "DOMAINRY_HARNESS_SOAK_SAMPLE_INTERVAL"
	postgresHarnessSoakLockIntervalEnvironment   = "DOMAINRY_HARNESS_SOAK_LOCK_SAMPLE_INTERVAL"
	postgresHarnessSoakEvidenceEnvironment       = "DOMAINRY_HARNESS_SOAK_EVIDENCE"
	postgresHarnessQualifiedDuration             = 30 * time.Minute
)

type postgresHarnessSoakConfig struct {
	Duration       time.Duration
	Workers        int
	BatchSize      int
	Interval       time.Duration
	SampleInterval time.Duration
	LockInterval   time.Duration
	EvidencePath   string
}

type postgresHarnessSoakRun struct {
	scope string
	fence harness.LeaseFence
	state harness.State
}

type postgresHarnessSoakWorker struct {
	id     int
	runner *postgresHarnessSoakRunner
	runs   []*postgresHarnessSoakRun
}

type postgresHarnessSoakWorkerResult struct {
	batchDurations []time.Duration
	err            error
}

type postgresHarnessSoakRetryCounts struct {
	Total         int64 `json:"total"`
	Serialization int64 `json:"serialization_failures"`
	Deadlock      int64 `json:"deadlocks"`
	Unavailable   int64 `json:"unavailable"`
	Timeout       int64 `json:"timeouts"`
	Unknown       int64 `json:"unknown"`
}

func (counts postgresHarnessSoakRetryCounts) subtract(before postgresHarnessSoakRetryCounts) postgresHarnessSoakRetryCounts {
	return postgresHarnessSoakRetryCounts{
		Total: counts.Total - before.Total, Serialization: counts.Serialization - before.Serialization,
		Deadlock: counts.Deadlock - before.Deadlock, Unavailable: counts.Unavailable - before.Unavailable,
		Timeout: counts.Timeout - before.Timeout, Unknown: counts.Unknown - before.Unknown,
	}
}

type postgresHarnessSoakSnapshot struct {
	ElapsedMilliseconds    int64                          `json:"elapsed_milliseconds"`
	Transitions            int64                          `json:"transitions"`
	BatchCommits           int64                          `json:"batch_commits"`
	Goroutines             int                            `json:"goroutines"`
	HeapAllocBytes         uint64                         `json:"heap_alloc_bytes"`
	HeapObjects            uint64                         `json:"heap_objects"`
	SchemaBytes            int64                          `json:"schema_bytes"`
	JournalRows            int64                          `json:"journal_rows"`
	WALBytes               int64                          `json:"wal_bytes"`
	WALRecords             int64                          `json:"wal_records"`
	WALFullPageImages      int64                          `json:"wal_full_page_images"`
	WALStatBytes           int64                          `json:"wal_stat_bytes"`
	WALBuffersFull         int64                          `json:"wal_buffers_full"`
	CheckpointsTimed       int64                          `json:"checkpoints_timed"`
	CheckpointsRequested   int64                          `json:"checkpoints_requested"`
	CheckpointWriteMillis  float64                        `json:"checkpoint_write_milliseconds"`
	CheckpointSyncMillis   float64                        `json:"checkpoint_sync_milliseconds"`
	CheckpointBuffers      int64                          `json:"checkpoint_buffers"`
	BackendBuffers         int64                          `json:"backend_buffers"`
	DatabaseTransactions   int64                          `json:"database_transactions"`
	DatabaseRollbacks      int64                          `json:"database_rollbacks"`
	DatabaseBlocksRead     int64                          `json:"database_blocks_read"`
	DatabaseBlocksHit      int64                          `json:"database_blocks_hit"`
	SchemaBlocksRead       int64                          `json:"schema_blocks_read"`
	SchemaBlocksHit        int64                          `json:"schema_blocks_hit"`
	DatabaseDeadlocks      int64                          `json:"database_deadlocks"`
	DatabaseTemporaryBytes int64                          `json:"database_temporary_bytes"`
	DatabaseLockWaiters    int64                          `json:"database_lock_waiters"`
	LockSamples            int64                          `json:"lock_samples"`
	LockSamplesWithWaiters int64                          `json:"lock_samples_with_waiters"`
	LockWaiterObservations int64                          `json:"lock_waiter_observations"`
	LongestLockWaitMillis  int64                          `json:"longest_lock_wait_milliseconds"`
	Retries                postgresHarnessSoakRetryCounts `json:"transient_retries"`
	DatabaseOpen           int                            `json:"database_open_connections"`
	DatabaseInUse          int                            `json:"database_in_use_connections"`
	DatabaseIdle           int                            `json:"database_idle_connections"`
	DatabaseWaitCount      int64                          `json:"database_wait_count"`
	DatabaseWaitDuration   int64                          `json:"database_wait_duration_milliseconds"`
}

type postgresHarnessSoakPhaseEvidence struct {
	Name                        string                         `json:"name"`
	CacheRegime                 string                         `json:"cache_regime"`
	PhysicalCacheEvicted        bool                           `json:"physical_cache_evicted"`
	DurationMilliseconds        int64                          `json:"duration_milliseconds"`
	Transitions                 int64                          `json:"transitions"`
	BatchCommits                int64                          `json:"batch_commits"`
	BatchP50Milliseconds        float64                        `json:"batch_p50_milliseconds"`
	BatchP95Milliseconds        float64                        `json:"batch_p95_milliseconds"`
	BatchP99Milliseconds        float64                        `json:"batch_p99_milliseconds"`
	SchemaBlocksRead            int64                          `json:"schema_blocks_read"`
	SchemaBlocksHit             int64                          `json:"schema_blocks_hit"`
	SchemaBufferHitRatio        *float64                       `json:"schema_buffer_hit_ratio"`
	DatabaseTransactions        int64                          `json:"database_transactions"`
	DatabaseRollbacks           int64                          `json:"database_rollbacks"`
	Retries                     postgresHarnessSoakRetryCounts `json:"transient_retries"`
	LockSamples                 int64                          `json:"lock_samples"`
	LockSamplesWithWaiters      int64                          `json:"lock_samples_with_waiters"`
	LockWaiterObservations      int64                          `json:"lock_waiter_observations"`
	MaximumDatabaseLockWaiters  int64                          `json:"maximum_database_lock_waiters"`
	LongestLockWaitMilliseconds int64                          `json:"longest_lock_wait_milliseconds"`
}

type postgresHarnessSoakPhaseSample struct {
	name           string
	cacheRegime    string
	startedAt      time.Time
	completedAt    time.Time
	before         postgresHarnessSoakSnapshot
	after          postgresHarnessSoakSnapshot
	batchDurations []time.Duration
}

type postgresHarnessSoakEvidence struct {
	SchemaVersion                    int                                `json:"schema_version"`
	Status                           string                             `json:"status"`
	Failure                          string                             `json:"failure,omitempty"`
	Qualified30Minutes               bool                               `json:"qualified_30_minutes"`
	StartedAt                        time.Time                          `json:"started_at"`
	CompletedAt                      time.Time                          `json:"completed_at"`
	ConfiguredDuration               string                             `json:"configured_duration"`
	ActualDurationMilliseconds       int64                              `json:"actual_duration_milliseconds"`
	Workers                          int                                `json:"workers"`
	BatchSize                        int                                `json:"batch_size"`
	CommitInterval                   string                             `json:"commit_interval"`
	SampleInterval                   string                             `json:"sample_interval"`
	LockSampleInterval               string                             `json:"lock_sample_interval"`
	Transitions                      int64                              `json:"transitions"`
	BatchCommits                     int64                              `json:"batch_commits"`
	TransitionsPerSecond             float64                            `json:"transitions_per_second"`
	BatchP50Milliseconds             float64                            `json:"batch_p50_milliseconds"`
	BatchP95Milliseconds             float64                            `json:"batch_p95_milliseconds"`
	BatchP99Milliseconds             float64                            `json:"batch_p99_milliseconds"`
	ObservedStatements               int64                              `json:"observed_sql_statements"`
	WorkloadStatements               int64                              `json:"workload_sql_statements"`
	StatementsPerBatch               float64                            `json:"statements_per_batch"`
	SchemaBytesPerTransition         float64                            `json:"schema_bytes_per_transition"`
	WALBytesPerTransition            float64                            `json:"wal_bytes_per_transition"`
	HeapGrowthBytes                  int64                              `json:"heap_growth_bytes"`
	GoroutineGrowth                  int                                `json:"goroutine_growth"`
	LastToFirstSchemaGrowthRateRatio float64                            `json:"last_to_first_schema_growth_rate_ratio"`
	LastToFirstWALGrowthRateRatio    float64                            `json:"last_to_first_wal_growth_rate_ratio"`
	DatabaseBufferHitRatio           *float64                           `json:"database_buffer_hit_ratio"`
	SchemaBufferHitRatio             *float64                           `json:"schema_buffer_hit_ratio"`
	DatabaseRollbacks                int64                              `json:"database_rollbacks"`
	DatabaseDeadlocks                int64                              `json:"database_deadlocks"`
	TransientRetries                 postgresHarnessSoakRetryCounts     `json:"transient_retries"`
	LockSamples                      int64                              `json:"lock_samples"`
	LockSamplesWithWaiters           int64                              `json:"lock_samples_with_waiters"`
	LockWaiterObservations           int64                              `json:"lock_waiter_observations"`
	LongestLockWaitMilliseconds      int64                              `json:"longest_lock_wait_milliseconds"`
	MaximumDatabaseLockWaiters       int64                              `json:"maximum_database_lock_waiters"`
	CheckpointsTimed                 int64                              `json:"checkpoints_timed"`
	CheckpointsRequested             int64                              `json:"checkpoints_requested"`
	CheckpointWriteMilliseconds      float64                            `json:"checkpoint_write_milliseconds"`
	CheckpointSyncMilliseconds       float64                            `json:"checkpoint_sync_milliseconds"`
	WALBuffersFull                   int64                              `json:"wal_buffers_full"`
	MaximumDatabaseOpenConnections   int                                `json:"maximum_database_open_connections"`
	MaximumDatabaseInUseConnections  int                                `json:"maximum_database_in_use_connections"`
	DatabasePoolWaitCount            int64                              `json:"database_pool_wait_count"`
	DatabasePoolWaitMilliseconds     int64                              `json:"database_pool_wait_milliseconds"`
	CacheMeasurementScope            string                             `json:"cache_measurement_scope"`
	Phases                           []postgresHarnessSoakPhaseEvidence `json:"phases"`
	Snapshots                        []postgresHarnessSoakSnapshot      `json:"snapshots"`
}

type postgresHarnessSoakRunner struct {
	fixture      *postgresHarnessFixture
	observer     *postgresHarnessSoakDatabaseObserver
	retries      *postgresHarnessSoakRetryObserver
	locks        *postgresHarnessLockSampler
	config       postgresHarnessSoakConfig
	runs         []postgresHarnessSoakRun
	workers      []*postgresHarnessSoakWorker
	startedAt    time.Time
	startedClock time.Time
	startWALLSN  string
	transitions  atomic.Int64
	batchCommits atomic.Int64
}

// postgresHarnessSoakDatabaseObserver owns a small untraced pool to the same
// local PostgreSQL service. Separating telemetry from the workload pool keeps
// lock/statistics queries out of the production statement-count assertion.
type postgresHarnessSoakDatabaseObserver struct {
	database *sql.DB
	schema   string
}

func newPostgresHarnessSoakDatabaseObserver(t testing.TB, fixture *postgresHarnessFixture) *postgresHarnessSoakDatabaseObserver {
	t.Helper()
	if fixture == nil || fixture.postgresql == nil {
		t.Fatal("PostgreSQL Harness soak fixture is unavailable")
	}
	configuration, err := pgx.ParseConfig(fixture.postgresql.DSN())
	if err != nil {
		t.Fatalf("parse PostgreSQL Harness soak observer DSN: %v", err)
	}
	configuration.RuntimeParams["application_name"] = "domainry-harness-soak-observer"
	database := stdlib.OpenDB(*configuration)
	database.SetMaxOpenConns(4)
	database.SetMaxIdleConns(4)
	database.SetConnMaxLifetime(5 * time.Minute)
	t.Cleanup(func() {
		if closeErr := database.Close(); closeErr != nil {
			t.Errorf("close PostgreSQL Harness soak observer: %v", closeErr)
		}
	})
	if err = database.PingContext(t.Context()); err != nil {
		t.Fatalf("connect PostgreSQL Harness soak observer: %v", err)
	}
	return &postgresHarnessSoakDatabaseObserver{database: database, schema: fixture.postgresql.Schema()}
}

type postgresHarnessSoakRetryObserver struct {
	profile       ormdriver.Profile
	total         atomic.Int64
	serialization atomic.Int64
	deadlock      atomic.Int64
	unavailable   atomic.Int64
	timeout       atomic.Int64
	unknown       atomic.Int64
}

func (observer *postgresHarnessSoakRetryObserver) ObserveHarnessCommitRetry(event harnessCommitRetryEvent) {
	if observer == nil {
		return
	}
	observer.total.Add(1)
	kind := ormdriver.ErrorUnknown
	if observer.profile != nil {
		kind = observer.profile.ClassifyError(event.Err)
	}
	switch kind {
	case ormdriver.ErrorSerialization:
		observer.serialization.Add(1)
	case ormdriver.ErrorDeadlock:
		observer.deadlock.Add(1)
	case ormdriver.ErrorUnavailable:
		observer.unavailable.Add(1)
	case ormdriver.ErrorTimeout:
		observer.timeout.Add(1)
	default:
		observer.unknown.Add(1)
	}
}

func (observer *postgresHarnessSoakRetryObserver) Snapshot() postgresHarnessSoakRetryCounts {
	if observer == nil {
		return postgresHarnessSoakRetryCounts{}
	}
	return postgresHarnessSoakRetryCounts{
		Total: observer.total.Load(), Serialization: observer.serialization.Load(), Deadlock: observer.deadlock.Load(),
		Unavailable: observer.unavailable.Load(), Timeout: observer.timeout.Load(), Unknown: observer.unknown.Load(),
	}
}

type postgresHarnessLockSampler struct {
	database           *sql.DB
	schema             string
	interval           time.Duration
	samples            atomic.Int64
	samplesWithWaiters atomic.Int64
	waiterObservations atomic.Int64
	maximumWaiters     atomic.Int64
	longestWaitMillis  atomic.Int64
}

func (sampler *postgresHarnessLockSampler) Run(ctx context.Context) error {
	if sampler == nil || sampler.database == nil || sampler.schema == "" || sampler.interval <= 0 {
		return errors.New("PostgreSQL Harness lock sampler is invalid")
	}
	ticker := time.NewTicker(sampler.interval)
	defer ticker.Stop()
	for {
		if err := sampler.Sample(ctx); err != nil {
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return nil
			}
			return err
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}

func (sampler *postgresHarnessLockSampler) Sample(ctx context.Context) error {
	var waiters int64
	var longestWaitMilliseconds float64
	if err := sampler.database.QueryRowContext(ctx, `SELECT
		COUNT(*)::bigint,
		COALESCE(MAX(EXTRACT(EPOCH FROM (clock_timestamp() - a.query_start)) * 1000), 0)::double precision
	FROM pg_stat_activity a
	WHERE a.datname = current_database()
		AND a.wait_event_type = 'Lock'
		AND strpos(a.query, $1) > 0`, sampler.schema).Scan(&waiters, &longestWaitMilliseconds); err != nil {
		return fmt.Errorf("sample PostgreSQL Harness lock waits: %w", err)
	}
	sampler.samples.Add(1)
	if waiters > 0 {
		sampler.samplesWithWaiters.Add(1)
		sampler.waiterObservations.Add(waiters)
		atomicMaximum(&sampler.maximumWaiters, waiters)
		atomicMaximum(&sampler.longestWaitMillis, int64(longestWaitMilliseconds))
	}
	return nil
}

func atomicMaximum(target *atomic.Int64, value int64) {
	for current := target.Load(); value > current; current = target.Load() {
		if target.CompareAndSwap(current, value) {
			return
		}
	}
}

type postgresHarnessContentionInjector struct {
	database      *sql.DB
	statement     string
	batchSize     int
	holdDuration  time.Duration
	pauseDuration time.Duration
}

func (injector *postgresHarnessContentionInjector) Run(ctx context.Context, ready chan<- struct{}, stop <-chan struct{}) error {
	if injector == nil || injector.database == nil || injector.statement == "" || injector.batchSize < 1 || injector.holdDuration <= 0 || injector.pauseDuration <= 0 || ready == nil || stop == nil {
		return errors.New("PostgreSQL Harness contention injector is invalid")
	}
	announced := false
	for {
		if err := injector.holdBatch(ctx, func() {
			if !announced {
				close(ready)
				announced = true
			}
		}); err != nil {
			if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return nil
			}
			return err
		}
		select {
		case <-stop:
			return nil
		default:
		}
		timer := time.NewTimer(injector.pauseDuration)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil
		case <-stop:
			if !timer.Stop() {
				<-timer.C
			}
			return nil
		case <-timer.C:
		}
	}
}

func (injector *postgresHarnessContentionInjector) holdBatch(ctx context.Context, locked func()) (returnErr error) {
	tx, err := injector.database.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin PostgreSQL Harness contention transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback PostgreSQL Harness contention transaction: %w", rollbackErr))
		}
	}()
	rows, err := tx.QueryContext(ctx, injector.statement, injector.batchSize)
	if err != nil {
		return fmt.Errorf("lock PostgreSQL Harness contention batch: %w", err)
	}
	lockedRows := 0
	for rows.Next() {
		var runID string
		if err = rows.Scan(&runID); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("scan PostgreSQL Harness contention row: %w", err))
			break
		}
		lockedRows++
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		returnErr = errors.Join(returnErr, fmt.Errorf("iterate PostgreSQL Harness contention rows: %w", rowsErr))
	}
	if closeErr := rows.Close(); closeErr != nil {
		returnErr = errors.Join(returnErr, fmt.Errorf("close PostgreSQL Harness contention rows: %w", closeErr))
	}
	if returnErr != nil {
		return returnErr
	}
	if lockedRows != injector.batchSize {
		return fmt.Errorf("lock PostgreSQL Harness contention batch returned %d rows, want %d", lockedRows, injector.batchSize)
	}
	locked()
	timer := time.NewTimer(injector.holdDuration)
	select {
	case <-ctx.Done():
		if !timer.Stop() {
			<-timer.C
		}
		return fmt.Errorf("hold PostgreSQL Harness contention batch: %w", ctx.Err())
	case <-timer.C:
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit PostgreSQL Harness contention transaction: %w", err)
	}
	return nil
}

func TestHarnessCommitStorePostgreSQLSoak(t *testing.T) {
	config := postgresHarnessSoakConfigFromEnvironment(t)
	fixture := newPostgresHarnessFixture(t)
	observer := newPostgresHarnessSoakDatabaseObserver(t, fixture)
	retries := &postgresHarnessSoakRetryObserver{profile: fixture.store.Profile()}
	fixture.commits.retryObserver = retries
	runner := &postgresHarnessSoakRunner{fixture: fixture, observer: observer, retries: retries, config: config}
	if err := runner.Prepare(t.Context()); err != nil {
		now := time.Now().UTC()
		evidence := postgresHarnessSoakEvidence{
			SchemaVersion: 2, Status: "failed", Failure: err.Error(), StartedAt: now, CompletedAt: now,
			ConfiguredDuration: config.Duration.String(), Workers: config.Workers, BatchSize: config.BatchSize,
			CommitInterval: config.Interval.String(), SampleInterval: config.SampleInterval.String(), LockSampleInterval: config.LockInterval.String(),
		}
		t.Fatalf("%v", errors.Join(fmt.Errorf("prepare PostgreSQL Harness soak: %w", err), emitPostgresHarnessSoakEvidence(t, evidence, config.EvidencePath)))
	}
	evidence, err := runner.Run(t.Context())
	if emitErr := emitPostgresHarnessSoakEvidence(t, evidence, config.EvidencePath); emitErr != nil {
		t.Fatalf("%v", errors.Join(err, emitErr))
	}
	if err != nil {
		t.Fatalf("run PostgreSQL Harness soak: %v", err)
	}
}

func emitPostgresHarnessSoakEvidence(t testing.TB, evidence postgresHarnessSoakEvidence, path string) error {
	t.Helper()
	raw, encodeErr := json.MarshalIndent(evidence, "", "  ")
	if encodeErr != nil {
		return fmt.Errorf("encode PostgreSQL Harness soak evidence: %w", encodeErr)
	}
	t.Logf("PostgreSQL Harness soak evidence:\n%s", raw)
	if path != "" {
		if writeErr := os.WriteFile(path, append(raw, '\n'), 0o600); writeErr != nil {
			return fmt.Errorf("write PostgreSQL Harness soak evidence %q: %w", path, writeErr)
		}
	}
	return nil
}

func postgresHarnessSoakConfigFromEnvironment(t testing.TB) postgresHarnessSoakConfig {
	t.Helper()
	return postgresHarnessSoakConfig{
		Duration:       postgresHarnessSoakDuration(t, postgresHarnessSoakDurationEnvironment, postgresHarnessQualifiedDuration, time.Second, 24*time.Hour),
		Workers:        postgresHarnessSoakInteger(t, postgresHarnessSoakWorkersEnvironment, 8, 1, 32),
		BatchSize:      postgresHarnessSoakInteger(t, postgresHarnessSoakBatchSizeEnvironment, 16, 1, 64),
		Interval:       postgresHarnessSoakDuration(t, postgresHarnessSoakIntervalEnvironment, time.Second, time.Millisecond, time.Minute),
		SampleInterval: postgresHarnessSoakDuration(t, postgresHarnessSoakSampleIntervalEnvironment, time.Minute, 100*time.Millisecond, 10*time.Minute),
		LockInterval:   postgresHarnessSoakDuration(t, postgresHarnessSoakLockIntervalEnvironment, 25*time.Millisecond, time.Millisecond, time.Second),
		EvidencePath:   postgresHarnessSoakEvidencePath(t),
	}
}

func postgresHarnessSoakEvidencePath(t testing.TB) string {
	t.Helper()
	path := strings.TrimSpace(os.Getenv(postgresHarnessSoakEvidenceEnvironment))
	if path == "" {
		return ""
	}
	if !filepath.IsAbs(path) {
		t.Fatalf("%s must be an absolute path because go test runs from the package directory", postgresHarnessSoakEvidenceEnvironment)
	}
	directory := filepath.Dir(path)
	info, err := os.Stat(directory)
	if err != nil {
		t.Fatalf("inspect %s parent directory %q: %v", postgresHarnessSoakEvidenceEnvironment, directory, err)
	}
	if !info.IsDir() {
		t.Fatalf("%s parent %q is not a directory", postgresHarnessSoakEvidenceEnvironment, directory)
	}
	return path
}

func postgresHarnessSoakDuration(t testing.TB, key string, fallback, minimum, maximum time.Duration) time.Duration {
	t.Helper()
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value < minimum || value > maximum {
		t.Fatalf("%s must be a duration between %s and %s", key, minimum, maximum)
	}
	return value
}

func postgresHarnessSoakInteger(t testing.TB, key string, fallback, minimum, maximum int) int {
	t.Helper()
	raw := os.Getenv(key)
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum || value > maximum {
		t.Fatalf("%s must be an integer between %d and %d", key, minimum, maximum)
	}
	return value
}

func (runner *postgresHarnessSoakRunner) Prepare(ctx context.Context) error {
	if runner == nil || runner.fixture == nil || runner.fixture.store == nil || runner.fixture.commits == nil || runner.observer == nil || runner.observer.database == nil || runner.retries == nil || runner.config.Workers < 1 || runner.config.BatchSize < 1 || runner.config.LockInterval <= 0 {
		return errors.New("PostgreSQL Harness soak runner is invalid")
	}
	totalRuns := runner.config.Workers * runner.config.BatchSize
	runner.runs = make([]postgresHarnessSoakRun, totalRuns)
	insert := query.NewInsertBuilder(runner.fixture.store.Renderer(), agentRunTable).Columns(
		"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "status", "lease_owner", "fencing_token", "harness_envelope_json", "harness_release_digest",
		"kernel_revision", "kernel_state_json", "kernel_commit_digest", "kernel_lease_owner", "kernel_fencing_token", "payload_json", "created_at", "updated_at",
	)
	startRequests := make([]harness.CommitRequest, totalRuns)
	startedStates := make([]harness.State, totalRuns)
	for index := range runner.runs {
		runID := harness.RunID(fmt.Sprintf("postgres-soak-run-%06d", index))
		scope := fmt.Sprintf("postgres-soak-scope-%06d", index)
		fence := harness.LeaseFence{Owner: fmt.Sprintf("postgres-soak-worker-%03d", index/runner.config.BatchSize), Token: 1}
		state, err := harness.NewState(runID)
		if err != nil {
			return fmt.Errorf("create PostgreSQL soak Run %d: %w", index, err)
		}
		raw, err := json.Marshal(state)
		if err != nil {
			return fmt.Errorf("encode PostgreSQL soak Run %d: %w", index, err)
		}
		insert.Values(
			agentRunKindConversation, scope, scope, string(runID), string(runID), "running", fence.Owner, fence.Token, []byte(`{}`),
			string(harness.DevelopmentReleaseDigest()), int64(0), raw, string(harness.NewDigest(raw)), fence.Owner, fence.Token, []byte(`{}`), int64(1), int64(1),
		)
		started, err := runner.fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 1})
		if err != nil {
			return fmt.Errorf("start PostgreSQL soak Run %d: %w", index, err)
		}
		runner.runs[index] = postgresHarnessSoakRun{scope: scope, fence: fence, state: state}
		startRequests[index] = harnessCommitTestRequest(scope, fence, started)
		startedStates[index] = started.Transition.After
	}
	statement, arguments, err := insert.Build()
	if err != nil {
		return fmt.Errorf("compile PostgreSQL soak Run batch: %w", err)
	}
	result, err := runner.fixture.postgresql.Database().ExecContext(ctx, statement, arguments...)
	if err != nil {
		return fmt.Errorf("insert PostgreSQL soak Run batch: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read PostgreSQL soak Run batch result: %w", err)
	}
	if affected != int64(totalRuns) {
		return fmt.Errorf("insert PostgreSQL soak Run batch affected %d rows, want %d", affected, totalRuns)
	}
	receipts, err := runner.fixture.commits.CommitDecisionBatch(ctx, startRequests)
	if err != nil {
		return fmt.Errorf("start PostgreSQL soak Run batch: %w", err)
	}
	if len(receipts) != totalRuns {
		return fmt.Errorf("start PostgreSQL soak Run batch returned %d receipts, want %d", len(receipts), totalRuns)
	}
	for index := range runner.runs {
		if !receipts[index].Valid() || receipts[index].Duplicate {
			return fmt.Errorf("start PostgreSQL soak Run %d returned invalid receipt", index)
		}
		runner.runs[index].state = startedStates[index]
	}
	runner.workers = make([]*postgresHarnessSoakWorker, runner.config.Workers)
	for workerIndex := range runner.workers {
		start := workerIndex * runner.config.BatchSize
		workerRuns := make([]*postgresHarnessSoakRun, runner.config.BatchSize)
		for runIndex := range workerRuns {
			workerRuns[runIndex] = &runner.runs[start+runIndex]
		}
		runner.workers[workerIndex] = &postgresHarnessSoakWorker{id: workerIndex, runner: runner, runs: workerRuns}
	}
	runner.locks = &postgresHarnessLockSampler{
		database: runner.observer.database,
		schema:   runner.observer.schema,
		interval: runner.config.LockInterval,
	}
	return nil
}

func (worker *postgresHarnessSoakWorker) Run(scheduleCtx, commitCtx context.Context) postgresHarnessSoakWorkerResult {
	result := postgresHarnessSoakWorkerResult{batchDurations: make([]time.Duration, 0, int(worker.runner.config.Duration/worker.runner.config.Interval)+1)}
	ticker := time.NewTicker(worker.runner.config.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-scheduleCtx.Done():
			return result
		default:
		}
		startedAt := time.Now()
		if err := worker.Commit(commitCtx); err != nil {
			if commitCtx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
				return result
			}
			result.err = fmt.Errorf("PostgreSQL soak worker %d: %w", worker.id, err)
			return result
		}
		result.batchDurations = append(result.batchDurations, time.Since(startedAt))
		select {
		case <-scheduleCtx.Done():
			return result
		case <-ticker.C:
		}
	}
}

func (worker *postgresHarnessSoakWorker) Commit(ctx context.Context) error {
	requests := make([]harness.CommitRequest, len(worker.runs))
	nextStates := make([]harness.State, len(worker.runs))
	for index, run := range worker.runs {
		sequence := run.state.Sequence() + 1
		occurredAt := max(time.Now().UnixMilli(), run.state.UpdatedAtUnixMilli())
		var (
			decision harness.Decision
			err      error
		)
		if run.state.Wait() == harness.WaitStateNone {
			decision, err = worker.runner.fixture.kernel.Advance(run.state, harness.WaitSignal{Sequence: sequence, OccurredAt: occurredAt, Reason: harness.WaitStateInteraction})
		} else {
			decision, err = worker.runner.fixture.kernel.Advance(run.state, harness.ResumeSignal{Sequence: sequence, OccurredAt: occurredAt, Reason: harness.WaitStateInteraction})
		}
		if err != nil {
			return fmt.Errorf("advance soak Run %q: %w", run.state.RunID(), err)
		}
		requests[index] = harnessCommitTestRequest(run.scope, run.fence, decision)
		nextStates[index] = decision.Transition.After
	}
	receipts, err := worker.runner.fixture.commits.CommitDecisionBatch(ctx, requests)
	if err != nil {
		return fmt.Errorf("commit %d soak transitions: %w", len(requests), err)
	}
	if len(receipts) != len(requests) {
		return fmt.Errorf("commit %d soak transitions returned %d receipts", len(requests), len(receipts))
	}
	for index := range worker.runs {
		if !receipts[index].Valid() || receipts[index].Duplicate {
			return fmt.Errorf("commit soak Run %q returned invalid receipt", worker.runs[index].state.RunID())
		}
		worker.runs[index].state = nextStates[index]
	}
	worker.runner.transitions.Add(int64(len(requests)))
	worker.runner.batchCommits.Add(1)
	return nil
}

func (runner *postgresHarnessSoakRunner) CommitWorkersOnce(ctx context.Context) ([]time.Duration, error) {
	if runner == nil || len(runner.workers) == 0 {
		return nil, errors.New("PostgreSQL Harness soak workers are unavailable")
	}
	type result struct {
		workerID int
		duration time.Duration
		err      error
	}
	results := make(chan result, len(runner.workers))
	for _, worker := range runner.workers {
		go func(worker *postgresHarnessSoakWorker) {
			startedAt := time.Now()
			err := worker.Commit(ctx)
			results <- result{workerID: worker.id, duration: time.Since(startedAt), err: err}
		}(worker)
	}
	durations := make([]time.Duration, 0, len(runner.workers))
	failures := make([]error, 0)
	for range runner.workers {
		value := <-results
		if value.err != nil {
			failures = append(failures, fmt.Errorf("PostgreSQL soak phase worker %d: %w", value.workerID, value.err))
			continue
		}
		durations = append(durations, value.duration)
	}
	return durations, errors.Join(failures...)
}

func (runner *postgresHarnessSoakRunner) RunSingleBatchPhase(ctx context.Context, name, cacheRegime string, before postgresHarnessSoakSnapshot) (postgresHarnessSoakPhaseSample, error) {
	startedAt := time.Now()
	durations, runErr := runner.CommitWorkersOnce(ctx)
	after, snapshotErr := runner.Snapshot(ctx, false)
	phase := postgresHarnessSoakPhaseSample{
		name: name, cacheRegime: cacheRegime, startedAt: startedAt, completedAt: time.Now(),
		before: before, after: after, batchDurations: durations,
	}
	if snapshotErr != nil {
		snapshotErr = fmt.Errorf("capture %s PostgreSQL soak snapshot: %w", name, snapshotErr)
	}
	return phase, errors.Join(runErr, snapshotErr)
}

func buildPostgresHarnessSoakPhaseEvidence(sample postgresHarnessSoakPhaseSample) postgresHarnessSoakPhaseEvidence {
	durations := append([]time.Duration(nil), sample.batchDurations...)
	sort.Slice(durations, func(left, right int) bool { return durations[left] < durations[right] })
	evidence := postgresHarnessSoakPhaseEvidence{
		Name: sample.name, CacheRegime: sample.cacheRegime, PhysicalCacheEvicted: false,
		DurationMilliseconds:        sample.completedAt.Sub(sample.startedAt).Milliseconds(),
		Transitions:                 sample.after.Transitions - sample.before.Transitions,
		BatchCommits:                sample.after.BatchCommits - sample.before.BatchCommits,
		SchemaBlocksRead:            sample.after.SchemaBlocksRead - sample.before.SchemaBlocksRead,
		SchemaBlocksHit:             sample.after.SchemaBlocksHit - sample.before.SchemaBlocksHit,
		DatabaseTransactions:        sample.after.DatabaseTransactions - sample.before.DatabaseTransactions,
		DatabaseRollbacks:           sample.after.DatabaseRollbacks - sample.before.DatabaseRollbacks,
		Retries:                     sample.after.Retries.subtract(sample.before.Retries),
		LockSamples:                 sample.after.LockSamples - sample.before.LockSamples,
		LockSamplesWithWaiters:      sample.after.LockSamplesWithWaiters - sample.before.LockSamplesWithWaiters,
		LockWaiterObservations:      sample.after.LockWaiterObservations - sample.before.LockWaiterObservations,
		MaximumDatabaseLockWaiters:  sample.after.DatabaseLockWaiters,
		LongestLockWaitMilliseconds: sample.after.LongestLockWaitMillis,
	}
	evidence.SchemaBufferHitRatio = postgresHarnessBufferHitRatio(evidence.SchemaBlocksRead, evidence.SchemaBlocksHit)
	if len(durations) > 0 {
		evidence.BatchP50Milliseconds = float64(percentileDuration(durations, 0.50).Microseconds()) / 1000
		evidence.BatchP95Milliseconds = float64(percentileDuration(durations, 0.95).Microseconds()) / 1000
		evidence.BatchP99Milliseconds = float64(percentileDuration(durations, 0.99).Microseconds()) / 1000
	}
	return evidence
}

func postgresHarnessBufferHitRatio(reads, hits int64) *float64 {
	if reads+hits <= 0 {
		return nil
	}
	ratio := float64(hits) / float64(reads+hits)
	return &ratio
}

func (runner *postgresHarnessSoakRunner) RunContinuousWritePhase(parent context.Context, before postgresHarnessSoakSnapshot) (postgresHarnessSoakPhaseSample, []postgresHarnessSoakSnapshot, error) {
	table := runner.fixture.store.Renderer().Table(agentRunTable)
	holdDuration := max(4*runner.config.LockInterval, 50*time.Millisecond)
	injector := &postgresHarnessContentionInjector{
		database:  runner.observer.database,
		statement: "SELECT run_id FROM " + table + " ORDER BY run_id LIMIT $1 FOR UPDATE",
		// Hold one hot row while the production boundary still commits the
		// complete worker batch. Locking multiple rows here would introduce a
		// second lock order and manufacture deadlocks instead of measuring
		// ordinary row-lock contention.
		batchSize:     1,
		holdDuration:  holdDuration,
		pauseDuration: max(2*runner.config.LockInterval, 25*time.Millisecond),
	}
	runContext, cancel := context.WithTimeout(parent, runner.config.Duration)
	defer cancel()
	type backgroundResult struct {
		name string
		err  error
	}
	backgroundResults := make(chan backgroundResult, 2)
	ready := make(chan struct{})
	stopContention := make(chan struct{})
	var stopOnce sync.Once
	stop := func() { stopOnce.Do(func() { close(stopContention) }) }
	defer stop()
	go func() { backgroundResults <- backgroundResult{name: "lock sampler", err: runner.locks.Run(runContext)} }()
	go func() {
		backgroundResults <- backgroundResult{name: "contention injector", err: injector.Run(parent, ready, stopContention)}
	}()
	backgroundCompleted := 0
	select {
	case <-ready:
	case result := <-backgroundResults:
		backgroundCompleted++
		stop()
		cancel()
		if result.err == nil {
			result.err = errors.New("stopped before contention became ready")
		}
		for backgroundCompleted < 2 {
			<-backgroundResults
			backgroundCompleted++
		}
		return postgresHarnessSoakPhaseSample{before: before, after: before}, nil, fmt.Errorf("PostgreSQL Harness %s: %w", result.name, result.err)
	case <-runContext.Done():
		stop()
		for backgroundCompleted < 2 {
			<-backgroundResults
			backgroundCompleted++
		}
		return postgresHarnessSoakPhaseSample{before: before, after: before}, nil, fmt.Errorf("start PostgreSQL Harness continuous contention: %w", runContext.Err())
	}

	startedAt := time.Now()
	workerResults := make(chan postgresHarnessSoakWorkerResult, len(runner.workers))
	for _, worker := range runner.workers {
		go func(worker *postgresHarnessSoakWorker) { workerResults <- worker.Run(runContext, parent) }(worker)
	}
	ticker := time.NewTicker(runner.config.SampleInterval)
	defer ticker.Stop()
	snapshots := make([]postgresHarnessSoakSnapshot, 0, int(runner.config.Duration/runner.config.SampleInterval)+1)
	batchDurations := make([]time.Duration, 0)
	completedWorkers := 0
	var failures []error
	for completedWorkers < len(runner.workers) {
		select {
		case result := <-workerResults:
			completedWorkers++
			batchDurations = append(batchDurations, result.batchDurations...)
			if result.err != nil {
				failures = append(failures, result.err)
				cancel()
			}
		case result := <-backgroundResults:
			backgroundCompleted++
			if result.err != nil {
				failures = append(failures, fmt.Errorf("PostgreSQL Harness %s: %w", result.name, result.err))
				cancel()
			}
		case <-ticker.C:
			snapshot, snapshotErr := runner.Snapshot(parent, false)
			if snapshotErr != nil {
				failures = append(failures, fmt.Errorf("capture continuous PostgreSQL soak snapshot: %w", snapshotErr))
				cancel()
			} else {
				snapshots = append(snapshots, snapshot)
			}
		}
	}
	cancel()
	stop()
	for backgroundCompleted < 2 {
		result := <-backgroundResults
		backgroundCompleted++
		if result.err != nil {
			failures = append(failures, fmt.Errorf("PostgreSQL Harness %s: %w", result.name, result.err))
		}
	}
	finalSnapshot, snapshotErr := runner.Snapshot(parent, true)
	if snapshotErr != nil {
		failures = append(failures, fmt.Errorf("capture final PostgreSQL soak snapshot: %w", snapshotErr))
		finalSnapshot = before
	} else {
		snapshots = append(snapshots, finalSnapshot)
	}
	return postgresHarnessSoakPhaseSample{
		name: "continuous_write", cacheRegime: "hot_working_set_under_sustained_row_lock_contention",
		startedAt: startedAt, completedAt: time.Now(), before: before, after: finalSnapshot, batchDurations: batchDurations,
	}, snapshots, errors.Join(failures...)
}

func (runner *postgresHarnessSoakRunner) Run(parent context.Context) (postgresHarnessSoakEvidence, error) {
	if runner == nil || len(runner.workers) == 0 {
		return postgresHarnessSoakEvidence{}, errors.New("PostgreSQL Harness soak runner is not prepared")
	}
	runner.startedClock = time.Now()
	runner.startedAt = runner.startedClock.UTC()
	if err := runner.observer.database.QueryRowContext(parent, `SELECT pg_current_wal_lsn()::text`).Scan(&runner.startWALLSN); err != nil {
		runErr := fmt.Errorf("read PostgreSQL soak start WAL LSN: %w", err)
		evidence := runner.Evidence(nil, nil, nil)
		evidence.Status, evidence.Failure = "failed", runErr.Error()
		return evidence, runErr
	}
	baseline, err := runner.Snapshot(parent, true)
	if err != nil {
		runErr := fmt.Errorf("capture baseline PostgreSQL soak snapshot: %w", err)
		evidence := runner.Evidence(nil, nil, nil)
		evidence.Status, evidence.Failure = "failed", runErr.Error()
		return evidence, runErr
	}
	runner.fixture.postgresql.ResetStatementCount()
	snapshots := []postgresHarnessSoakSnapshot{baseline}
	phases := make([]postgresHarnessSoakPhaseSample, 0, 3)
	batchDurations := make([]time.Duration, 0)
	cold, coldErr := runner.RunSingleBatchPhase(parent, "cold_database", "fresh_isolated_schema_without_explicit_prewarm", baseline)
	phases = append(phases, cold)
	snapshots = append(snapshots, cold.after)
	batchDurations = append(batchDurations, cold.batchDurations...)
	if coldErr != nil {
		runErr := fmt.Errorf("run cold PostgreSQL database phase: %w", coldErr)
		evidence := runner.Evidence(snapshots, batchDurations, phases)
		evidence.Status, evidence.Failure = "failed", runErr.Error()
		return evidence, runErr
	}
	hot, hotErr := runner.RunSingleBatchPhase(parent, "hot_database", "same_working_set_after_first_pass", cold.after)
	phases = append(phases, hot)
	snapshots = append(snapshots, hot.after)
	batchDurations = append(batchDurations, hot.batchDurations...)
	if hotErr != nil {
		runErr := fmt.Errorf("run hot PostgreSQL database phase: %w", hotErr)
		evidence := runner.Evidence(snapshots, batchDurations, phases)
		evidence.Status, evidence.Failure = "failed", runErr.Error()
		return evidence, runErr
	}
	continuous, continuousSnapshots, runErr := runner.RunContinuousWritePhase(parent, hot.after)
	phases = append(phases, continuous)
	snapshots = append(snapshots, continuousSnapshots...)
	batchDurations = append(batchDurations, continuous.batchDurations...)
	evidence := runner.Evidence(snapshots, batchDurations, phases)
	if runErr != nil {
		evidence.Status = "failed"
		evidence.Failure = runErr.Error()
		return evidence, runErr
	}
	if err = validatePostgresHarnessSoakEvidence(evidence); err != nil {
		evidence.Status = "failed"
		evidence.Failure = err.Error()
		return evidence, err
	}
	evidence.Status = "passed"
	evidence.Qualified30Minutes = time.Duration(evidence.ActualDurationMilliseconds)*time.Millisecond >= postgresHarnessQualifiedDuration
	return evidence, nil
}

func (runner *postgresHarnessSoakRunner) Snapshot(ctx context.Context, collectHeap bool) (postgresHarnessSoakSnapshot, error) {
	if collectHeap {
		runtime.GC()
	}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	snapshot := postgresHarnessSoakSnapshot{
		ElapsedMilliseconds: time.Since(runner.startedClock).Milliseconds(), Transitions: runner.transitions.Load(), BatchCommits: runner.batchCommits.Load(),
		Goroutines: runtime.NumGoroutine(), HeapAllocBytes: memory.HeapAlloc, HeapObjects: memory.HeapObjects,
	}
	statement := `SELECT
		(SELECT COALESCE(SUM(pg_total_relation_size(c.oid)), 0)::bigint
		 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		 WHERE n.nspname = $1 AND c.relkind IN ('r', 'm')),
		(SELECT COUNT(*) FROM ` + runner.fixture.store.Renderer().Table(harnessRunJournalTable) + `),
		pg_wal_lsn_diff(pg_current_wal_lsn(), $2::pg_lsn)::bigint,
		w.wal_records, w.wal_fpi, w.wal_bytes::bigint, w.wal_buffers_full,
		b.checkpoints_timed, b.checkpoints_req, b.checkpoint_write_time, b.checkpoint_sync_time, b.buffers_checkpoint, b.buffers_backend,
		d.xact_commit, d.xact_rollback, d.blks_read, d.blks_hit, d.deadlocks, d.temp_bytes,
		(SELECT COALESCE(SUM(COALESCE(s.heap_blks_read, 0) + COALESCE(s.idx_blks_read, 0) + COALESCE(s.toast_blks_read, 0) + COALESCE(s.tidx_blks_read, 0)), 0)::bigint
		 FROM pg_statio_all_tables s WHERE s.schemaname = $1),
		(SELECT COALESCE(SUM(COALESCE(s.heap_blks_hit, 0) + COALESCE(s.idx_blks_hit, 0) + COALESCE(s.toast_blks_hit, 0) + COALESCE(s.tidx_blks_hit, 0)), 0)::bigint
		 FROM pg_statio_all_tables s WHERE s.schemaname = $1),
		(SELECT COUNT(*) FROM pg_stat_activity a
		 WHERE a.datname = current_database() AND a.wait_event_type = 'Lock' AND strpos(a.query, $1) > 0)
	FROM pg_stat_database d CROSS JOIN pg_stat_bgwriter b CROSS JOIN pg_stat_wal w
	WHERE d.datname = current_database()`
	if err := runner.observer.database.QueryRowContext(ctx, statement, runner.observer.schema, runner.startWALLSN).Scan(
		&snapshot.SchemaBytes, &snapshot.JournalRows, &snapshot.WALBytes,
		&snapshot.WALRecords, &snapshot.WALFullPageImages, &snapshot.WALStatBytes, &snapshot.WALBuffersFull,
		&snapshot.CheckpointsTimed, &snapshot.CheckpointsRequested, &snapshot.CheckpointWriteMillis, &snapshot.CheckpointSyncMillis,
		&snapshot.CheckpointBuffers, &snapshot.BackendBuffers,
		&snapshot.DatabaseTransactions, &snapshot.DatabaseRollbacks, &snapshot.DatabaseBlocksRead, &snapshot.DatabaseBlocksHit,
		&snapshot.DatabaseDeadlocks, &snapshot.DatabaseTemporaryBytes, &snapshot.SchemaBlocksRead, &snapshot.SchemaBlocksHit, &snapshot.DatabaseLockWaiters,
	); err != nil {
		return postgresHarnessSoakSnapshot{}, fmt.Errorf("read batched PostgreSQL soak database snapshot: %w", err)
	}
	database := runner.fixture.postgresql.Database().Stats()
	snapshot.DatabaseOpen, snapshot.DatabaseInUse, snapshot.DatabaseIdle = database.OpenConnections, database.InUse, database.Idle
	snapshot.DatabaseWaitCount, snapshot.DatabaseWaitDuration = database.WaitCount, database.WaitDuration.Milliseconds()
	snapshot.Retries = runner.retries.Snapshot()
	if runner.locks != nil {
		snapshot.LockSamples = runner.locks.samples.Load()
		snapshot.LockSamplesWithWaiters = runner.locks.samplesWithWaiters.Load()
		snapshot.LockWaiterObservations = runner.locks.waiterObservations.Load()
		snapshot.LongestLockWaitMillis = runner.locks.longestWaitMillis.Load()
		snapshot.DatabaseLockWaiters = max(snapshot.DatabaseLockWaiters, runner.locks.maximumWaiters.Load())
	}
	return snapshot, nil
}

func (runner *postgresHarnessSoakRunner) Evidence(snapshots []postgresHarnessSoakSnapshot, batchDurations []time.Duration, phases []postgresHarnessSoakPhaseSample) postgresHarnessSoakEvidence {
	sort.Slice(batchDurations, func(left, right int) bool { return batchDurations[left] < batchDurations[right] })
	completedAt := time.Now().UTC()
	actualDuration := time.Since(runner.startedClock)
	var first, last postgresHarnessSoakSnapshot
	if len(snapshots) > 0 {
		first, last = snapshots[0], snapshots[len(snapshots)-1]
	}
	transitions := runner.transitions.Load()
	evidence := postgresHarnessSoakEvidence{
		SchemaVersion: 2, StartedAt: runner.startedAt, CompletedAt: completedAt,
		ConfiguredDuration: runner.config.Duration.String(), ActualDurationMilliseconds: actualDuration.Milliseconds(), Workers: runner.config.Workers,
		BatchSize: runner.config.BatchSize, CommitInterval: runner.config.Interval.String(), SampleInterval: runner.config.SampleInterval.String(), LockSampleInterval: runner.config.LockInterval.String(), Transitions: transitions, BatchCommits: runner.batchCommits.Load(),
		ObservedStatements: runner.fixture.postgresql.StatementCount(),
		HeapGrowthBytes:    int64(last.HeapAllocBytes) - int64(first.HeapAllocBytes), GoroutineGrowth: last.Goroutines - first.Goroutines,
		DatabaseRollbacks: last.DatabaseRollbacks - first.DatabaseRollbacks, DatabaseDeadlocks: last.DatabaseDeadlocks - first.DatabaseDeadlocks,
		TransientRetries: last.Retries.subtract(first.Retries),
		LockSamples:      last.LockSamples - first.LockSamples, LockSamplesWithWaiters: last.LockSamplesWithWaiters - first.LockSamplesWithWaiters,
		LockWaiterObservations: last.LockWaiterObservations - first.LockWaiterObservations, LongestLockWaitMilliseconds: last.LongestLockWaitMillis,
		CheckpointsTimed: last.CheckpointsTimed - first.CheckpointsTimed, CheckpointsRequested: last.CheckpointsRequested - first.CheckpointsRequested,
		CheckpointWriteMilliseconds: last.CheckpointWriteMillis - first.CheckpointWriteMillis,
		CheckpointSyncMilliseconds:  last.CheckpointSyncMillis - first.CheckpointSyncMillis, WALBuffersFull: last.WALBuffersFull - first.WALBuffersFull,
		CacheMeasurementScope: "isolated_schema_pg_statio_all_tables", Snapshots: snapshots,
	}
	if actualDuration > 0 {
		evidence.TransitionsPerSecond = float64(transitions) / actualDuration.Seconds()
	}
	for _, phase := range phases {
		evidence.Phases = append(evidence.Phases, buildPostgresHarnessSoakPhaseEvidence(phase))
	}
	for _, snapshot := range snapshots {
		evidence.MaximumDatabaseLockWaiters = max(evidence.MaximumDatabaseLockWaiters, snapshot.DatabaseLockWaiters)
		evidence.MaximumDatabaseOpenConnections = max(evidence.MaximumDatabaseOpenConnections, snapshot.DatabaseOpen)
		evidence.MaximumDatabaseInUseConnections = max(evidence.MaximumDatabaseInUseConnections, snapshot.DatabaseInUse)
	}
	evidence.DatabasePoolWaitCount = last.DatabaseWaitCount - first.DatabaseWaitCount
	evidence.DatabasePoolWaitMilliseconds = last.DatabaseWaitDuration - first.DatabaseWaitDuration
	blockReads := last.DatabaseBlocksRead - first.DatabaseBlocksRead
	blockHits := last.DatabaseBlocksHit - first.DatabaseBlocksHit
	evidence.DatabaseBufferHitRatio = postgresHarnessBufferHitRatio(blockReads, blockHits)
	schemaBlockReads := last.SchemaBlocksRead - first.SchemaBlocksRead
	schemaBlockHits := last.SchemaBlocksHit - first.SchemaBlocksHit
	evidence.SchemaBufferHitRatio = postgresHarnessBufferHitRatio(schemaBlockReads, schemaBlockHits)
	if len(batchDurations) > 0 {
		evidence.BatchP50Milliseconds = float64(percentileDuration(batchDurations, 0.50).Microseconds()) / 1000
		evidence.BatchP95Milliseconds = float64(percentileDuration(batchDurations, 0.95).Microseconds()) / 1000
		evidence.BatchP99Milliseconds = float64(percentileDuration(batchDurations, 0.99).Microseconds()) / 1000
	}
	if transitions > 0 {
		evidence.SchemaBytesPerTransition = float64(last.SchemaBytes-first.SchemaBytes) / float64(transitions)
		evidence.WALBytesPerTransition = float64(last.WALBytes-first.WALBytes) / float64(transitions)
	}
	evidence.WorkloadStatements = evidence.ObservedStatements
	if evidence.BatchCommits > 0 {
		evidence.StatementsPerBatch = float64(evidence.WorkloadStatements) / float64(evidence.BatchCommits)
	}
	if len(snapshots) >= 3 {
		evidence.LastToFirstSchemaGrowthRateRatio = postgresHarnessGrowthRateRatio(snapshots, func(value postgresHarnessSoakSnapshot) int64 { return value.SchemaBytes })
		evidence.LastToFirstWALGrowthRateRatio = postgresHarnessGrowthRateRatio(snapshots, func(value postgresHarnessSoakSnapshot) int64 { return value.WALBytes })
	}
	return evidence
}

func postgresHarnessGrowthRateRatio(snapshots []postgresHarnessSoakSnapshot, value func(postgresHarnessSoakSnapshot) int64) float64 {
	rates := make([]float64, 0, len(snapshots)-1)
	for index := 1; index < len(snapshots); index++ {
		transitions := snapshots[index].Transitions - snapshots[index-1].Transitions
		if transitions <= 0 {
			continue
		}
		rates = append(rates, float64(value(snapshots[index])-value(snapshots[index-1]))/float64(transitions))
	}
	if len(rates) < 2 {
		return 0
	}
	window := min(5, len(rates)/2)
	firstRate := postgresHarnessMedianRate(rates[:window])
	lastRate := postgresHarnessMedianRate(rates[len(rates)-window:])
	if firstRate <= 0 {
		return 0
	}
	return lastRate / firstRate
}

func postgresHarnessMedianRate(values []float64) float64 {
	ordered := append([]float64(nil), values...)
	sort.Float64s(ordered)
	middle := len(ordered) / 2
	if len(ordered)%2 == 0 {
		return (ordered[middle-1] + ordered[middle]) / 2
	}
	return ordered[middle]
}

func validatePostgresHarnessSoakEvidence(evidence postgresHarnessSoakEvidence) error {
	if len(evidence.Snapshots) < 2 || evidence.Transitions == 0 || evidence.BatchCommits == 0 {
		return errors.New("PostgreSQL Harness soak produced no durable workload evidence")
	}
	first, last := evidence.Snapshots[0], evidence.Snapshots[len(evidence.Snapshots)-1]
	var failures []error
	if last.Goroutines > first.Goroutines+4 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak goroutines grew from %d to %d", first.Goroutines, last.Goroutines))
	}
	if last.HeapAllocBytes > first.HeapAllocBytes+64<<20 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak heap grew from %d to %d bytes", first.HeapAllocBytes, last.HeapAllocBytes))
	}
	if last.DatabaseInUse > 1 || last.DatabaseOpen > 8 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak left pool open=%d in_use=%d", last.DatabaseOpen, last.DatabaseInUse))
	}
	if last.JournalRows-first.JournalRows != evidence.Transitions {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak Journal growth=%d transitions=%d", last.JournalRows-first.JournalRows, evidence.Transitions))
	}
	if evidence.DatabaseDeadlocks != 0 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak observed %d database deadlocks", evidence.DatabaseDeadlocks))
	}
	if evidence.TransientRetries.Deadlock != 0 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak retried %d deadlocked transactions", evidence.TransientRetries.Deadlock))
	}
	if evidence.LockSamples == 0 || evidence.LockSamplesWithWaiters == 0 || evidence.LockWaiterObservations == 0 || evidence.MaximumDatabaseLockWaiters == 0 || evidence.LongestLockWaitMilliseconds == 0 {
		failures = append(failures, fmt.Errorf(
			"PostgreSQL Harness soak lock sampling was ineffective: samples=%d waiting_samples=%d waiter_observations=%d max_waiters=%d longest_wait_ms=%d",
			evidence.LockSamples, evidence.LockSamplesWithWaiters, evidence.LockWaiterObservations, evidence.MaximumDatabaseLockWaiters, evidence.LongestLockWaitMilliseconds,
		))
	}
	if evidence.StatementsPerBatch != 5 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak used %.2f statements/batch, want 5", evidence.StatementsPerBatch))
	}
	if len(evidence.Phases) != 3 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness soak recorded %d workload phases, want 3", len(evidence.Phases)))
	} else {
		expectedNames := []string{"cold_database", "hot_database", "continuous_write"}
		for index, phase := range evidence.Phases {
			if phase.Name != expectedNames[index] || phase.CacheRegime == "" || phase.PhysicalCacheEvicted {
				failures = append(failures, fmt.Errorf("PostgreSQL Harness soak phase %d is invalid: name=%q cache_regime=%q physical_cache_evicted=%t", index, phase.Name, phase.CacheRegime, phase.PhysicalCacheEvicted))
			}
			if phase.Transitions == 0 || phase.BatchCommits == 0 {
				failures = append(failures, fmt.Errorf("PostgreSQL Harness soak phase %q produced transitions=%d batches=%d", phase.Name, phase.Transitions, phase.BatchCommits))
			}
		}
		for _, index := range []int{0, 1} {
			phase := evidence.Phases[index]
			if phase.BatchCommits != int64(evidence.Workers) || phase.Transitions != int64(evidence.Workers*evidence.BatchSize) {
				failures = append(failures, fmt.Errorf("PostgreSQL Harness soak phase %q batches=%d transitions=%d want batches=%d transitions=%d", phase.Name, phase.BatchCommits, phase.Transitions, evidence.Workers, evidence.Workers*evidence.BatchSize))
			}
		}
	}
	if evidence.LastToFirstSchemaGrowthRateRatio > 2.0 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness schema bytes/transition accelerated %.2fx", evidence.LastToFirstSchemaGrowthRateRatio))
	}
	if evidence.LastToFirstWALGrowthRateRatio > 2.0 {
		failures = append(failures, fmt.Errorf("PostgreSQL Harness WAL bytes/transition accelerated %.2fx", evidence.LastToFirstWALGrowthRateRatio))
	}
	return errors.Join(failures...)
}
