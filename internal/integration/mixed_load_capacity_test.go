//go:build capacity

package integration_test

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/artifactkernel"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/migrationhost"
	agentpostgres "github.com/domainry/domainry-agent/internal/infrastructure/persistence/postgres"
	"github.com/domainry/domainry-agent/internal/testsupport/databasetest"
	agentmodule "github.com/domainry/domainry-agent/module"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	"github.com/domainry/domainry-foundation/modulehttp"
	identitysdk "github.com/domainry/domainry-identity-sdk"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

const capacityReportContract = "domainry-agent-mixed-load-capacity-v2"

type mixedLoadConfig struct {
	Workers              int                         `json:"workers"`
	DatabaseConnections  int                         `json:"database_connections"`
	Runs                 int                         `json:"runs"`
	TaskPercent          int                         `json:"task_percent"`
	ConversationPercent  int                         `json:"conversation_percent"`
	InteractivePercent   int                         `json:"interactive_percent"`
	ConversationUsers    int                         `json:"conversation_users"`
	ProviderDelay        time.Duration               `json:"provider_delay"`
	AdmissionTimeout     time.Duration               `json:"admission_timeout"`
	Timeout              time.Duration               `json:"timeout"`
	EvidencePath         string                      `json:"evidence_path"`
	Qualified            bool                        `json:"qualified_profile"`
	ExpectedInterruption bool                        `json:"expected_database_interruption"`
	SoakDuration         time.Duration               `json:"soak_duration"`
	SoakSampleInterval   time.Duration               `json:"soak_sample_interval"`
	SoakWaveInterval     time.Duration               `json:"soak_wave_interval"`
	ExecutionHook        func(context.Context) error `json:"-"`
	SchemaObserver       func(string)                `json:"-"`
}

type mixedLoadCounts struct {
	Task         int `json:"task"`
	Conversation int `json:"conversation"`
	Interactive  int `json:"interactive"`
}

type durationSLI struct {
	Samples int     `json:"samples"`
	P50MS   float64 `json:"p50_ms"`
	P95MS   float64 `json:"p95_ms"`
	P99MS   float64 `json:"p99_ms"`
	MaxMS   float64 `json:"max_ms"`
}

type capacityEnvironment struct {
	SourceCommit                 string `json:"source_commit"`
	SourceModified               bool   `json:"source_modified"`
	GoVersion                    string `json:"go_version"`
	PostgreSQLVersion            string `json:"postgresql_version"`
	PostgreSQLSharedBuffersBytes int64  `json:"postgresql_shared_buffers_bytes"`
	PostgreSQLMaxWALBytes        int64  `json:"postgresql_max_wal_bytes"`
	PostgreSQLCheckpointSeconds  int64  `json:"postgresql_checkpoint_seconds"`
	OS                           string `json:"os"`
	Architecture                 string `json:"architecture"`
	LogicalCPU                   int    `json:"logical_cpu"`
	Schema                       string `json:"schema"`
}

type capacityPoolEvidence struct {
	MaxOpen           int   `json:"max_open"`
	WaitCount         int64 `json:"wait_count"`
	WaitDurationMS    int64 `json:"wait_duration_ms"`
	MaxIdleClosed     int64 `json:"max_idle_closed"`
	MaxLifetimeClosed int64 `json:"max_lifetime_closed"`
	InUseAtEnd        int   `json:"in_use_at_end"`
}

type capacityResourceEvidence struct {
	GoroutinesStart int    `json:"goroutines_start"`
	GoroutinesPeak  int    `json:"goroutines_peak"`
	GoroutinesEnd   int    `json:"goroutines_end"`
	HeapStartBytes  uint64 `json:"heap_start_bytes"`
	HeapPeakBytes   uint64 `json:"heap_peak_bytes"`
	HeapEndBytes    uint64 `json:"heap_end_bytes"`
	Bounded         bool   `json:"bounded"`
}

type capacityPostgreSQLWriteEvidence struct {
	CheckpointsTimed     int64   `json:"checkpoints_timed"`
	CheckpointsRequested int64   `json:"checkpoints_requested"`
	CheckpointWriteMS    float64 `json:"checkpoint_write_ms"`
	CheckpointSyncMS     float64 `json:"checkpoint_sync_ms"`
	CheckpointBuffers    int64   `json:"checkpoint_buffers"`
	BackendBuffers       int64   `json:"backend_buffers"`
	WALRecords           int64   `json:"wal_records"`
	WALFullPageImages    int64   `json:"wal_full_page_images"`
	WALBuffersFull       int64   `json:"wal_buffers_full"`
}

type capacityLockEvidence struct {
	Samples       int      `json:"samples"`
	MaxWaiters    int64    `json:"max_waiters"`
	LongestWaitMS float64  `json:"longest_wait_ms"`
	SamplerErrors int64    `json:"sampler_errors"`
	WaitSamples   []string `json:"wait_samples,omitempty"`
}

type capacityLaneEvidence struct {
	RuntimeWorkers                 int `json:"runtime_workers"`
	GeneralWorkers                 int `json:"general_workers"`
	ReservedInteractiveWorkers     int `json:"reserved_interactive_workers"`
	TaskModelEffectCapacity        int `json:"task_model_effect_capacity"`
	InteractiveModelEffectCapacity int `json:"interactive_model_effect_capacity"`
}

type capacitySoakSnapshot struct {
	ObservedAt              time.Time `json:"observed_at"`
	ElapsedSeconds          float64   `json:"elapsed_seconds"`
	TerminalRuns            int64     `json:"terminal_runs"`
	ThroughputRPS           float64   `json:"throughput_runs_per_second"`
	Goroutines              int       `json:"goroutines"`
	HeapBytes               uint64    `json:"heap_bytes"`
	TableBytes              int64     `json:"table_bytes"`
	IndexBytes              int64     `json:"index_bytes"`
	WALBytes                int64     `json:"wal_bytes"`
	OutboxBacklog           int64     `json:"outbox_backlog"`
	ReconciliationBacklog   int64     `json:"reconciliation_backlog"`
	DatabaseOpenConnections int       `json:"database_open_connections"`
	DatabaseInUse           int       `json:"database_in_use"`
	DatabaseWaitCount       int64     `json:"database_wait_count"`
	DatabaseWaitDurationMS  int64     `json:"database_wait_duration_ms"`
	LockWaiters             int64     `json:"lock_waiters"`
	LongestLockWaitMS       float64   `json:"longest_lock_wait_ms"`
}

type mixedLoadCapacityReport struct {
	ContractVersion                       string                          `json:"contract_version"`
	StartedAt                             time.Time                       `json:"started_at"`
	CompletedAt                           time.Time                       `json:"completed_at"`
	Success                               bool                            `json:"success"`
	Phase                                 string                          `json:"phase"`
	Error                                 string                          `json:"error,omitempty"`
	Environment                           capacityEnvironment             `json:"environment"`
	Config                                mixedLoadConfig                 `json:"config"`
	Lanes                                 capacityLaneEvidence            `json:"lanes"`
	Counts                                mixedLoadCounts                 `json:"counts"`
	Waves                                 int                             `json:"waves"`
	SoakSamplerErrors                     int64                           `json:"soak_sampler_errors"`
	SoakSnapshots                         []capacitySoakSnapshot          `json:"soak_snapshots,omitempty"`
	RunStatuses                           map[string]map[string]int64     `json:"run_statuses"`
	ProviderStarts                        map[string]int64                `json:"provider_starts"`
	ClaimLatency                          durationSLI                     `json:"claim_latency"`
	ClaimLatencyByKind                    map[string]durationSLI          `json:"claim_latency_by_kind,omitempty"`
	InteractiveQueueToExecution           durationSLI                     `json:"interactive_queue_to_execution"`
	InteractiveRequestErrors              int64                           `json:"interactive_request_errors"`
	InteractiveRequestErrorSamples        []string                        `json:"interactive_request_error_samples,omitempty"`
	ElapsedSeconds                        float64                         `json:"elapsed_seconds"`
	AdmissionElapsedSeconds               float64                         `json:"admission_elapsed_seconds"`
	ExecutionElapsedSeconds               float64                         `json:"execution_elapsed_seconds"`
	AdmissionStatements                   int64                           `json:"admission_statements"`
	ExecutionStatements                   int64                           `json:"execution_statements"`
	ThroughputRPS                         float64                         `json:"throughput_runs_per_second"`
	Statements                            int64                           `json:"statements"`
	StatementCounts                       map[string]int64                `json:"statement_counts,omitempty"`
	StatementFingerprints                 map[string]int64                `json:"statement_fingerprints,omitempty"`
	StatementsPerRun                      float64                         `json:"statements_per_run"`
	ClaimCandidateStatements              int64                           `json:"claim_candidate_statements"`
	SuccessfulClaimCandidateRows          int64                           `json:"successful_claim_candidate_rows"`
	ClaimCandidateAttemptsPerSuccessful   float64                         `json:"claim_candidate_attempts_per_successful_claim"`
	QueryErrors                           int64                           `json:"query_errors"`
	TransientQueryRetries                 int64                           `json:"transient_query_retries"`
	TransientQueryErrorSamples            []string                        `json:"transient_query_error_samples,omitempty"`
	QueryErrorSamples                     []string                        `json:"query_error_samples,omitempty"`
	WALBytes                              int64                           `json:"wal_bytes"`
	WALBytesPerRun                        float64                         `json:"wal_bytes_per_run"`
	TableBytes                            int64                           `json:"table_bytes"`
	IndexBytes                            int64                           `json:"index_bytes"`
	OutboxBacklog                         int64                           `json:"outbox_backlog"`
	ReconciliationBacklog                 int64                           `json:"reconciliation_backlog"`
	SchemaRemoved                         bool                            `json:"schema_removed"`
	Pool                                  capacityPoolEvidence            `json:"pool"`
	Locks                                 capacityLockEvidence            `json:"locks"`
	Resources                             capacityResourceEvidence        `json:"resources"`
	PostgreSQLWrites                      capacityPostgreSQLWriteEvidence `json:"postgresql_writes"`
	EffectCount                           int64                           `json:"effect_count"`
	UnsettledEffects                      int64                           `json:"unsettled_effects"`
	DuplicateClaims                       int64                           `json:"duplicate_claims"`
	LostRuns                              int64                           `json:"lost_runs"`
	StaleLeases                           int64                           `json:"stale_leases"`
	UnexpectedBusinessEffects             int64                           `json:"unexpected_business_effects"`
	WorkflowCompletions                   int64                           `json:"workflow_completions"`
	InteractiveStartedWhileGeneralBlocked bool                            `json:"interactive_started_while_general_blocked"`
}

func TestPostgreSQLMixedRunCapacity(t *testing.T) {
	previousLogger := slog.Default()
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_CAPACITY_VERBOSE")), "true") {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(previousLogger)
	}

	config, err := mixedLoadConfigFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	report, runErr := runPostgreSQLMixedLoad(t, config)
	if evidenceErr := writeCapacityEvidence(config.EvidencePath, report); evidenceErr != nil {
		t.Fatalf("write mixed-load capacity evidence: %v", evidenceErr)
	}
	t.Logf("mixed-load capacity evidence: %s", config.EvidencePath)
	if runErr != nil {
		t.Fatal(runErr)
	}
}

func TestPostgreSQLOrdinaryTaskStatementBudget(t *testing.T) {
	previousLogger := slog.Default()
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_CAPACITY_VERBOSE")), "true") {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(previousLogger)
	}
	evidencePath := strings.TrimSpace(os.Getenv("AGENT_TASK_BUDGET_EVIDENCE"))
	if evidencePath == "" {
		evidencePath = filepath.Join(t.TempDir(), "ordinary-task-statement-budget.json")
	}
	if !filepath.IsAbs(evidencePath) {
		t.Fatal("AGENT_TASK_BUDGET_EVIDENCE must be an absolute path")
	}
	config := mixedLoadConfig{
		Workers: 16, DatabaseConnections: 8, Runs: 1_000, TaskPercent: 100, ConversationUsers: 1,
		ProviderDelay: 100 * time.Millisecond, AdmissionTimeout: time.Minute, Timeout: time.Minute,
		EvidencePath: evidencePath,
	}
	report, runErr := runPostgreSQLMixedLoad(t, config)
	if evidenceErr := writeCapacityEvidence(config.EvidencePath, report); evidenceErr != nil {
		t.Fatalf("write ordinary Task statement evidence: %v", evidenceErr)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	t.Logf("ordinary Task statements/Run=%.3f throughput=%.3f Run/s evidence=%s", report.StatementsPerRun, report.ThroughputRPS, config.EvidencePath)
	if report.StatementsPerRun > 10 {
		t.Fatalf("ordinary Task statements/Run=%.3f exceeds hard budget 10; evidence=%s", report.StatementsPerRun, config.EvidencePath)
	}
}

func TestPostgreSQLOrdinaryConversationStatementProfile(t *testing.T) {
	previousLogger := slog.Default()
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_CAPACITY_VERBOSE")), "true") {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(previousLogger)
	}
	evidencePath := strings.TrimSpace(os.Getenv("AGENT_CONVERSATION_PROFILE_EVIDENCE"))
	if evidencePath == "" {
		evidencePath = filepath.Join(t.TempDir(), "ordinary-conversation-statement-profile.json")
	}
	if !filepath.IsAbs(evidencePath) {
		t.Fatal("AGENT_CONVERSATION_PROFILE_EVIDENCE must be an absolute path")
	}
	workers, err := capacityEnvironmentInt("AGENT_CONVERSATION_PROFILE_WORKERS", 16)
	if err != nil || workers < 2 || workers > 128 {
		t.Fatalf("AGENT_CONVERSATION_PROFILE_WORKERS must be between 2 and 128: %v", err)
	}
	runs, err := capacityEnvironmentInt("AGENT_CONVERSATION_PROFILE_RUNS", 1_000)
	if err != nil || runs < workers || runs > 10_000 {
		t.Fatalf("AGENT_CONVERSATION_PROFILE_RUNS must be between workers and 10000: %v", err)
	}
	config := mixedLoadConfig{
		Workers: workers, DatabaseConnections: 8, Runs: runs, ConversationPercent: 100, ConversationUsers: runs,
		ProviderDelay: 100 * time.Millisecond, AdmissionTimeout: 2 * time.Minute, Timeout: 2 * time.Minute,
		EvidencePath: evidencePath,
	}
	report, runErr := runPostgreSQLMixedLoad(t, config)
	if evidenceErr := writeCapacityEvidence(config.EvidencePath, report); evidenceErr != nil {
		t.Fatalf("write ordinary Conversation statement evidence: %v", evidenceErr)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	t.Logf("ordinary Conversation statements/Run=%.3f throughput=%.3f Run/s evidence=%s", report.StatementsPerRun, report.ThroughputRPS, config.EvidencePath)
}

func mixedLoadConfigFromEnvironment() (mixedLoadConfig, error) {
	config := mixedLoadConfig{
		Workers: 16, DatabaseConnections: 8, Runs: 1_000,
		TaskPercent: 70, ConversationPercent: 29, InteractivePercent: 1,
		ProviderDelay: 100 * time.Millisecond,
	}
	var err error
	if config.Workers, err = capacityEnvironmentInt("AGENT_CAPACITY_WORKERS", config.Workers); err != nil {
		return config, err
	}
	if config.DatabaseConnections, err = capacityEnvironmentInt("AGENT_CAPACITY_DATABASE_CONNECTIONS", config.DatabaseConnections); err != nil {
		return config, err
	}
	if config.Runs, err = capacityEnvironmentInt("AGENT_CAPACITY_RUNS", config.Runs); err != nil {
		return config, err
	}
	if config.TaskPercent, err = capacityEnvironmentInt("AGENT_CAPACITY_TASK_PERCENT", config.TaskPercent); err != nil {
		return config, err
	}
	if config.ConversationPercent, err = capacityEnvironmentInt("AGENT_CAPACITY_CONVERSATION_PERCENT", config.ConversationPercent); err != nil {
		return config, err
	}
	if config.InteractivePercent, err = capacityEnvironmentInt("AGENT_CAPACITY_INTERACTIVE_PERCENT", config.InteractivePercent); err != nil {
		return config, err
	}
	if raw := strings.TrimSpace(os.Getenv("AGENT_CAPACITY_PROVIDER_DELAY")); raw != "" {
		config.ProviderDelay, err = time.ParseDuration(raw)
		if err != nil {
			return config, fmt.Errorf("AGENT_CAPACITY_PROVIDER_DELAY: %w", err)
		}
	}
	if config.ProviderDelay != 100*time.Millisecond && config.ProviderDelay != time.Second && config.ProviderDelay != 10*time.Second {
		return config, fmt.Errorf("AGENT_CAPACITY_PROVIDER_DELAY must be 100ms, 1s, or 10s")
	}
	if config.Workers < 2 || config.Workers > 128 {
		return config, fmt.Errorf("AGENT_CAPACITY_WORKERS must be between 2 and 128")
	}
	if config.DatabaseConnections < 1 || config.DatabaseConnections > 128 {
		return config, fmt.Errorf("AGENT_CAPACITY_DATABASE_CONNECTIONS must be between 1 and 128")
	}
	if config.Runs < config.Workers+2 || config.Runs > 10_000 {
		return config, fmt.Errorf("AGENT_CAPACITY_RUNS must be between workers+2 and 10000")
	}
	if config.TaskPercent < 1 || config.ConversationPercent < 1 || config.InteractivePercent < 1 || config.TaskPercent+config.ConversationPercent+config.InteractivePercent != 100 {
		return config, fmt.Errorf("capacity workload percentages must be positive and sum to 100")
	}
	counts := config.counts()
	config.ConversationUsers = max(1, (counts.Conversation+999)/1000)
	if counts.Task < config.Workers-1 || counts.Conversation == 0 || counts.Interactive == 0 {
		return config, fmt.Errorf("capacity workload must include at least workers-1 Tasks and one Run of every kind")
	}
	config.Qualified = (config.Workers == 16 || config.Workers == 64 || config.Workers == 128) && (config.Runs == 1_000 || config.Runs == 10_000)
	config.EvidencePath = strings.TrimSpace(os.Getenv("AGENT_CAPACITY_EVIDENCE"))
	if config.EvidencePath == "" {
		if config.Qualified {
			return config, fmt.Errorf("AGENT_CAPACITY_EVIDENCE is required for a qualified capacity profile")
		}
		config.EvidencePath = filepath.Join(os.TempDir(), fmt.Sprintf("domainry-agent-capacity-%d.json", os.Getpid()))
	}
	if !filepath.IsAbs(config.EvidencePath) {
		return config, fmt.Errorf("AGENT_CAPACITY_EVIDENCE must be an absolute path")
	}
	generalBatches := (counts.Task + counts.Conversation + config.Workers - 2) / (config.Workers - 1)
	calculated := 30*time.Second + 2*config.ProviderDelay*time.Duration(generalBatches+counts.Interactive)
	config.Timeout = calculated
	if raw := strings.TrimSpace(os.Getenv("AGENT_CAPACITY_TIMEOUT")); raw != "" {
		config.Timeout, err = time.ParseDuration(raw)
		if err != nil || config.Timeout <= 0 {
			return config, fmt.Errorf("AGENT_CAPACITY_TIMEOUT is invalid")
		}
	}
	config.AdmissionTimeout = 30*time.Second + time.Duration(config.Runs)*25*time.Millisecond
	if raw := strings.TrimSpace(os.Getenv("AGENT_CAPACITY_ADMISSION_TIMEOUT")); raw != "" {
		config.AdmissionTimeout, err = time.ParseDuration(raw)
		if err != nil || config.AdmissionTimeout <= 0 {
			return config, fmt.Errorf("AGENT_CAPACITY_ADMISSION_TIMEOUT is invalid")
		}
	}
	return config, nil
}

func TestMixedLoadConfigReadsDatabaseConnections(t *testing.T) {
	t.Setenv("AGENT_CAPACITY_WORKERS", "2")
	t.Setenv("AGENT_CAPACITY_RUNS", "4")
	t.Setenv("AGENT_CAPACITY_DATABASE_CONNECTIONS", "16")
	config, err := mixedLoadConfigFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	if config.DatabaseConnections != 16 {
		t.Fatalf("database connections=%d want=16", config.DatabaseConnections)
	}
}

func TestMixedCapacityAdmissionOrderSmoothlyInterleavesConfiguredCounts(t *testing.T) {
	order := mixedCapacityAdmissionOrder(7, 3)
	if len(order) != 10 {
		t.Fatalf("order length=%d want=10", len(order))
	}
	var tasks, conversations int
	for position, kind := range order {
		switch kind {
		case capacityAdmissionTask:
			tasks++
		case capacityAdmissionConversation:
			conversations++
		default:
			t.Fatalf("position=%d has unknown admission kind=%d", position, kind)
		}
		expectedTasks := float64(position+1) * 7 / 10
		if difference := float64(tasks) - expectedTasks; difference < -1 || difference > 1 {
			t.Fatalf("position=%d tasks=%d expected≈%.2f order=%v", position, tasks, expectedTasks, order)
		}
	}
	if tasks != 7 || conversations != 3 {
		t.Fatalf("tasks=%d conversations=%d order=%v", tasks, conversations, order)
	}
}

func capacityEnvironmentInt(name string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return 0, fmt.Errorf("%s: %w", name, err)
	}
	return value, nil
}

func (config mixedLoadConfig) counts() mixedLoadCounts {
	tasks := config.Runs * config.TaskPercent / 100
	conversations := config.Runs * config.ConversationPercent / 100
	return mixedLoadCounts{Task: tasks, Conversation: conversations, Interactive: config.Runs - tasks - conversations}
}

type capacityModuleHost struct {
	runtimeID string
	postgres  *databasetest.PostgreSQL
	dialect   modulehost.Dialect
	registrar *migrationhost.Registrar
	content   *artifactkernel.ContentFiles
}

func newCapacityModuleHost(t *testing.T, runtimeID string, postgres *databasetest.PostgreSQL) *capacityModuleHost {
	t.Helper()
	renderer, err := agentinfra.Renderer("postgres", postgres.Schema())
	if err != nil {
		t.Fatal(err)
	}
	registrar := &migrationhost.Registrar{
		DatabaseDriver: "postgres", Namespace: postgres.Schema(), Profile: agentpostgres.NewEngine(),
		DB: postgres.Database(), Renderer: renderer,
	}
	if err = registrar.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	content, err := artifactkernel.NewContentFiles(postgres.StoragePath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = content.Close() })
	return &capacityModuleHost{runtimeID: runtimeID, postgres: postgres, dialect: renderer, registrar: registrar, content: content}
}

func (host *capacityModuleHost) RuntimeID() string                         { return host.runtimeID }
func (host *capacityModuleHost) Database() modulehost.Database             { return host.postgres.Database() }
func (host *capacityModuleHost) Dialect() modulehost.Dialect               { return host.dialect }
func (host *capacityModuleHost) Migrations() modulehost.MigrationRegistrar { return host.registrar }
func (host *capacityModuleHost) ArtifactContentStore() sharedartifact.ContentStore {
	return host.content
}
func (host *capacityModuleHost) ArtifactContentWriter() sharedartifact.ContentWriter {
	return host.content
}

type controlledCapacityModel struct {
	delay       time.Duration
	gate        chan struct{}
	releaseOnce sync.Once
	mu          sync.Mutex
	starts      map[string]int64
	interactive map[string]time.Time
	notify      chan struct{}
}

func newControlledCapacityModel(delay time.Duration) *controlledCapacityModel {
	return &controlledCapacityModel{
		delay: delay, gate: make(chan struct{}), starts: make(map[string]int64, 3),
		interactive: make(map[string]time.Time), notify: make(chan struct{}, 1),
	}
}

func (model *controlledCapacityModel) GenerateConversation(ctx context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	kind := "conversation"
	for _, message := range request.Messages {
		if message.Role != "system" {
			continue
		}
		switch {
		case strings.Contains(message.Content, "Answer the current interactive request"):
			kind = "interactive"
		case strings.Contains(message.Content, "Capacity task"):
			kind = "task"
		}
	}
	startedAt := time.Now().UTC()
	model.mu.Lock()
	model.starts[kind]++
	if kind == "interactive" {
		key := strings.TrimSuffix(request.IdempotencyKey, ":model:1")
		model.interactive[key] = startedAt
	}
	model.mu.Unlock()
	select {
	case model.notify <- struct{}{}:
	default:
	}
	select {
	case <-model.gate:
	case <-ctx.Done():
		return agentsdk.ConversationModelResult{}, ctx.Err()
	}
	timer := time.NewTimer(model.delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
		return agentsdk.ConversationModelResult{}, ctx.Err()
	}
	content := "capacity response"
	switch kind {
	case "task":
		content = `{"result":"capacity-ok"}`
	case "interactive":
		content = `{"mode":"answer","message":"capacity-ok"}`
	case "conversation":
		if request.Purpose == "memory" {
			content = `{"candidates":[]}`
		}
	}
	return agentsdk.ConversationModelResult{Content: content, Model: "capacity-mock", Usage: map[string]any{"input_tokens": 1, "output_tokens": 1}}, nil
}

func (model *controlledCapacityModel) release() { model.releaseOnce.Do(func() { close(model.gate) }) }

func (model *controlledCapacityModel) waitFor(ctx context.Context, kind string, expected int64) error {
	for {
		model.mu.Lock()
		count := model.starts[kind]
		model.mu.Unlock()
		if count >= expected {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for %s provider starts >= %d (observed %d): %w", kind, expected, count, ctx.Err())
		case <-model.notify:
		}
	}
}

func (model *controlledCapacityModel) snapshot() (map[string]int64, map[string]time.Time) {
	model.mu.Lock()
	defer model.mu.Unlock()
	starts := make(map[string]int64, len(model.starts))
	for key, value := range model.starts {
		starts[key] = value
	}
	interactive := make(map[string]time.Time, len(model.interactive))
	for key, value := range model.interactive {
		interactive[key] = value
	}
	return starts, interactive
}

type capacityTaskHost struct {
	definition        agentsdk.AgentTaskDefinition
	completions       atomic.Int64
	unexpectedEffects atomic.Int64
}

func (host *capacityTaskHost) AuthorizeTask(_ context.Context, request modulehost.TaskAuthorizationRequest) (modulehost.TaskAuthorization, error) {
	identity := request.Identity
	identity.Execution.AuthorizationRevision = "capacity-auth-v1"
	principal := modulehost.Principal{
		Known: true, TenantID: request.TenantID, UserID: identity.Execution.UserID,
		RoleKey: identity.Execution.RoleKey, AuthorizationRevision: identity.Execution.AuthorizationRevision,
	}
	return modulehost.TaskAuthorization{
		Principal: principal, Identity: identity, Task: host.definition,
		Evidence: agentmodel.AgentAuthorizationEvidence{Decision: "allowed", Code: "capacity.task.allowed", PolicyRevision: "capacity-v1", AuthorizationRevision: "capacity-auth-v1", AllowedOutcomes: []string{"success"}},
	}, nil
}

func (*capacityTaskHost) IssueTaskCredential(context.Context, modulehost.TaskCredentialRequest) (string, error) {
	return "capacity-task-credential", nil
}

func (host *capacityTaskHost) InvokeTaskTool(context.Context, modulehost.TaskToolRequest) (modulehost.TaskToolResult, error) {
	host.unexpectedEffects.Add(1)
	return modulehost.TaskToolResult{}, fmt.Errorf("capacity workload does not authorize Task tools")
}

func (host *capacityTaskHost) CompleteWorkflowTask(context.Context, modulehost.WorkflowTaskCompletion) error {
	host.completions.Add(1)
	return nil
}

type capacityInteractiveHost struct {
	principal         modulehost.Principal
	context           agentsdk.GlobalContext
	unexpectedEffects atomic.Int64
	resolved          atomic.Int64
	authorized        atomic.Int64
	authorizedSignal  chan struct{}
}

func (host *capacityInteractiveHost) ResolveInteractiveContext(context.Context, modulehost.InteractiveContextRequest) (agentsdk.GlobalContext, error) {
	host.resolved.Add(1)
	return host.context, nil
}

func (host *capacityInteractiveHost) AuthorizeInteractive(_ context.Context, request modulehost.InteractiveAuthorizationRequest) (modulehost.InteractiveAuthorization, error) {
	host.authorized.Add(1)
	select {
	case host.authorizedSignal <- struct{}{}:
	default:
	}
	if !request.Principal.Known || request.Principal.TenantID != host.principal.TenantID || request.Principal.UserID != host.principal.UserID {
		return modulehost.InteractiveAuthorization{}, fmt.Errorf("capacity Interactive principal mismatch")
	}
	return modulehost.InteractiveAuthorization{
		Principal: host.principal, Context: host.context,
		Agent: agentsdk.AgentSchema{Key: "capacity", Name: "Capacity", ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 2, MaxToolCalls: 1, TimeoutSeconds: 120, CostBudget: "low"}},
	}, nil
}

func (*capacityInteractiveHost) AuthorizeInteractiveTask(context.Context, modulehost.InteractiveTaskAuthorizationRequest) (modulehost.InteractiveTaskAuthorization, error) {
	return modulehost.InteractiveTaskAuthorization{}, fmt.Errorf("capacity Interactive workload does not route to Tasks")
}

func (host *capacityInteractiveHost) InvokeInteractiveTool(context.Context, modulehost.InteractiveToolInvocationRequest) (modulehost.InteractiveToolInvocationResult, error) {
	host.unexpectedEffects.Add(1)
	return modulehost.InteractiveToolInvocationResult{}, fmt.Errorf("capacity Interactive workload does not authorize tools")
}

func (host *capacityInteractiveHost) StartInteractiveWorkflow(context.Context, modulehost.InteractiveWorkflowHandoffRequest) (string, error) {
	host.unexpectedEffects.Add(1)
	return "", fmt.Errorf("capacity Interactive workload does not authorize workflows")
}

func (*capacityInteractiveHost) WakeAgentTask(context.Context, string, string) {}

type capacityApplicationHost struct {
	tasks       *capacityTaskHost
	interactive *capacityInteractiveHost
	ports       *unusedApplicationPorts
}

func (host capacityApplicationHost) InteractiveAgent() modulehost.InteractiveHost {
	return host.interactive
}
func (host capacityApplicationHost) TaskAgent() modulehost.TaskHost         { return host.tasks }
func (host capacityApplicationHost) ProposalAgent() modulehost.ProposalHost { return host.ports }
func (host capacityApplicationHost) AuditAgent() modulehost.AuditHost       { return host.ports }
func (host capacityApplicationHost) AnalysisAgent() modulehost.AnalysisHost { return host.ports }

type capacityObserver struct {
	database          *sql.DB
	workloadDatabase  *sql.DB
	schema            string
	runs              string
	effects           string
	mu                sync.Mutex
	locks             capacityLockEvidence
	currentWaiters    int64
	currentLongestMS  float64
	resources         capacityResourceEvidence
	soakSamplerErrors int64
	soakSnapshots     []capacitySoakSnapshot
}

func newCapacityObserver(t *testing.T, postgres *databasetest.PostgreSQL, dialect modulehost.Dialect) *capacityObserver {
	t.Helper()
	config, err := pgx.ParseConfig(postgres.DSN())
	if err != nil {
		t.Fatal(err)
	}
	config.Tracer = nil
	database := stdlib.OpenDB(*config)
	database.SetMaxOpenConns(2)
	database.SetMaxIdleConns(2)
	if err = database.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	return &capacityObserver{
		database: database, workloadDatabase: postgres.Database(), schema: postgres.Schema(),
		runs: dialect.Table("_agent_runs"), effects: dialect.Table("_agent_run_effects"),
	}
}

func (observer *capacityObserver) start(ctx context.Context, soakInterval time.Duration, startLSN string, startedAt time.Time, poolStart sql.DBStats) func() {
	monitorContext, cancel := context.WithCancel(ctx)
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	observer.resources = capacityResourceEvidence{
		GoroutinesStart: runtime.NumGoroutine(), GoroutinesPeak: runtime.NumGoroutine(),
		HeapStartBytes: memory.HeapAlloc, HeapPeakBytes: memory.HeapAlloc,
	}
	var group sync.WaitGroup
	monitorInterval := 10 * time.Millisecond
	if soakInterval > 0 {
		monitorInterval = time.Second
	}
	group.Add(1)
	go func() {
		defer group.Done()
		ticker := time.NewTicker(monitorInterval)
		defer ticker.Stop()
		for {
			select {
			case <-monitorContext.Done():
				return
			case <-ticker.C:
				observer.sample(monitorContext)
			}
		}
	}()
	if soakInterval > 0 {
		observer.sampleSoak(monitorContext, startLSN, startedAt, poolStart)
		group.Add(1)
		go func() {
			defer group.Done()
			ticker := time.NewTicker(soakInterval)
			defer ticker.Stop()
			for {
				select {
				case <-monitorContext.Done():
					return
				case <-ticker.C:
					observer.sampleSoak(monitorContext, startLSN, startedAt, poolStart)
				}
			}
		}()
	}
	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			cancel()
			group.Wait()
		})
	}
}

func (observer *capacityObserver) sample(ctx context.Context) {
	var waiters int64
	var longest float64
	var sample string
	err := observer.database.QueryRowContext(ctx, `WITH waiting AS (
		SELECT wait_event,query,EXTRACT(EPOCH FROM (clock_timestamp()-query_start))*1000 AS age_ms
		FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND strpos(query,$1)>0
	) SELECT COUNT(*),COALESCE(MAX(age_ms),0),COALESCE((array_agg(wait_event || ' ' || left(regexp_replace(query,E'\\s+',' ','g'),240) ORDER BY age_ms DESC))[1],'') FROM waiting`, observer.schema).Scan(&waiters, &longest, &sample)
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	observer.mu.Lock()
	observer.locks.Samples++
	if err != nil && !errors.Is(err, context.Canceled) {
		observer.locks.SamplerErrors++
	}
	if waiters > observer.locks.MaxWaiters {
		observer.locks.MaxWaiters = waiters
	}
	if longest > observer.locks.LongestWaitMS {
		observer.locks.LongestWaitMS = longest
	}
	observer.currentWaiters = waiters
	observer.currentLongestMS = longest
	if sample != "" && len(observer.locks.WaitSamples) < 16 && !containsCapacityString(observer.locks.WaitSamples, sample) {
		observer.locks.WaitSamples = append(observer.locks.WaitSamples, sample)
	}
	if current := runtime.NumGoroutine(); current > observer.resources.GoroutinesPeak {
		observer.resources.GoroutinesPeak = current
	}
	if memory.HeapAlloc > observer.resources.HeapPeakBytes {
		observer.resources.HeapPeakBytes = memory.HeapAlloc
	}
	observer.mu.Unlock()
}

func (observer *capacityObserver) sampleSoak(ctx context.Context, startLSN string, startedAt time.Time, poolStart sql.DBStats) {
	tableBytes, indexBytes, err := observer.relationBytes(ctx)
	if err != nil {
		observer.recordSoakSamplerError(ctx, err)
		return
	}
	walBytes, err := observer.walBytes(ctx, startLSN)
	if err != nil {
		observer.recordSoakSamplerError(ctx, err)
		return
	}
	_, terminalRuns, err := capacityRunStatuses(ctx, observer)
	if err != nil {
		observer.recordSoakSamplerError(ctx, err)
		return
	}
	outboxBacklog, reconciliationBacklog, err := observer.backlogs(ctx)
	if err != nil {
		observer.recordSoakSamplerError(ctx, err)
		return
	}
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	pool := observer.workloadDatabase.Stats()
	elapsed := time.Since(startedAt).Seconds()
	observer.mu.Lock()
	snapshot := capacitySoakSnapshot{
		ObservedAt: time.Now().UTC(), ElapsedSeconds: elapsed, TerminalRuns: terminalRuns,
		Goroutines: runtime.NumGoroutine(), HeapBytes: memory.HeapAlloc,
		TableBytes: tableBytes, IndexBytes: indexBytes, WALBytes: walBytes,
		OutboxBacklog: outboxBacklog, ReconciliationBacklog: reconciliationBacklog,
		DatabaseOpenConnections: pool.OpenConnections, DatabaseInUse: pool.InUse,
		DatabaseWaitCount:      pool.WaitCount - poolStart.WaitCount,
		DatabaseWaitDurationMS: (pool.WaitDuration - poolStart.WaitDuration).Milliseconds(),
		LockWaiters:            observer.currentWaiters, LongestLockWaitMS: observer.currentLongestMS,
	}
	if elapsed > 0 {
		snapshot.ThroughputRPS = float64(terminalRuns) / elapsed
	}
	observer.soakSnapshots = append(observer.soakSnapshots, snapshot)
	observer.mu.Unlock()
}

func (observer *capacityObserver) recordSoakSamplerError(ctx context.Context, err error) {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	observer.mu.Lock()
	observer.soakSamplerErrors++
	observer.mu.Unlock()
}

func (observer *capacityObserver) soakEvidence() (int64, []capacitySoakSnapshot) {
	observer.mu.Lock()
	defer observer.mu.Unlock()
	return observer.soakSamplerErrors, append([]capacitySoakSnapshot(nil), observer.soakSnapshots...)
}

func containsCapacityString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func (observer *capacityObserver) finish() (capacityLockEvidence, capacityResourceEvidence) {
	runtime.GC()
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	observer.mu.Lock()
	defer observer.mu.Unlock()
	observer.resources.GoroutinesEnd = runtime.NumGoroutine()
	observer.resources.HeapEndBytes = memory.HeapAlloc
	observer.resources.Bounded = observer.resources.GoroutinesEnd <= observer.resources.GoroutinesStart+32 && observer.resources.HeapEndBytes <= observer.resources.HeapStartBytes+64<<20
	return observer.locks, observer.resources
}

func (observer *capacityObserver) walLSN(ctx context.Context) (string, error) {
	var lsn string
	err := observer.database.QueryRowContext(ctx, `SELECT pg_current_wal_insert_lsn()::text`).Scan(&lsn)
	return lsn, err
}

func (observer *capacityObserver) walBytes(ctx context.Context, start string) (int64, error) {
	var bytes int64
	err := observer.database.QueryRowContext(ctx, `SELECT pg_wal_lsn_diff(pg_current_wal_insert_lsn(),$1::pg_lsn)::bigint`, start).Scan(&bytes)
	return bytes, err
}

func (observer *capacityObserver) postgresWriteSnapshot(ctx context.Context) (capacityPostgreSQLWriteEvidence, error) {
	var value capacityPostgreSQLWriteEvidence
	err := observer.database.QueryRowContext(ctx, `SELECT
		b.checkpoints_timed,b.checkpoints_req,b.checkpoint_write_time,b.checkpoint_sync_time,b.buffers_checkpoint,b.buffers_backend,
		w.wal_records,w.wal_fpi,w.wal_buffers_full
		FROM pg_stat_bgwriter b CROSS JOIN pg_stat_wal w`).Scan(
		&value.CheckpointsTimed, &value.CheckpointsRequested, &value.CheckpointWriteMS, &value.CheckpointSyncMS,
		&value.CheckpointBuffers, &value.BackendBuffers, &value.WALRecords, &value.WALFullPageImages, &value.WALBuffersFull,
	)
	return value, err
}

func subtractPostgresWriteEvidence(after, before capacityPostgreSQLWriteEvidence) capacityPostgreSQLWriteEvidence {
	return capacityPostgreSQLWriteEvidence{
		CheckpointsTimed: after.CheckpointsTimed - before.CheckpointsTimed, CheckpointsRequested: after.CheckpointsRequested - before.CheckpointsRequested,
		CheckpointWriteMS: after.CheckpointWriteMS - before.CheckpointWriteMS, CheckpointSyncMS: after.CheckpointSyncMS - before.CheckpointSyncMS,
		CheckpointBuffers: after.CheckpointBuffers - before.CheckpointBuffers, BackendBuffers: after.BackendBuffers - before.BackendBuffers,
		WALRecords: after.WALRecords - before.WALRecords, WALFullPageImages: after.WALFullPageImages - before.WALFullPageImages,
		WALBuffersFull: after.WALBuffersFull - before.WALBuffersFull,
	}
}

func (observer *capacityObserver) postgresVersion(ctx context.Context) (string, error) {
	var version string
	err := observer.database.QueryRowContext(ctx, `SHOW server_version`).Scan(&version)
	return version, err
}

func (observer *capacityObserver) postgresCapacitySettings(ctx context.Context) (int64, int64, int64, error) {
	var sharedBuffers, maxWAL, checkpointSeconds int64
	err := observer.database.QueryRowContext(ctx, `SELECT
		pg_size_bytes(current_setting('shared_buffers'))::bigint,
		pg_size_bytes(current_setting('max_wal_size'))::bigint,
		EXTRACT(EPOCH FROM current_setting('checkpoint_timeout')::interval)::bigint`).Scan(
		&sharedBuffers, &maxWAL, &checkpointSeconds,
	)
	return sharedBuffers, maxWAL, checkpointSeconds, err
}

func runPostgreSQLMixedLoad(t *testing.T, config mixedLoadConfig) (report mixedLoadCapacityReport, returnErr error) {
	report.ContractVersion = capacityReportContract
	report.StartedAt = time.Now().UTC()
	report.Phase = "setup"
	report.Config = config
	waveCounts := config.counts()
	report.Counts = waveCounts
	report.Lanes = capacityLaneEvidence{
		RuntimeWorkers: config.Workers, GeneralWorkers: config.Workers - 1,
		ReservedInteractiveWorkers: 1, TaskModelEffectCapacity: config.Workers, InteractiveModelEffectCapacity: config.Workers,
	}
	report.RunStatuses = make(map[string]map[string]int64)
	report.Environment = capacityEnvironment{GoVersion: runtime.Version(), OS: runtime.GOOS, Architecture: runtime.GOARCH, LogicalCPU: runtime.NumCPU()}
	report.Environment.SourceCommit, report.Environment.SourceModified = capacityBuildIdentity()
	defer func() {
		report.CompletedAt = time.Now().UTC()
		report.Success = returnErr == nil
		if returnErr != nil {
			report.Error = returnErr.Error()
		}
	}()
	if config.Qualified && (report.Environment.SourceCommit == "" || report.Environment.SourceCommit == "unknown" || report.Environment.SourceModified) {
		return report, fmt.Errorf("qualified capacity profile requires a clean, explicit source commit")
	}

	setupContext := t.Context()
	postgres := databasetest.OpenPostgreSQL(t)
	postgres.Database().SetMaxOpenConns(config.DatabaseConnections)
	postgres.Database().SetMaxIdleConns(config.DatabaseConnections)
	host := newCapacityModuleHost(t, "capacity-runtime", postgres)
	observer := newCapacityObserver(t, postgres, host.dialect)
	report.Environment.Schema = postgres.Schema()
	var err error
	if report.Environment.PostgreSQLVersion, err = observer.postgresVersion(setupContext); err != nil {
		return report, err
	}
	if report.Environment.PostgreSQLSharedBuffersBytes, report.Environment.PostgreSQLMaxWALBytes, report.Environment.PostgreSQLCheckpointSeconds, err = observer.postgresCapacitySettings(setupContext); err != nil {
		return report, err
	}
	model := newControlledCapacityModel(config.ProviderDelay)
	defer model.release()

	taskDefinition := agentsdk.AgentTaskDefinition{
		ContractVersion: agentsdk.AgentTaskContractVersion, Key: "capacity", Version: "1", Name: "Capacity", AgentKey: "capacity",
		Instruction: "Capacity task. Return the fixed result.", InputSchema: map[string]any{"type": "object"},
		OutputSchema:    map[string]any{"type": "object", "properties": map[string]any{"result": map[string]any{"type": "string"}}, "required": []any{"result"}, "additionalProperties": false},
		AllowedOutcomes: []string{"success"}, SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly,
		ExecutionLimits: agentsdk.AgentExecutionLimits{TimeoutSeconds: max(120, int(config.ProviderDelay.Seconds())+30), MaxSteps: 2, MaxToolCalls: 1, MaxOutputBytes: 4096, CostBudget: "low"}, Enabled: true,
	}
	conversationOptions := agentmodule.ConversationOptions{
		Workers: config.Workers, Poll: 5 * time.Millisecond, Lease: 30 * time.Second,
		RunTimeout: max(2*time.Minute, config.ProviderDelay+time.Minute), ExternalCallTimeout: max(time.Minute, config.ProviderDelay+30*time.Second),
		MaxQueuedPerUser: 1000, MaxQueuedPerTenant: max(1000, config.Runs+config.Workers),
		MaxRunningPerUser: min(64, config.Workers), MaxRunningPerTenant: config.Workers,
		ExecutionAuthorizer: personalReadAuthorizer{}, PersonalAuthorizer: personalReadAuthorizer{},
	}
	binding, err := agentmodule.NewFactory(agentmodule.Options{
		ConversationProvider: model, TaskModelProvider: model, ConversationOptions: conversationOptions,
	}).OpenModule(setupContext, agentsdk.ApplicationRef{RuntimeID: host.runtimeID}, host)
	if err != nil {
		return report, err
	}
	if config.SchemaObserver != nil {
		config.SchemaObserver(report.Environment.Schema)
		defer config.SchemaObserver("")
	}
	closed := false
	defer func() {
		if !closed {
			closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
			returnErr = errors.Join(returnErr, binding.Close(closeCtx))
			closeCancel()
		}
	}()
	principal := modulehost.Principal{
		Known: true, TenantID: "capacity-tenant", UserID: "capacity-user", RoleKey: "capacity-role",
		AuthorizationRevision: "capacity-auth-v1", AuthorizedActionKey: agentsdk.ActionAgentRunsExecute,
	}
	global := agentsdk.GlobalContext{
		ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "capacity-context-v1",
		EntrypointKey: "capacity", AgentKey: "capacity", RouteKey: "capacity.global", Principal: principal.Reference(),
	}
	taskHost := &capacityTaskHost{definition: taskDefinition}
	interactiveHost := &capacityInteractiveHost{principal: principal, context: global, authorizedSignal: make(chan struct{}, 1)}
	var interactiveRequestErrors atomic.Int64
	var interactiveRequestErrorsMu sync.Mutex
	var interactiveRequestErrorSamples []string
	applicationHost := capacityApplicationHost{tasks: taskHost, interactive: interactiveHost, ports: &unusedApplicationPorts{}}
	binder, ok := binding.(modulehost.ApplicationHostBinder)
	if !ok {
		return report, fmt.Errorf("Agent Binding does not expose ApplicationHostBinder")
	}
	if err = binder.BindApplicationHost(applicationHost); err != nil {
		return report, err
	}
	interactiveAdapter, err := capacityInteractiveAdapter(binding)
	if err != nil {
		return report, err
	}
	executeInteractive := func(callContext context.Context, index int) error {
		executeErr := executeCapacityInteractive(callContext, interactiveAdapter, principal, index)
		if executeErr != nil {
			interactiveRequestErrors.Add(1)
			interactiveRequestErrorsMu.Lock()
			if len(interactiveRequestErrorSamples) < 16 {
				interactiveRequestErrorSamples = append(interactiveRequestErrorSamples, executeErr.Error())
			}
			interactiveRequestErrorsMu.Unlock()
		}
		return executeErr
	}
	conversationService := binding.(agentsdk.ConversationBinding).Conversations()
	if conversationService == nil {
		return report, fmt.Errorf("capacity Conversation service is unavailable")
	}
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: host.runtimeID, TenantID: principal.TenantID, UserID: principal.UserID}

	// Setup owns migrations and immutable assembly and is intentionally outside
	// the workload timeout. Capacity timing starts only after the real module,
	// host ports, and HTTP adapters are ready.
	ctx, cancelAdmission := context.WithTimeout(t.Context(), config.AdmissionTimeout)
	defer cancelAdmission()
	report.Phase = "admission"
	postgres.ResetStatementCount()
	poolStart := postgres.Database().Stats()
	startLSN, err := observer.walLSN(ctx)
	if err != nil {
		return report, err
	}
	writeStart, err := observer.postgresWriteSnapshot(ctx)
	if err != nil {
		return report, err
	}
	loadStarted := time.Now()
	stopMonitor := observer.start(t.Context(), config.SoakSampleInterval, startLSN, loadStarted, poolStart)
	executionStarted := time.Time{}
	finalized := false
	finalizeEvidence := func() error {
		if finalized {
			return nil
		}
		finalized = true
		stopMonitor()
		model.release()
		finalizeContext, finalizeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer finalizeCancel()
		if config.SoakSampleInterval > 0 {
			observer.sampleSoak(finalizeContext, startLSN, loadStarted, poolStart)
		}

		closeErr := binding.Close(finalizeContext)
		closed = true
		report.ElapsedSeconds = time.Since(loadStarted).Seconds()
		if report.AdmissionElapsedSeconds == 0 {
			report.AdmissionElapsedSeconds = report.ElapsedSeconds
		}
		if !executionStarted.IsZero() {
			report.ExecutionElapsedSeconds = time.Since(executionStarted).Seconds()
		}
		report.Locks, report.Resources = observer.finish()
		report.SoakSamplerErrors, report.SoakSnapshots = observer.soakEvidence()
		trace := postgres.QueryTraceSnapshot()
		report.Statements, report.QueryErrors = trace.Statements, trace.Errors
		report.ExecutionStatements = max(int64(0), report.Statements-report.AdmissionStatements)
		report.StatementCounts = trace.StatementCounts
		report.StatementFingerprints = trace.StatementFingerprints
		report.TransientQueryRetries = trace.TransientErrors
		report.TransientQueryErrorSamples = append([]string(nil), trace.TransientErrorSamples...)
		report.QueryErrorSamples = append([]string(nil), trace.ErrorSamples...)
		report.ClaimCandidateStatements, report.SuccessfulClaimCandidateRows = trace.ClaimStatements, trace.ClaimRows
		if report.SuccessfulClaimCandidateRows > 0 {
			report.ClaimCandidateAttemptsPerSuccessful = float64(report.ClaimCandidateStatements) / float64(report.SuccessfulClaimCandidateRows)
		}
		totalRuns := report.Counts.Task + report.Counts.Conversation + report.Counts.Interactive
		report.StatementsPerRun = float64(trace.Statements) / float64(totalRuns)
		report.ClaimLatency = durationPercentiles(trace.ClaimDurations)
		report.ClaimLatencyByKind = make(map[string]durationSLI, len(trace.ClaimDurationsByKind))
		for kind, durations := range trace.ClaimDurationsByKind {
			report.ClaimLatencyByKind[kind] = durationPercentiles(durations)
		}
		walBytes, walErr := observer.walBytes(finalizeContext, startLSN)
		if walErr == nil {
			report.WALBytes = walBytes
			report.WALBytesPerRun = float64(walBytes) / float64(totalRuns)
		}
		writeEnd, writeErr := observer.postgresWriteSnapshot(finalizeContext)
		if writeErr == nil {
			report.PostgreSQLWrites = subtractPostgresWriteEvidence(writeEnd, writeStart)
		}
		poolEnd := postgres.Database().Stats()
		report.Pool = capacityPoolEvidence{
			MaxOpen: poolEnd.MaxOpenConnections, WaitCount: poolEnd.WaitCount - poolStart.WaitCount,
			WaitDurationMS:    (poolEnd.WaitDuration - poolStart.WaitDuration).Milliseconds(),
			MaxIdleClosed:     poolEnd.MaxIdleClosed - poolStart.MaxIdleClosed,
			MaxLifetimeClosed: poolEnd.MaxLifetimeClosed - poolStart.MaxLifetimeClosed, InUseAtEnd: poolEnd.InUse,
		}
		report.ProviderStarts, _ = model.snapshot()
		report.InteractiveRequestErrors = interactiveRequestErrors.Load()
		interactiveRequestErrorsMu.Lock()
		report.InteractiveRequestErrorSamples = append([]string(nil), interactiveRequestErrorSamples...)
		interactiveRequestErrorsMu.Unlock()
		interactiveLatency, interactiveLatencyErr := interactiveQueueLatency(finalizeContext, observer, model)
		if interactiveLatencyErr == nil {
			report.InteractiveQueueToExecution = interactiveLatency
		}
		statuses, terminalRuns, statusErr := capacityRunStatuses(finalizeContext, observer)
		if statusErr == nil {
			report.RunStatuses = statuses
			if report.ExecutionElapsedSeconds > 0 {
				report.ThroughputRPS = float64(terminalRuns) / report.ExecutionElapsedSeconds
			}
		}
		integrityErr := loadCapacityIntegrity(finalizeContext, observer, &report, taskHost, interactiveHost)
		return errors.Join(closeErr, walErr, writeErr, interactiveLatencyErr, statusErr, integrityErr)
	}
	defer func() {
		returnErr = errors.Join(returnErr, finalizeEvidence())
	}()

	startTask := func(callContext context.Context, index int) error {
		runID := fmt.Sprintf("capacity-task-%06d", index)
		identity := agentsdk.ExecutionIdentity{
			Mode:      "workflow",
			Initiator: agentsdk.PrincipalReference{TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision},
			Execution: agentsdk.PrincipalReference{TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision},
		}
		request := agentsdk.TaskRequest{
			TaskRunID: runID, ProcessID: "process-" + runID, NodeInstanceID: "node-" + runID, TenantID: principal.TenantID,
			Task: taskDefinition, Identity: identity, Input: map[string]any{"index": index}, AllowedOutcomes: []string{"success"},
			IdempotencyKey: "intent-" + runID, MaxAttempts: 1, Deadline: time.Now().Add(config.AdmissionTimeout + config.Timeout),
		}
		serviceContext := agentsdk.WithAuthorizedServiceAction(callContext, agentsdk.ActionAgentTaskExecutionStart, agentsdk.AgentRuntimeServiceAudience)
		result, startErr := binding.TaskRunner().Start(serviceContext, request)
		if startErr != nil {
			return startErr
		}
		if result.Status != agentsdk.ProviderRunAccepted {
			return fmt.Errorf("Task %s admission status=%s", runID, result.Status)
		}
		return nil
	}
	startConversation := func(callContext context.Context, index int) error {
		clientID := fmt.Sprintf("capacity-conversation-%06d", index)
		conversationAuthority := authority
		conversationAuthority.UserID = fmt.Sprintf("capacity-conversation-user-%03d", index%config.ConversationUsers)
		conversation, createErr := conversationService.Create(callContext, agentsdk.ConversationCreate{ClientID: clientID}, conversationAuthority)
		if createErr != nil {
			return createErr
		}
		_, sendErr := conversationService.Send(callContext, conversation.ID, agentsdk.ConversationSend{ClientMessageID: clientID, Message: "capacity"}, conversationAuthority)
		return sendErr
	}

	generalWorkers := config.Workers - 1
	gatedTasks := min(generalWorkers, report.Counts.Task)
	for index := 0; index < gatedTasks; index++ {
		if err = startTask(ctx, index); err != nil {
			stopMonitor()
			return report, err
		}
	}
	if gatedTasks > 0 {
		if err = model.waitFor(ctx, "task", int64(gatedTasks)); err != nil {
			stopMonitor()
			return report, err
		}
	}
	if report.Counts.Interactive > 0 && gatedTasks != generalWorkers {
		stopMonitor()
		return report, fmt.Errorf("Interactive saturation profile requires at least %d Task Runs", generalWorkers)
	}
	if gatedTasks == generalWorkers {
		report.Phase = "general_saturated"
	}

	// Keep only the first generalWorkers Tasks as the explicit saturation gate.
	// The remaining General-lane work must arrive as the configured mix; batching
	// every Task before every Conversation would measure synthetic source order,
	// not a 70/29 mixed workload.
	report.Phase = "mixed_general_admission"
	remainingTasks := report.Counts.Task - gatedTasks
	jobs := make([]func() error, 0, remainingTasks+report.Counts.Conversation)
	taskIndex, conversationIndex := gatedTasks, 0
	for _, kind := range mixedCapacityAdmissionOrder(remainingTasks, report.Counts.Conversation) {
		switch kind {
		case capacityAdmissionTask:
			index := taskIndex
			taskIndex++
			jobs = append(jobs, func() error { return startTask(ctx, index) })
		case capacityAdmissionConversation:
			index := conversationIndex
			conversationIndex++
			jobs = append(jobs, func() error { return startConversation(ctx, index) })
		}
	}
	if err = runCapacityAdmissionJobs(ctx, min(32, config.Workers), jobs); err != nil {
		stopMonitor()
		return report, err
	}
	report.Phase = "interactive_admission"
	var interactiveDone <-chan error
	if report.Counts.Interactive > 0 {
		interactiveJobs := make([]func() error, 0, report.Counts.Interactive)
		for index := 0; index < report.Counts.Interactive; index++ {
			index := index
			interactiveJobs = append(interactiveJobs, func() error { return executeInteractive(ctx, index) })
		}
		done := make(chan error, 1)
		interactiveDone = done
		go func() {
			done <- runCapacityAdmissionJobs(ctx, min(config.Workers, report.Counts.Interactive), interactiveJobs)
		}()
		select {
		case <-interactiveHost.authorizedSignal:
		case <-ctx.Done():
			stopMonitor()
			return report, fmt.Errorf("Interactive request never reached host authorization: resolved=%d authorized=%d: %w", interactiveHost.resolved.Load(), interactiveHost.authorized.Load(), ctx.Err())
		}
		select {
		case interactiveErr := <-interactiveDone:
			stopMonitor()
			if interactiveErr == nil {
				return report, fmt.Errorf("Interactive request completed before the provider gate was released")
			}
			return report, interactiveErr
		default:
		}
		report.Phase = "wait_interactive_execution"
		if err = model.waitFor(ctx, "interactive", 1); err != nil {
			stopMonitor()
			return report, err
		}
		report.InteractiveStartedWhileGeneralBlocked = true
	}
	report.AdmissionStatements = postgres.QueryTraceSnapshot().Statements
	executionCtx, cancelExecution := context.WithTimeout(t.Context(), config.Timeout)
	defer cancelExecution()
	executionStarted = time.Now()
	model.release()
	if config.ExecutionHook != nil {
		report.Phase = "execution_hook"
		if err = config.ExecutionHook(t.Context()); err != nil {
			stopMonitor()
			return report, fmt.Errorf("run capacity execution hook: %w", err)
		}
		if err = waitCapacityObserverReady(t.Context(), observer, 30*time.Second); err != nil {
			stopMonitor()
			return report, fmt.Errorf("restore capacity observer after execution hook: %w", err)
		}
	}
	report.Phase = "wait_all_admitted"
	if err = waitCapacityRunCount(executionCtx, observer, int64(config.Runs)); err != nil {
		stopMonitor()
		return report, err
	}
	report.AdmissionElapsedSeconds = time.Since(loadStarted).Seconds()
	report.Phase = "completion"
	if report.RunStatuses, err = waitCapacityTerminalRuns(executionCtx, observer, int64(config.Runs)); err != nil {
		stopMonitor()
		return report, err
	}
	if interactiveDone != nil {
		if interactiveErr := <-interactiveDone; interactiveErr != nil {
			if !config.ExpectedInterruption {
				stopMonitor()
				return report, interactiveErr
			}
		}
	}
	if config.ExpectedInterruption {
		report.Phase = "recovery_settle"
		if err = waitCapacityBacklogs(executionCtx, observer); err != nil {
			stopMonitor()
			return report, err
		}
	}
	report.Waves = 1
	soakDeadline := loadStarted.Add(config.SoakDuration)
	nextWaveAt := loadStarted.Add(config.SoakWaveInterval)
	interactiveIndex := report.Counts.Interactive
	for config.SoakDuration > 0 && time.Now().Before(soakDeadline) {
		if config.SoakWaveInterval > 0 {
			waitUntil := nextWaveAt
			if waitUntil.After(soakDeadline) {
				waitUntil = soakDeadline
			}
			if wait := time.Until(waitUntil); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-t.Context().Done():
					timer.Stop()
					return report, t.Context().Err()
				case <-timer.C:
				}
			}
			if !time.Now().Before(soakDeadline) {
				break
			}
		}
		report.Phase = "soak_admission"
		waveContext, cancelWave := context.WithTimeout(t.Context(), config.AdmissionTimeout+config.Timeout)
		jobs = jobs[:0]
		for _, kind := range mixedCapacityAdmissionOrder(waveCounts.Task, waveCounts.Conversation) {
			switch kind {
			case capacityAdmissionTask:
				index := taskIndex
				taskIndex++
				jobs = append(jobs, func() error { return startTask(waveContext, index) })
			case capacityAdmissionConversation:
				index := conversationIndex
				conversationIndex++
				jobs = append(jobs, func() error { return startConversation(waveContext, index) })
			}
		}
		if err = runCapacityAdmissionJobs(waveContext, min(32, config.Workers), jobs); err != nil {
			cancelWave()
			return report, fmt.Errorf("soak wave %d general admission: %w", report.Waves+1, err)
		}
		interactiveJobs := make([]func() error, 0, waveCounts.Interactive)
		for count := 0; count < waveCounts.Interactive; count++ {
			index := interactiveIndex
			interactiveIndex++
			interactiveJobs = append(interactiveJobs, func() error {
				return executeInteractive(waveContext, index)
			})
		}
		if err = runCapacityAdmissionJobs(waveContext, min(config.Workers, max(1, waveCounts.Interactive)), interactiveJobs); err != nil {
			cancelWave()
			return report, fmt.Errorf("soak wave %d Interactive admission: %w", report.Waves+1, err)
		}
		report.Counts.Task += waveCounts.Task
		report.Counts.Conversation += waveCounts.Conversation
		report.Counts.Interactive += waveCounts.Interactive
		expectedRuns := int64(report.Counts.Task + report.Counts.Conversation + report.Counts.Interactive)
		report.Phase = "soak_completion"
		if err = waitCapacityRunCount(waveContext, observer, expectedRuns); err == nil {
			report.RunStatuses, err = waitCapacityTerminalRuns(waveContext, observer, expectedRuns)
		}
		cancelWave()
		if err != nil {
			return report, fmt.Errorf("soak wave %d completion: %w", report.Waves+1, err)
		}
		report.Waves++
		nextWaveAt = time.Now().Add(config.SoakWaveInterval)
	}
	if err = finalizeEvidence(); err != nil {
		return report, err
	}
	report.Phase = "validation"
	if err = validateCapacityReport(report); err != nil {
		return report, err
	}
	report.Phase = "complete"
	return report, nil
}

type capacityAdmissionKind uint8

const (
	capacityAdmissionTask capacityAdmissionKind = iota + 1
	capacityAdmissionConversation
)

// mixedCapacityAdmissionOrder uses smooth weighted round-robin so every prefix
// stays close to the requested ratio while preserving the exact final counts.
// It is a Runner input generator, not a production scheduling policy.
func mixedCapacityAdmissionOrder(tasks, conversations int) []capacityAdmissionKind {
	total := tasks + conversations
	if total <= 0 || tasks < 0 || conversations < 0 {
		return nil
	}
	order := make([]capacityAdmissionKind, 0, total)
	remainingTasks, remainingConversations := tasks, conversations
	taskWeight, conversationWeight := 0, 0
	for len(order) < total {
		taskWeight += tasks
		conversationWeight += conversations
		if remainingTasks > 0 && (remainingConversations == 0 || taskWeight >= conversationWeight) {
			order = append(order, capacityAdmissionTask)
			remainingTasks--
			taskWeight -= total
			continue
		}
		order = append(order, capacityAdmissionConversation)
		remainingConversations--
		conversationWeight -= total
	}
	return order
}

func runCapacityAdmissionJobs(ctx context.Context, workers int, jobs []func() error) error {
	queue := make(chan func() error)
	errorsChannel := make(chan error, 1)
	var group sync.WaitGroup
	for index := 0; index < workers; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for job := range queue {
				if err := job(); err != nil {
					select {
					case errorsChannel <- err:
					default:
					}
				}
			}
		}()
	}
	for _, job := range jobs {
		select {
		case queue <- job:
		case err := <-errorsChannel:
			close(queue)
			group.Wait()
			return err
		case <-ctx.Done():
			close(queue)
			group.Wait()
			return ctx.Err()
		}
	}
	close(queue)
	group.Wait()
	select {
	case err := <-errorsChannel:
		return err
	default:
		return nil
	}
}

func capacityInteractiveAdapter(binding agentsdk.Binding) (modulehttp.Adapter, error) {
	provider, ok := binding.(modulehttp.Provider)
	if !ok {
		return nil, fmt.Errorf("Agent Binding does not expose HTTP adapters")
	}
	for _, adapter := range provider.HTTPAdapters() {
		for _, route := range adapter.Routes() {
			if route.Pattern() == http.MethodPost+" /agent/runs" {
				return adapter, nil
			}
		}
	}
	return nil, fmt.Errorf("Agent Interactive execution adapter is unavailable")
}

func executeCapacityInteractive(ctx context.Context, adapter modulehttp.Adapter, principal modulehost.Principal, index int) error {
	key := fmt.Sprintf("capacity-interactive-%06d", index)
	body, _ := json.Marshal(map[string]any{"message": "capacity", "idempotency_key": key, "external_session_id": "capacity-session"})
	request := httptest.NewRequest(http.MethodPost, "/agent/runs", bytes.NewReader(body)).WithContext(ctx)
	request.Header.Set("Content-Type", "application/json")
	request = request.WithContext(identitysdk.WithRequestIdentity(request.Context(), identitysdk.RequestIdentity{Principal: identitysdk.Principal{
		ContractVersion: identitysdk.PrincipalContextContractVersion, Known: true,
		TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision,
	}}))
	response := httptest.NewRecorder()
	adapter.Handler().ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		return fmt.Errorf("Interactive %s status=%d body=%s", key, response.Code, strings.TrimSpace(response.Body.String()))
	}
	return nil
}

func waitCapacityRunCount(ctx context.Context, observer *capacityObserver, expected int64) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	var last int64
	for {
		var count int64
		if err := observer.database.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+observer.runs).Scan(&count); err != nil {
			if !isCapacityTransientPostgreSQLError(err) {
				return err
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ticker.C:
				continue
			}
		}
		if count == expected {
			return nil
		}
		if count > expected {
			return fmt.Errorf("capacity admitted %d Runs, expected %d", count, expected)
		}
		last = count
		select {
		case <-ctx.Done():
			statuses, _, _ := capacityRunStatuses(context.WithoutCancel(ctx), observer)
			return fmt.Errorf("wait for %d admitted Runs, observed %d statuses=%v: %w", expected, last, statuses, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitCapacityTerminalRuns(ctx context.Context, observer *capacityObserver, expected int64) (map[string]map[string]int64, error) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		statuses, terminal, err := capacityRunStatuses(ctx, observer)
		if err != nil {
			if !isCapacityTransientPostgreSQLError(err) {
				return nil, err
			}
			select {
			case <-ctx.Done():
				return statuses, ctx.Err()
			case <-ticker.C:
				continue
			}
		}
		if terminal == expected {
			return statuses, nil
		}
		select {
		case <-ctx.Done():
			return statuses, fmt.Errorf("wait for %d terminal Runs, observed %d: %w", expected, terminal, ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitCapacityObserverReady(ctx context.Context, observer *capacityObserver, timeout time.Duration) error {
	readyContext, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastErr error
	for {
		pingContext, cancelPing := context.WithTimeout(readyContext, time.Second)
		lastErr = observer.database.PingContext(pingContext)
		cancelPing()
		if lastErr == nil {
			return nil
		}
		if !isCapacityTransientPostgreSQLError(lastErr) {
			return lastErr
		}
		select {
		case <-readyContext.Done():
			return fmt.Errorf("capacity observer did not reconnect: %w", errors.Join(lastErr, readyContext.Err()))
		case <-ticker.C:
		}
	}
}

func waitCapacityBacklogs(ctx context.Context, observer *capacityObserver) error {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	var lastOutbox, lastReconciliation int64
	for {
		outbox, reconciliation, err := observer.backlogs(ctx)
		if err == nil {
			lastOutbox, lastReconciliation = outbox, reconciliation
			if outbox == 0 && reconciliation == 0 {
				return nil
			}
		} else if !isCapacityTransientPostgreSQLError(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for recovery backlogs to settle: outbox=%d reconciliation=%d: %w", lastOutbox, lastReconciliation, ctx.Err())
		case <-ticker.C:
		}
	}
}

func isCapacityTransientPostgreSQLError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return strings.HasPrefix(postgresError.Code, "08") || postgresError.Code == "57P01" || postgresError.Code == "57P02" || postgresError.Code == "57P03"
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "connection reset") || strings.Contains(message, "broken pipe") || strings.Contains(message, "connection refused") || strings.Contains(message, "server closed the connection")
}

func capacityRunStatuses(ctx context.Context, observer *capacityObserver) (map[string]map[string]int64, int64, error) {
	rows, err := observer.database.QueryContext(ctx, "SELECT run_kind,status,COUNT(*) FROM "+observer.runs+" GROUP BY run_kind,status")
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	statuses := make(map[string]map[string]int64)
	var terminal int64
	for rows.Next() {
		var kind, status string
		var count int64
		if err = rows.Scan(&kind, &status, &count); err != nil {
			return nil, 0, err
		}
		if statuses[kind] == nil {
			statuses[kind] = make(map[string]int64)
		}
		statuses[kind][status] = count
		if status == "completed" || status == "succeeded" || status == "failed" || status == "cancelled" || status == "handed_off" {
			terminal += count
		}
	}
	return statuses, terminal, rows.Err()
}

func interactiveQueueLatency(ctx context.Context, observer *capacityObserver, model *controlledCapacityModel) (durationSLI, error) {
	_, starts := model.snapshot()
	rows, err := observer.database.QueryContext(ctx, "SELECT idempotency_key,created_at FROM "+observer.runs+" WHERE run_kind='interactive'")
	if err != nil {
		return durationSLI{}, err
	}
	defer rows.Close()
	durations := make([]time.Duration, 0, len(starts))
	for rows.Next() {
		var key string
		var createdAt int64
		if err = rows.Scan(&key, &createdAt); err != nil {
			return durationSLI{}, err
		}
		startedAt, found := starts[key]
		if !found {
			return durationSLI{}, fmt.Errorf("Interactive provider start missing for idempotency key %q", key)
		}
		durations = append(durations, startedAt.Sub(time.UnixMilli(createdAt)))
	}
	if err = rows.Err(); err != nil {
		return durationSLI{}, err
	}
	return durationPercentiles(durations), nil
}

func durationPercentiles(values []time.Duration) durationSLI {
	if len(values) == 0 {
		return durationSLI{}
	}
	sorted := append([]time.Duration(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	value := func(percentile float64) float64 {
		index := int(float64(len(sorted)-1) * percentile)
		return float64(sorted[index]) / float64(time.Millisecond)
	}
	return durationSLI{Samples: len(sorted), P50MS: value(.50), P95MS: value(.95), P99MS: value(.99), MaxMS: value(1)}
}

func loadCapacityIntegrity(ctx context.Context, observer *capacityObserver, report *mixedLoadCapacityReport, taskHost *capacityTaskHost, interactiveHost *capacityInteractiveHost) error {
	report.WorkflowCompletions = taskHost.completions.Load()
	if err := observer.database.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+observer.effects).Scan(&report.EffectCount); err != nil {
		return err
	}
	if err := observer.database.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+observer.effects+" WHERE settled_at=0").Scan(&report.UnsettledEffects); err != nil {
		return err
	}
	if err := observer.database.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+observer.runs+" WHERE status IN ('pending','running','queued') AND (lease_owner<>kernel_lease_owner OR fencing_token<>kernel_fencing_token)").Scan(&report.DuplicateClaims); err != nil {
		return err
	}
	if err := observer.database.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+observer.runs+" WHERE NOT ((run_kind='task' AND status='succeeded') OR (run_kind IN ('conversation','interactive') AND status='completed'))").Scan(&report.LostRuns); err != nil {
		return err
	}
	if err := observer.database.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+observer.runs+" WHERE status IN ('pending','running','queued') AND lease_owner<>'' AND lease_expires_at<=CAST(EXTRACT(EPOCH FROM clock_timestamp())*1000 AS BIGINT)").Scan(&report.StaleLeases); err != nil {
		return err
	}
	report.UnexpectedBusinessEffects = taskHost.unexpectedEffects.Load() + interactiveHost.unexpectedEffects.Load()
	var err error
	if report.TableBytes, report.IndexBytes, err = observer.relationBytes(ctx); err != nil {
		return err
	}
	if report.OutboxBacklog, report.ReconciliationBacklog, err = observer.backlogs(ctx); err != nil {
		return err
	}
	return nil
}

func (observer *capacityObserver) backlogs(ctx context.Context) (outbox, reconciliation int64, err error) {
	if observer == nil || observer.database == nil || observer.schema == "" {
		return 0, 0, fmt.Errorf("capacity backlog observer is unavailable")
	}
	if err = observer.database.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+observer.schema+`."_agent_run_outbox" WHERE delivered_at IS NULL`).Scan(&outbox); err != nil {
		return 0, 0, err
	}
	err = observer.database.QueryRowContext(ctx, "SELECT (SELECT COUNT(*) FROM "+observer.runs+" WHERE (kernel_status='waiting' AND kernel_wait_state='reconciliation') OR task_reconciliation_required=true) + (SELECT COUNT(*) FROM "+observer.effects+" WHERE status='uncertain')").Scan(&reconciliation)
	return outbox, reconciliation, err
}

func (observer *capacityObserver) relationBytes(ctx context.Context) (tableBytes, indexBytes int64, err error) {
	if observer == nil || observer.database == nil || observer.schema == "" {
		return 0, 0, fmt.Errorf("capacity relation observer is unavailable")
	}
	err = observer.database.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(pg_relation_size(c.oid)),0)::bigint,
		COALESCE(SUM(pg_indexes_size(c.oid)),0)::bigint
	FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace
	WHERE n.nspname=$1 AND c.relkind='r'`, observer.schema).Scan(&tableBytes, &indexBytes)
	return tableBytes, indexBytes, err
}

func validateCapacityReport(report mixedLoadCapacityReport) error {
	expected := map[string]struct {
		status string
		count  int64
	}{
		"task":         {status: "succeeded", count: int64(report.Counts.Task)},
		"conversation": {status: "completed", count: int64(report.Counts.Conversation)},
		"interactive":  {status: "completed", count: int64(report.Counts.Interactive)},
	}
	for kind, expectation := range expected {
		if report.RunStatuses[kind][expectation.status] != expectation.count {
			return fmt.Errorf("%s %s=%d want=%d", kind, expectation.status, report.RunStatuses[kind][expectation.status], expectation.count)
		}
		if report.ProviderStarts[kind] != expectation.count {
			return fmt.Errorf("%s provider starts=%d want=%d", kind, report.ProviderStarts[kind], expectation.count)
		}
	}
	if report.Lanes.GeneralWorkers != report.Config.Workers-1 || report.Lanes.ReservedInteractiveWorkers != 1 || report.Lanes.TaskModelEffectCapacity != report.Config.Workers || report.Lanes.InteractiveModelEffectCapacity != report.Config.Workers {
		return fmt.Errorf("runtime lane topology is invalid: %+v", report.Lanes)
	}
	if report.Counts.Interactive > 0 && !report.InteractiveStartedWhileGeneralBlocked {
		return fmt.Errorf("Interactive execution did not start while General lane was saturated")
	}
	totalRuns := report.Counts.Task + report.Counts.Conversation + report.Counts.Interactive
	if report.SuccessfulClaimCandidateRows < int64(totalRuns) || report.ClaimCandidateStatements < report.SuccessfulClaimCandidateRows {
		return fmt.Errorf("claim evidence is incomplete: candidate_statements=%d successful_rows=%d runs=%d", report.ClaimCandidateStatements, report.SuccessfulClaimCandidateRows, totalRuns)
	}
	queryErrorsInvalid := (!report.Config.ExpectedInterruption && report.QueryErrors != 0) || (report.Config.ExpectedInterruption && report.QueryErrors == 0)
	interactiveErrorsInvalid := !report.Config.ExpectedInterruption && report.InteractiveRequestErrors != 0
	if queryErrorsInvalid || interactiveErrorsInvalid || report.DuplicateClaims != 0 || report.LostRuns != 0 || report.StaleLeases != 0 || report.UnsettledEffects != 0 || report.UnexpectedBusinessEffects != 0 || report.OutboxBacklog != 0 || report.ReconciliationBacklog != 0 {
		return fmt.Errorf("capacity integrity failed: query_errors=%d interactive_request_errors=%d duplicate_claims=%d lost_runs=%d stale_leases=%d unsettled_effects=%d unexpected_business_effects=%d outbox_backlog=%d reconciliation_backlog=%d",
			report.QueryErrors, report.InteractiveRequestErrors, report.DuplicateClaims, report.LostRuns, report.StaleLeases, report.UnsettledEffects, report.UnexpectedBusinessEffects, report.OutboxBacklog, report.ReconciliationBacklog)
	}
	if report.WorkflowCompletions != int64(report.Counts.Task) {
		return fmt.Errorf("workflow completion callbacks=%d want=%d", report.WorkflowCompletions, report.Counts.Task)
	}
	if report.InteractiveQueueToExecution.Samples != report.Counts.Interactive || report.ClaimLatency.Samples == 0 {
		return fmt.Errorf("capacity latency evidence is incomplete")
	}
	if (!report.Config.ExpectedInterruption && (report.Locks.SamplerErrors != 0 || report.SoakSamplerErrors != 0)) || report.Pool.InUseAtEnd != 0 || !report.Resources.Bounded {
		return fmt.Errorf("capacity resources did not settle: locks=%+v pool=%+v resources=%+v", report.Locks, report.Pool, report.Resources)
	}
	return nil
}

func capacityBuildIdentity() (string, bool) {
	if commit := strings.TrimSpace(os.Getenv("AGENT_CAPACITY_SOURCE_COMMIT")); commit != "" {
		return commit, strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_CAPACITY_SOURCE_MODIFIED")), "true")
	}
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown", false
	}
	commit := "unknown"
	modified := false
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			commit = setting.Value
		case "vcs.modified":
			modified = setting.Value == "true"
		}
	}
	return commit, modified
}

func writeCapacityEvidence(path string, report mixedLoadCapacityReport) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return os.WriteFile(path, raw, 0o644)
}
