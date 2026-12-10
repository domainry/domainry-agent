//go:build recovery

package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	sdkpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	agentpersistence "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	"github.com/domainry/domainry-agent/internal/testsupport/databasetest"
	agentserver "github.com/domainry/domainry-agent/internal/transport/http/saas"
	agentmodule "github.com/domainry/domainry-agent/module"
	workerplatform "github.com/domainry/domainry-foundation/worker"
)

const recoveryProcessTimeout = 20 * time.Second
const recoveryProcessDiagnosticBytes = 32 << 10

type recoveryDrillAgentProcess struct {
	command *exec.Cmd
	done    chan error
	log     *os.File
	logPath string
	closed  atomic.Bool
}

func startRecoveryDrillAgentProcess(binary, projectRoot, address string, environment []string, logPath string) (*recoveryDrillAgentProcess, error) {
	command := exec.Command(binary)
	command.Dir = projectRoot
	command.Env = append(append([]string(nil), environment...), "AGENT_SAAS_ADDRESS="+address)
	return startRecoveryDrillProcess(command, logPath)
}

func startRecoveryDrillProcess(command *exec.Cmd, logPath string) (*recoveryDrillAgentProcess, error) {
	if command == nil {
		return nil, fmt.Errorf("recovery drill command is required")
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open recovery drill Agent log: %w", err)
	}
	command.Stdout, command.Stderr = logFile, logFile
	if err = command.Start(); err != nil {
		return nil, errors.Join(fmt.Errorf("start recovery drill Agent process: %w", err), logFile.Close())
	}
	process := &recoveryDrillAgentProcess{command: command, done: make(chan error, 1), log: logFile, logPath: logPath}
	go func() { process.done <- command.Wait() }()
	return process, nil
}

func (process *recoveryDrillAgentProcess) waitReady(ctx context.Context, baseURL, apiKey string) error {
	if process == nil || process.command == nil {
		return fmt.Errorf("recovery drill Agent process is unavailable")
	}
	client := &http.Client{Timeout: 500 * time.Millisecond}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/readyz", nil)
		if err != nil {
			return fmt.Errorf("build recovery drill readiness request: %w", err)
		}
		request.Header.Set("Authorization", "Bearer "+apiKey)
		response, requestErr := client.Do(request)
		if requestErr == nil {
			closeErr := response.Body.Close()
			if response.StatusCode == http.StatusOK {
				return closeErr
			}
			if closeErr != nil {
				return fmt.Errorf("close recovery drill readiness response: %w", closeErr)
			}
		}
		select {
		case exitErr := <-process.done:
			process.done <- exitErr
			logTail, logErr := recoveryDrillLogTail(process.logPath, recoveryProcessDiagnosticBytes)
			return fmt.Errorf("recovery drill Agent exited before readiness; log=%s log_error=%v: %w\n%s", process.logPath, logErr, exitErr, logTail)
		case <-ctx.Done():
			logTail, logErr := recoveryDrillLogTail(process.logPath, recoveryProcessDiagnosticBytes)
			return fmt.Errorf("wait for recovery drill Agent readiness; log=%s log_error=%v: %w\n%s", process.logPath, logErr, ctx.Err(), logTail)
		case <-ticker.C:
		}
	}
}

func (process *recoveryDrillAgentProcess) kill(ctx context.Context) error {
	if process == nil || process.closed.Swap(true) {
		return nil
	}
	signalErr := process.command.Process.Kill()
	var waitErr error
	select {
	case waitErr = <-process.done:
	case <-ctx.Done():
		waitErr = fmt.Errorf("wait for killed recovery drill Agent: %w", ctx.Err())
	}
	var exitFailure *exec.ExitError
	if errors.As(waitErr, &exitFailure) {
		waitErr = nil
	}
	return errors.Join(signalErr, waitErr, process.log.Close())
}

func (process *recoveryDrillAgentProcess) stop(ctx context.Context) error {
	if process == nil || process.closed.Swap(true) {
		return nil
	}
	signalErr := process.command.Process.Signal(os.Interrupt)
	var waitErr error
	select {
	case waitErr = <-process.done:
	case <-ctx.Done():
		killErr := process.command.Process.Kill()
		waitErr = errors.Join(fmt.Errorf("wait for graceful recovery drill Agent stop: %w", ctx.Err()), killErr, <-process.done)
	}
	return errors.Join(signalErr, waitErr, process.log.Close())
}

func (process *recoveryDrillAgentProcess) wait(ctx context.Context) error {
	if process == nil || process.closed.Load() {
		return nil
	}
	select {
	case waitErr := <-process.done:
		if process.closed.Swap(true) {
			return waitErr
		}
		return errors.Join(waitErr, process.log.Close())
	case <-ctx.Done():
		return fmt.Errorf("wait for recovery drill process: %w", ctx.Err())
	}
}

func recoveryDrillLogTail(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open recovery drill log tail: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat recovery drill log tail: %w", err)
	}
	if limit <= 0 {
		return nil, fmt.Errorf("recovery drill log tail limit must be positive")
	}
	start := max(int64(0), info.Size()-limit)
	buffer := make([]byte, info.Size()-start)
	if _, err = file.ReadAt(buffer, start); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read recovery drill log tail: %w", err)
	}
	return buffer, nil
}

type recoveryDrillModel struct {
	firstEntered   chan struct{}
	releaseFirst   chan struct{}
	firstResponded chan struct{}
	completionHeld chan struct{}
	releaseFinish  chan struct{}
	firstContent   string
	nextContent    string
	calls          atomic.Int32
	mu             sync.Mutex
	idempotency    []string
	serveErr       error
}

func newRecoveryDrillModel() *recoveryDrillModel {
	return &recoveryDrillModel{
		firstEntered: make(chan struct{}), releaseFirst: make(chan struct{}), firstResponded: make(chan struct{}),
		firstContent: "First attempt output must be discarded.", nextContent: "Recovered on a new attempt.",
	}
}

func newSettledRecoveryDrillModel() *recoveryDrillModel {
	model := newRecoveryDrillModel()
	model.firstContent = "Settled receipt restored without provider replay."
	model.nextContent = "Unexpected provider replay."
	model.completionHeld = make(chan struct{})
	model.releaseFinish = make(chan struct{})
	return model
}

func (model *recoveryDrillModel) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	call := model.calls.Add(1)
	key := strings.TrimSpace(request.Header.Get("Idempotency-Key"))
	model.mu.Lock()
	model.idempotency = append(model.idempotency, key)
	model.mu.Unlock()
	if call == 1 {
		close(model.firstEntered)
		select {
		case <-model.releaseFirst:
		case <-request.Context().Done():
			return
		}
	}
	content := model.nextContent
	if call == 1 {
		content = model.firstContent
	}
	response.Header().Set("Content-Type", "text/event-stream")
	if _, err := fmt.Fprintf(response, "data: {\"model\":\"recovery-fixture\",\"choices\":[{\"index\":0,\"delta\":{\"content\":%q}}]}\n\n", content); err != nil {
		model.recordServeError(fmt.Errorf("write recovery drill content delta: %w", err))
		return
	}
	if flusher, ok := response.(http.Flusher); ok {
		flusher.Flush()
	}
	if call == 1 && model.completionHeld != nil && model.releaseFinish != nil {
		close(model.completionHeld)
		select {
		case <-model.releaseFinish:
		case <-request.Context().Done():
			return
		}
	}
	if _, err := fmt.Fprint(response, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":3,\"completion_tokens\":4}}\n\ndata: [DONE]\n\n"); err != nil {
		model.recordServeError(fmt.Errorf("write recovery drill completion: %w", err))
		return
	}
	if flusher, ok := response.(http.Flusher); ok {
		flusher.Flush()
	}
	if call == 1 {
		close(model.firstResponded)
	}
}

func (model *recoveryDrillModel) idempotencyKeys() []string {
	model.mu.Lock()
	defer model.mu.Unlock()
	return append([]string(nil), model.idempotency...)
}

func (model *recoveryDrillModel) recordServeError(err error) {
	if err == nil {
		return
	}
	model.mu.Lock()
	defer model.mu.Unlock()
	model.serveErr = errors.Join(model.serveErr, err)
}

func (model *recoveryDrillModel) serveError() error {
	model.mu.Lock()
	defer model.mu.Unlock()
	return model.serveErr
}

type recoveryDrillDurableState struct {
	KernelRevision  int64  `json:"kernel_revision"`
	ProductAttempt  int64  `json:"product_attempt"`
	Fence           int64  `json:"fence"`
	LeaseOwner      string `json:"lease_owner"`
	ProductStatus   string `json:"product_status"`
	KernelStatus    string `json:"kernel_status"`
	JournalRows     int64  `json:"journal_rows"`
	ExecutingEffect int64  `json:"executing_effects"`
	SettledEffect   int64  `json:"settled_effects"`
}

type recoveryDrillModelEffectState struct {
	RunAttempt       int64  `json:"run_attempt"`
	ModelAttempt     int64  `json:"model_attempt"`
	Status           string `json:"status"`
	FailureCode      string `json:"failure_code,omitempty"`
	ProviderAttempts int64  `json:"provider_attempts"`
	ReceiptPresent   bool   `json:"receipt_present"`
}

type recoveryDrillLogSummary struct {
	Name     string `json:"name"`
	Bytes    int    `json:"bytes"`
	Errors   int    `json:"error_entries"`
	Warnings int    `json:"warning_entries"`
	SHA256   string `json:"sha256"`
}

type recoveryDrillEvidence struct {
	SchemaVersion            int                             `json:"schema_version"`
	Status                   string                          `json:"status"`
	GeneratedAt              time.Time                       `json:"generated_at"`
	DurationMilliseconds     int64                           `json:"duration_ms"`
	PostgreSQLVersion        string                          `json:"postgresql_version"`
	SingleServiceSequential  bool                            `json:"single_service_sequential"`
	SameAddress              bool                            `json:"same_address"`
	SameDatabaseSchema       bool                            `json:"same_database_schema"`
	BeforeKill               recoveryDrillDurableState       `json:"before_kill"`
	AfterKill                recoveryDrillDurableState       `json:"after_kill"`
	AfterRecovery            recoveryDrillDurableState       `json:"after_recovery"`
	ProviderCalls            int                             `json:"provider_calls"`
	DistinctAttemptKeys      bool                            `json:"distinct_attempt_keys"`
	IdempotencyKeySHA256     []string                        `json:"idempotency_key_sha256"`
	ModelEffects             []recoveryDrillModelEffectState `json:"model_effects"`
	StaleFenceRowsAffected   int64                           `json:"stale_fence_rows_affected"`
	ConversationMessageCount int                             `json:"conversation_message_count"`
	Logs                     []recoveryDrillLogSummary       `json:"log_summaries"`
}

type recoverySettledModelEvidence struct {
	SchemaVersion            int                             `json:"schema_version"`
	Status                   string                          `json:"status"`
	GeneratedAt              time.Time                       `json:"generated_at"`
	DurationMilliseconds     int64                           `json:"duration_ms"`
	PostgreSQLVersion        string                          `json:"postgresql_version"`
	SingleServiceSequential  bool                            `json:"single_service_sequential"`
	SameAddress              bool                            `json:"same_address"`
	SameDatabaseSchema       bool                            `json:"same_database_schema"`
	BeforeKill               recoveryDrillDurableState       `json:"before_kill"`
	AfterKill                recoveryDrillDurableState       `json:"after_kill"`
	AfterRecovery            recoveryDrillDurableState       `json:"after_recovery"`
	TerminalBeforeKill       bool                            `json:"terminal_before_kill"`
	TerminalAfterKill        bool                            `json:"terminal_after_kill"`
	ProviderCalls            int                             `json:"provider_calls"`
	ReusedSettledReceipt     bool                            `json:"reused_settled_receipt"`
	IdempotencyKeySHA256     string                          `json:"idempotency_key_sha256"`
	ModelEffects             []recoveryDrillModelEffectState `json:"model_effects"`
	StaleFenceRowsAffected   int64                           `json:"stale_fence_rows_affected"`
	ConversationMessageCount int                             `json:"conversation_message_count"`
	Logs                     []recoveryDrillLogSummary       `json:"log_summaries"`
}

type recoveryRevokedModelEvidence struct {
	SchemaVersion           int                             `json:"schema_version"`
	Status                  string                          `json:"status"`
	GeneratedAt             time.Time                       `json:"generated_at"`
	DurationMilliseconds    int64                           `json:"duration_ms"`
	PostgreSQLVersion       string                          `json:"postgresql_version"`
	SingleServiceSequential bool                            `json:"single_service_sequential"`
	SameAddress             bool                            `json:"same_address"`
	SameDatabaseSchema      bool                            `json:"same_database_schema"`
	BeforeKill              recoveryDrillDurableState       `json:"before_kill"`
	AfterKill               recoveryDrillDurableState       `json:"after_kill"`
	AfterRecovery           recoveryDrillDurableState       `json:"after_recovery"`
	TerminalErrorCode       string                          `json:"terminal_error_code"`
	ProviderCalls           int                             `json:"provider_calls"`
	ModelEffects            []recoveryDrillModelEffectState `json:"model_effects"`
	StaleFenceRowsAffected  int64                           `json:"stale_fence_rows_affected"`
	Logs                    []recoveryDrillLogSummary       `json:"log_summaries"`
}

type recoveryWriteDrillEvidence struct {
	SchemaVersion            int                       `json:"schema_version"`
	Status                   string                    `json:"status"`
	GeneratedAt              time.Time                 `json:"generated_at"`
	DurationMilliseconds     int64                     `json:"duration_ms"`
	PostgreSQLVersion        string                    `json:"postgresql_version"`
	SingleServiceSequential  bool                      `json:"single_service_sequential"`
	SameAddress              bool                      `json:"same_address"`
	SameDatabaseSchema       bool                      `json:"same_database_schema"`
	BeforeKill               recoveryDrillDurableState `json:"before_kill"`
	AfterKill                recoveryDrillDurableState `json:"after_kill"`
	AfterRecovery            recoveryDrillDurableState `json:"after_recovery"`
	BeforeKillWriteExecuting int                       `json:"before_kill_write_executing"`
	BeforeKillWriteSettled   int                       `json:"before_kill_write_settled"`
	AfterKillWriteExecuting  int                       `json:"after_kill_write_executing"`
	AfterKillWriteSettled    int                       `json:"after_kill_write_settled"`
	ExternalWriteCalls       int                       `json:"external_write_calls"`
	ReconcileCalls           int                       `json:"reconcile_calls"`
	StableIdempotencyKey     bool                      `json:"stable_idempotency_key"`
	IdempotencyKeySHA256     string                    `json:"idempotency_key_sha256"`
	WriteEffectCount         int                       `json:"write_effect_count"`
	ConversationMessages     int                       `json:"conversation_message_count"`
	Logs                     []recoveryDrillLogSummary `json:"log_summaries"`
}

type recoveryProjectionState struct {
	KernelRevision int64 `json:"kernel_revision"`
	JournalRows    int   `json:"journal_rows"`
	ProjectionRows int   `json:"projection_rows"`
}

type recoveryProjectionEvidence struct {
	SchemaVersion        int                       `json:"schema_version"`
	Status               string                    `json:"status"`
	GeneratedAt          time.Time                 `json:"generated_at"`
	DurationMilliseconds int64                     `json:"duration_ms"`
	PostgreSQLVersion    string                    `json:"postgresql_version"`
	AtomicTransaction    bool                      `json:"atomic_transaction"`
	BeforeCrash          recoveryProjectionState   `json:"before_crash"`
	AfterCrash           recoveryProjectionState   `json:"after_crash"`
	AfterRetry           recoveryProjectionState   `json:"after_retry"`
	CrashProcessReaped   bool                      `json:"crash_process_reaped"`
	Logs                 []recoveryDrillLogSummary `json:"log_summaries"`
}

type recoveryBatchStageState struct {
	KernelRevision   int64 `json:"kernel_revision"`
	Prepared         int   `json:"prepared_effects"`
	Executing        int   `json:"executing_effects"`
	Succeeded        int   `json:"succeeded_effects"`
	DispatchRows     int   `json:"dispatch_journal_rows"`
	StartedRows      int   `json:"started_journal_rows"`
	SettledRows      int   `json:"settled_journal_rows"`
	ExecuteBatches   int   `json:"execute_batch_calls"`
	ReconcileBatches int   `json:"reconcile_batch_calls"`
	ExternalReceipts int   `json:"external_receipts"`
}

type recoveryBatchStageEvidence struct {
	Stage         string                  `json:"stage"`
	BeforeCrash   recoveryBatchStageState `json:"before_crash"`
	AfterCrash    recoveryBatchStageState `json:"after_crash"`
	AfterRecovery recoveryBatchStageState `json:"after_recovery"`
	BeforeLog     recoveryDrillLogSummary `json:"before_log"`
	AfterLog      recoveryDrillLogSummary `json:"after_log"`
}

type recoveryBatchEvidence struct {
	SchemaVersion           int                          `json:"schema_version"`
	Status                  string                       `json:"status"`
	GeneratedAt             time.Time                    `json:"generated_at"`
	DurationMilliseconds    int64                        `json:"duration_ms"`
	PostgreSQLVersion       string                       `json:"postgresql_version"`
	BatchSize               int                          `json:"batch_size"`
	SingleServiceSequential bool                         `json:"single_service_sequential"`
	Stages                  []recoveryBatchStageEvidence `json:"stages"`
}

func summarizeRecoveryDrillLog(name, path string) (recoveryDrillLogSummary, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return recoveryDrillLogSummary{}, fmt.Errorf("read recovery drill %s log: %w", name, err)
	}
	digest := sha256.Sum256(raw)
	return recoveryDrillLogSummary{
		Name: name, Bytes: len(raw), Errors: strings.Count(string(raw), `"level":"error"`),
		Warnings: strings.Count(string(raw), `"level":"warn"`), SHA256: hex.EncodeToString(digest[:]),
	}, nil
}

func writeRecoveryDrillEvidence(path string, evidence any) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve recovery drill evidence path: %w", err)
	}
	parent := filepath.Dir(absolute)
	info, err := os.Stat(parent)
	if err != nil {
		return fmt.Errorf("stat recovery drill evidence parent: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("recovery drill evidence parent is not a directory: %s", parent)
	}
	raw, err := json.MarshalIndent(evidence, "", "  ")
	if err != nil {
		return fmt.Errorf("encode recovery drill evidence: %w", err)
	}
	raw = append(raw, '\n')
	if err = os.WriteFile(absolute, raw, 0o644); err != nil {
		return fmt.Errorf("write recovery drill evidence: %w", err)
	}
	return nil
}

func buildRecoveryDrillAgent(t *testing.T) (string, string) {
	t.Helper()
	projectRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	binary := filepath.Join(t.TempDir(), "domainry-agent-recovery-drill")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "./cmd/domainry-agent")
	build.Dir = projectRoot
	build.Env = append(os.Environ(), "GOWORK=off")
	if output, buildErr := build.CombinedOutput(); buildErr != nil {
		t.Fatalf("build recovery drill Agent: %v\n%s", buildErr, output)
	}
	return projectRoot, binary
}

func recoveryDrillAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err = listener.Close(); err != nil {
		t.Fatal(err)
	}
	return address
}

func waitForRecoveryDrillAdmissionClosed(ctx context.Context, baseURL, apiKey string) error {
	client := &http.Client{Timeout: 250 * time.Millisecond}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/agent/v1/descriptor", nil)
		if err != nil {
			return fmt.Errorf("build recovery drill admission probe: %w", err)
		}
		request.Header.Set("Authorization", "Bearer "+apiKey)
		response, requestErr := client.Do(request)
		if requestErr == nil {
			closeErr := response.Body.Close()
			if response.StatusCode == http.StatusServiceUnavailable && response.Header.Get("Retry-After") != "" {
				return closeErr
			}
			if closeErr != nil {
				return fmt.Errorf("close recovery drill admission response: %w", closeErr)
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for recovery drill admission close: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func readRecoveryDrillDurableState(ctx context.Context, database *sql.DB, schema, runID string) (recoveryDrillDurableState, error) {
	var state recoveryDrillDurableState
	runs := qualifiedRecoveryDrillTable(schema, "_agent_runs")
	journal := qualifiedRecoveryDrillTable(schema, "_agent_run_journal")
	effects := qualifiedRecoveryDrillTable(schema, "_agent_run_effects")
	statement := "SELECT r.kernel_revision,r.conversation_attempt,r.fencing_token,r.lease_owner,r.status,r.kernel_status," +
		"(SELECT COUNT(*) FROM " + journal + " j WHERE j.run_namespace='conversation' AND j.run_id=r.run_id)," +
		"(SELECT COUNT(*) FROM " + effects + " e WHERE e.run_namespace='conversation' AND e.run_id=r.run_id AND e.status='executing')," +
		"(SELECT COUNT(*) FROM " + effects + " e WHERE e.run_namespace='conversation' AND e.run_id=r.run_id AND e.status IN ('succeeded','failed','cancelled','uncertain')) " +
		"FROM " + runs + " r WHERE r.run_kind='conversation' AND r.run_id=$1"
	err := database.QueryRowContext(ctx, statement, runID).Scan(
		&state.KernelRevision, &state.ProductAttempt, &state.Fence, &state.LeaseOwner, &state.ProductStatus, &state.KernelStatus,
		&state.JournalRows, &state.ExecutingEffect, &state.SettledEffect,
	)
	if err != nil {
		return state, fmt.Errorf("read recovery drill durable state: %w", err)
	}
	return state, nil
}

func readRecoveryDrillModelEffects(ctx context.Context, database *sql.DB, schema, runID string) (states []recoveryDrillModelEffectState, returnErr error) {
	effects := qualifiedRecoveryDrillTable(schema, "_agent_run_effects")
	rows, err := database.QueryContext(ctx, "SELECT operation_run_attempt,operation_attempt,status,failure_code,usage_model_attempts,result_json IS NOT NULL FROM "+effects+" WHERE run_namespace='conversation' AND run_id=$1 AND effect_kind='model' ORDER BY operation_run_attempt,operation_attempt", runID)
	if err != nil {
		return nil, fmt.Errorf("read recovery drill Model Effects: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close recovery drill Model Effect rows: %w", closeErr))
		}
	}()
	for rows.Next() {
		var state recoveryDrillModelEffectState
		var failureCode sql.NullString
		if err = rows.Scan(&state.RunAttempt, &state.ModelAttempt, &state.Status, &failureCode, &state.ProviderAttempts, &state.ReceiptPresent); err != nil {
			return nil, fmt.Errorf("scan recovery drill Model Effect: %w", err)
		}
		state.FailureCode = failureCode.String
		states = append(states, state)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recovery drill Model Effects: %w", err)
	}
	return states, nil
}

func qualifiedRecoveryDrillTable(schema, table string) string {
	return `"` + strings.ReplaceAll(schema, `"`, `""`) + `"."` + strings.ReplaceAll(table, `"`, `""`) + `"`
}

func waitForRecoveryDrillTableLock(ctx context.Context, database *sql.DB, schema, table string) error {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	pattern := "%" + schema + "%" + table + "%"
	for {
		var waiters int
		err := database.QueryRowContext(ctx, "SELECT COUNT(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND query LIKE $1", pattern).Scan(&waiters)
		if err != nil {
			return fmt.Errorf("sample recovery drill PostgreSQL lock wait: %w", err)
		}
		if waiters > 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for recovery drill settlement lock: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForRecoveryDrillLock(ctx context.Context, database *sql.DB, schema string) error {
	return waitForRecoveryDrillTableLock(ctx, database, schema, "_agent_runs")
}

func recoveryDrillAgentEnvironment(postgresql *databasetest.PostgreSQL, identityEndpoint, identityIssuer, modelEndpoint string) []string {
	environment := make([]string, 0, 32)
	for _, key := range []string{"PATH", "TMPDIR", "LANG", "LC_ALL", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR"} {
		if value := os.Getenv(key); value != "" {
			environment = append(environment, key+"="+value)
		}
	}
	return append(environment,
		"AGENT_SAAS_DB_DRIVER=postgres",
		"AGENT_SAAS_DB_DSN="+postgresql.DSN(),
		"AGENT_SAAS_DB_SCHEMA="+postgresql.Schema(),
		"AGENT_SAAS_RUNTIME_ID=runtime",
		"AGENT_SAAS_API_KEY=recovery-agent-key",
		"AGENT_SAAS_OPERATIONS_ACCESS_TOKEN=recovery-operations-key",
		"AGENT_CONVERSATION_WORKERS=1",
		"AGENT_CONVERSATION_RUN_TIMEOUT=1m",
		"AGENT_CONVERSATION_EXTERNAL_CALL_TIMEOUT=30s",
		"AGENT_CONVERSATION_PROVIDER=gateway",
		"AGENT_CONVERSATION_PROTOCOL=chat_completions",
		"AGENT_CONVERSATION_CHAT_MAX_OUTPUT_TOKENS_FIELD=max_tokens",
		"AGENT_CONVERSATION_MODEL=recovery-fixture",
		"AGENT_PROVIDER_API_KEY=recovery-model-key",
		"AGENT_CONVERSATION_BASE_URL="+modelEndpoint,
		"IDENTITY_ENDPOINT="+identityEndpoint,
		"IDENTITY_TENANT_ID=tenant",
		"IDENTITY_AUDIENCE=agent-runtime",
		"IDENTITY_ISSUER="+identityIssuer,
		"IDENTITY_SERVICE_ACCESS_TOKEN=identity-service-key",
		"DOMAINRY_SERVICE_VERSION=recovery-drill",
		"OTEL_SDK_DISABLED=true",
	)
}

func waitForRecoveryDrillTerminal(ctx context.Context, service agentsdk.ConversationService, conversationID, runID string, authority agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		run, err := service.Run(ctx, conversationID, runID, authority)
		if err != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("read recovery drill Run: %w", err)
		}
		if run.Terminal() {
			return run, nil
		}
		select {
		case <-ctx.Done():
			return agentsdk.ConversationRun{}, fmt.Errorf("wait for recovery drill Run terminal state: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func waitForRecoveryDrillDurableTerminal(ctx context.Context, database *sql.DB, schema, runID string) (recoveryDrillDurableState, string, error) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	runs := qualifiedRecoveryDrillTable(schema, "_agent_runs")
	for {
		state, err := readRecoveryDrillDurableState(ctx, database, schema, runID)
		if err != nil {
			return recoveryDrillDurableState{}, "", err
		}
		if state.ProductStatus == "completed" || state.ProductStatus == "failed" || state.ProductStatus == "cancelled" {
			var code string
			if err = database.QueryRowContext(ctx, "SELECT conversation_error_code FROM "+runs+" WHERE run_kind='conversation' AND run_id=$1", runID).Scan(&code); err != nil {
				return recoveryDrillDurableState{}, "", fmt.Errorf("read recovery drill terminal error code: %w", err)
			}
			return state, code, nil
		}
		select {
		case <-ctx.Done():
			return recoveryDrillDurableState{}, "", fmt.Errorf("wait for recovery drill durable terminal state: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestStandaloneAgentStartsNewModelAttemptAfterSIGKILLBeforeSettlement(t *testing.T) {
	startedAt := time.Now().UTC()
	postgresql := databasetest.OpenPostgreSQL(t)
	identity := configureIdentityFixture(t)
	_ = identity
	modelState := newRecoveryDrillModel()
	modelServer := httptest.NewServer(modelState)
	defer modelServer.Close()

	projectRoot, binary := buildRecoveryDrillAgent(t)
	address := recoveryDrillAddress(t)
	baseURL := "http://" + address
	identityEndpoint, identityIssuer := os.Getenv("IDENTITY_ENDPOINT"), os.Getenv("IDENTITY_ISSUER")
	environment := recoveryDrillAgentEnvironment(postgresql, identityEndpoint, identityIssuer, modelServer.URL)

	first, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-before-kill.log"))
	if err != nil {
		t.Fatal(err)
	}
	firstCleanup := true
	t.Cleanup(func() {
		if firstCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := first.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup first recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = first.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}

	binding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-agent-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	service := binding.(agentsdk.ConversationBinding).Conversations()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "process-recovery"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "process-recovery-send", Message: "prove durable recovery"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-modelState.firstEntered:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("recovery drill Model call did not start")
	}

	lockTx, err := postgresql.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			if rollbackErr := lockTx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				t.Errorf("release recovery drill row lock: %v", rollbackErr)
			}
		}
	}()
	var lockedFence int64
	var lockedOwner string
	lockStatement := "SELECT fencing_token,lease_owner FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs") + " WHERE run_kind='conversation' AND run_id=$1 FOR UPDATE"
	if err = lockTx.QueryRowContext(t.Context(), lockStatement, run.ID).Scan(&lockedFence, &lockedOwner); err != nil {
		t.Fatal(err)
	}
	beforeKill, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if beforeKill.ExecutingEffect != 1 || beforeKill.SettledEffect != 0 || beforeKill.Fence != lockedFence || beforeKill.LeaseOwner != lockedOwner {
		t.Fatalf("recovery drill did not reach executing Effect boundary: %+v", beforeKill)
	}
	close(modelState.releaseFirst)
	select {
	case <-modelState.firstResponded:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("recovery drill Model did not return its first result")
	}
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	err = waitForRecoveryDrillLock(waitCtx, postgresql.Database(), postgresql.Schema())
	cancelWait()
	if err != nil {
		t.Fatal(err)
	}

	killCtx, cancelKill := context.WithTimeout(t.Context(), 5*time.Second)
	err = first.kill(killCtx)
	cancelKill()
	firstCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	afterKill, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterKill != beforeKill {
		t.Fatalf("SIGKILL exposed a partial decision commit: before=%+v after=%+v", beforeKill, afterKill)
	}
	if err = lockTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	lockReleased = true

	runs := qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs")
	if _, err = postgresql.Database().ExecContext(t.Context(), "UPDATE "+runs+" SET lease_expires_at=1 WHERE run_kind='conversation' AND run_id=$1", run.ID); err != nil {
		t.Fatalf("expire killed recovery drill lease as one set operation: %v", err)
	}

	second, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-after-kill.log"))
	if err != nil {
		t.Fatal(err)
	}
	secondCleanup := true
	t.Cleanup(func() {
		if secondCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := second.stop(ctx); cleanupErr != nil {
				t.Errorf("cleanup second recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady = context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}
	secondBinding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-agent-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	secondService := secondBinding.(agentsdk.ConversationBinding).Conversations()
	terminalCtx, cancelTerminal := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	terminal, err := waitForRecoveryDrillTerminal(terminalCtx, secondService, conversation.ID, run.ID, authority)
	cancelTerminal()
	if err != nil {
		state, stateErr := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
		logBytes, logErr := recoveryDrillLogTail(second.logPath, recoveryProcessDiagnosticBytes)
		t.Fatalf("%v; durable=%+v durable_error=%v; log_error=%v\n%s", err, state, stateErr, logErr, logBytes)
	}
	if terminal.Status != "completed" {
		t.Fatalf("recovered Run did not complete: %+v", terminal)
	}
	finalState, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalState.Fence <= beforeKill.Fence || finalState.LeaseOwner == beforeKill.LeaseOwner || finalState.ProductAttempt != beforeKill.ProductAttempt+1 || finalState.ExecutingEffect != 0 || finalState.SettledEffect != 2 || finalState.KernelStatus != "completed" || finalState.JournalRows != beforeKill.JournalRows+5 {
		t.Fatalf("recovered durable state is invalid: before=%+v final=%+v", beforeKill, finalState)
	}
	keys := modelState.idempotencyKeys()
	if len(keys) != 2 || keys[0] == "" || keys[1] == "" || keys[0] == keys[1] {
		t.Fatalf("Model recovery did not use distinct Run-attempt identities: %q", keys)
	}
	if serveErr := modelState.serveError(); serveErr != nil {
		t.Fatalf("recovery drill Model server failed: %v", serveErr)
	}
	modelEffects, err := readRecoveryDrillModelEffects(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(modelEffects) != 2 || modelEffects[0].RunAttempt != beforeKill.ProductAttempt || modelEffects[0].Status != "cancelled" || modelEffects[0].FailureCode != "model_attempt_superseded" || modelEffects[0].ProviderAttempts != 0 || modelEffects[0].ReceiptPresent || modelEffects[1].RunAttempt != finalState.ProductAttempt || modelEffects[1].Status != "succeeded" || modelEffects[1].FailureCode != "" || modelEffects[1].ProviderAttempts != 1 || !modelEffects[1].ReceiptPresent {
		t.Fatalf("Model Effect recovery states are invalid: %+v", modelEffects)
	}
	stale, err := postgresql.Database().ExecContext(t.Context(), "UPDATE "+runs+" SET updated_at=updated_at WHERE run_kind='conversation' AND run_id=$1 AND lease_owner=$2 AND fencing_token=$3", run.ID, beforeKill.LeaseOwner, beforeKill.Fence)
	if err != nil {
		t.Fatal(err)
	}
	affected, err := stale.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	if affected != 0 {
		t.Fatalf("old killed owner/fence still authorized %d row(s)", affected)
	}
	messages, err := secondService.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{}, authority)
	if err != nil || len(messages.Items) != 2 || messages.Items[1].Content != "Recovered on a new attempt." {
		t.Fatalf("recovered conversation messages=%+v err=%v", messages, err)
	}
	if err = binding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = secondBinding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	stopCtx, cancelStop := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.stop(stopCtx)
	cancelStop()
	secondCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	beforeLog, err := summarizeRecoveryDrillLog("before_kill", first.logPath)
	if err != nil {
		t.Fatal(err)
	}
	afterLog, err := summarizeRecoveryDrillLog("after_kill", second.logPath)
	if err != nil {
		t.Fatal(err)
	}
	var postgresqlVersion string
	if err = postgresql.Database().QueryRowContext(t.Context(), "SHOW server_version").Scan(&postgresqlVersion); err != nil {
		t.Fatalf("read recovery drill PostgreSQL version: %v", err)
	}
	keyDigests := make([]string, len(keys))
	for index, key := range keys {
		digest := sha256.Sum256([]byte(key))
		keyDigests[index] = hex.EncodeToString(digest[:])
	}
	evidence := recoveryDrillEvidence{
		SchemaVersion: 2, Status: "passed", GeneratedAt: time.Now().UTC(), DurationMilliseconds: time.Since(startedAt).Milliseconds(),
		PostgreSQLVersion: postgresqlVersion, SingleServiceSequential: true, SameAddress: true, SameDatabaseSchema: true,
		BeforeKill: beforeKill, AfterKill: afterKill, AfterRecovery: finalState, ProviderCalls: len(keys), DistinctAttemptKeys: keys[0] != keys[1],
		IdempotencyKeySHA256: keyDigests, ModelEffects: modelEffects, StaleFenceRowsAffected: affected, ConversationMessageCount: len(messages.Items),
		Logs: []recoveryDrillLogSummary{beforeLog, afterLog},
	}
	if err = writeRecoveryDrillEvidence(os.Getenv("DOMAINRY_RECOVERY_EVIDENCE_PATH"), evidence); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneAgentRestoresSettledModelReceiptAfterSIGKILL(t *testing.T) {
	startedAt := time.Now().UTC()
	postgresql := databasetest.OpenPostgreSQL(t)
	identity := configureIdentityFixture(t)
	_ = identity
	modelState := newSettledRecoveryDrillModel()
	modelServer := httptest.NewServer(modelState)
	defer modelServer.Close()
	firstReleased, finishReleased := false, false
	defer func() {
		if !firstReleased {
			close(modelState.releaseFirst)
		}
		if !finishReleased {
			close(modelState.releaseFinish)
		}
	}()

	projectRoot, binary := buildRecoveryDrillAgent(t)
	address := recoveryDrillAddress(t)
	baseURL := "http://" + address
	environment := recoveryDrillAgentEnvironment(postgresql, os.Getenv("IDENTITY_ENDPOINT"), os.Getenv("IDENTITY_ISSUER"), modelServer.URL)

	first, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-before-settled-kill.log"))
	if err != nil {
		t.Fatal(err)
	}
	firstCleanup := true
	t.Cleanup(func() {
		if firstCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := first.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup first settled recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = first.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}

	binding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-agent-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	service := binding.(agentsdk.ConversationBinding).Conversations()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "settled-process-recovery"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "settled-process-recovery-send", Message: "restore the committed model receipt"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-modelState.firstEntered:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("settled recovery drill Model call did not start")
	}
	close(modelState.releaseFirst)
	firstReleased = true
	select {
	case <-modelState.completionHeld:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("settled recovery drill Model did not pause before completion")
	}
	runs := qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs")
	draftCtx, cancelDraft := context.WithTimeout(t.Context(), 5*time.Second)
	draftTicker := time.NewTicker(20 * time.Millisecond)
	for {
		var draftBytes int64
		err = postgresql.Database().QueryRowContext(draftCtx, "SELECT conversation_draft_bytes FROM "+runs+" WHERE run_kind='conversation' AND run_id=$1", run.ID).Scan(&draftBytes)
		if err != nil {
			draftTicker.Stop()
			cancelDraft()
			t.Fatal(err)
		}
		if draftBytes > 0 {
			break
		}
		select {
		case <-draftCtx.Done():
			draftTicker.Stop()
			cancelDraft()
			t.Fatalf("wait for settled recovery drill draft commit: %v", draftCtx.Err())
		case <-draftTicker.C:
		}
	}
	draftTicker.Stop()
	cancelDraft()

	lockTx, err := postgresql.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			if rollbackErr := lockTx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				t.Errorf("release settled recovery drill row lock: %v", rollbackErr)
			}
		}
	}()
	conversations := qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_conversations")
	var lockedConversationRevision int64
	if err = lockTx.QueryRowContext(t.Context(), "SELECT revision FROM "+conversations+" WHERE conversation_id=$1 FOR UPDATE", conversation.ID).Scan(&lockedConversationRevision); err != nil {
		t.Fatal(err)
	}
	close(modelState.releaseFinish)
	finishReleased = true
	select {
	case <-modelState.firstResponded:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("settled recovery drill Model did not return its first result")
	}
	settledCtx, cancelSettled := context.WithTimeout(t.Context(), 5*time.Second)
	settledTicker := time.NewTicker(20 * time.Millisecond)
	var beforeKill recoveryDrillDurableState
	for {
		beforeKill, err = readRecoveryDrillDurableState(settledCtx, postgresql.Database(), postgresql.Schema(), run.ID)
		if err != nil {
			settledTicker.Stop()
			cancelSettled()
			t.Fatal(err)
		}
		if beforeKill.ExecutingEffect == 0 && beforeKill.SettledEffect == 1 {
			break
		}
		select {
		case <-settledCtx.Done():
			settledTicker.Stop()
			cancelSettled()
			t.Fatalf("wait for committed Model receipt before terminal projection: %v; state=%+v", settledCtx.Err(), beforeKill)
		case <-settledTicker.C:
		}
	}
	settledTicker.Stop()
	cancelSettled()
	if beforeKill.ExecutingEffect != 0 || beforeKill.SettledEffect != 1 || beforeKill.ProductStatus != "running" || beforeKill.KernelStatus != "running" {
		t.Fatalf("settled recovery drill did not reach committed receipt boundary: state=%+v conversation_revision=%d", beforeKill, lockedConversationRevision)
	}

	killCtx, cancelKill := context.WithTimeout(t.Context(), 5*time.Second)
	err = first.kill(killCtx)
	cancelKill()
	firstCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	afterKill, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterKill != beforeKill {
		t.Fatalf("SIGKILL changed the committed Model receipt boundary: before=%+v after=%+v", beforeKill, afterKill)
	}
	if err = lockTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	lockReleased = true

	if _, err = postgresql.Database().ExecContext(t.Context(), "UPDATE "+runs+" SET lease_expires_at=1 WHERE run_kind='conversation' AND run_id=$1", run.ID); err != nil {
		t.Fatalf("expire settled recovery drill lease as one set operation: %v", err)
	}

	second, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-after-settled-kill.log"))
	if err != nil {
		t.Fatal(err)
	}
	secondCleanup := true
	t.Cleanup(func() {
		if secondCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := second.stop(ctx); cleanupErr != nil {
				t.Errorf("cleanup second settled recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady = context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}
	secondBinding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-agent-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	secondService := secondBinding.(agentsdk.ConversationBinding).Conversations()
	terminalCtx, cancelTerminal := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	terminal, err := waitForRecoveryDrillTerminal(terminalCtx, secondService, conversation.ID, run.ID, authority)
	cancelTerminal()
	if err != nil {
		state, stateErr := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
		logBytes, logErr := recoveryDrillLogTail(second.logPath, recoveryProcessDiagnosticBytes)
		t.Fatalf("%v; durable=%+v durable_error=%v; log_error=%v\n%s", err, state, stateErr, logErr, logBytes)
	}
	if terminal.Status != "completed" {
		t.Fatalf("settled receipt recovery did not complete: %+v", terminal)
	}
	finalState, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalState.Fence <= beforeKill.Fence || finalState.LeaseOwner == beforeKill.LeaseOwner || finalState.ProductAttempt != beforeKill.ProductAttempt || finalState.ExecutingEffect != 0 || finalState.SettledEffect != 1 || finalState.KernelStatus != "completed" || finalState.JournalRows != beforeKill.JournalRows+1 {
		t.Fatalf("settled receipt recovery durable state is invalid: before=%+v final=%+v", beforeKill, finalState)
	}
	keys := modelState.idempotencyKeys()
	if len(keys) != 1 || keys[0] == "" {
		t.Fatalf("settled Model receipt was replayed at the Provider: %q", keys)
	}
	if serveErr := modelState.serveError(); serveErr != nil {
		t.Fatalf("settled recovery drill Model server failed: %v", serveErr)
	}
	modelEffects, err := readRecoveryDrillModelEffects(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(modelEffects) != 1 || modelEffects[0].RunAttempt != beforeKill.ProductAttempt || modelEffects[0].Status != "succeeded" || modelEffects[0].FailureCode != "" || modelEffects[0].ProviderAttempts != 1 || !modelEffects[0].ReceiptPresent {
		t.Fatalf("settled Model Effect recovery state is invalid: %+v", modelEffects)
	}
	stale, err := postgresql.Database().ExecContext(t.Context(), "UPDATE "+runs+" SET updated_at=updated_at WHERE run_kind='conversation' AND run_id=$1 AND lease_owner=$2 AND fencing_token=$3", run.ID, beforeKill.LeaseOwner, beforeKill.Fence)
	if err != nil {
		t.Fatal(err)
	}
	affected, err := stale.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	if affected != 0 {
		t.Fatalf("old killed owner/fence still authorized %d row(s)", affected)
	}
	messages, err := secondService.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{}, authority)
	if err != nil || len(messages.Items) != 2 || messages.Items[1].Content != modelState.firstContent {
		t.Fatalf("settled receipt recovery conversation messages=%+v err=%v", messages, err)
	}
	if err = binding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = secondBinding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	stopCtx, cancelStop := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.stop(stopCtx)
	cancelStop()
	secondCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	beforeLog, err := summarizeRecoveryDrillLog("before_kill", first.logPath)
	if err != nil {
		t.Fatal(err)
	}
	afterLog, err := summarizeRecoveryDrillLog("after_kill", second.logPath)
	if err != nil {
		t.Fatal(err)
	}
	var postgresqlVersion string
	if err = postgresql.Database().QueryRowContext(t.Context(), "SHOW server_version").Scan(&postgresqlVersion); err != nil {
		t.Fatalf("read settled recovery drill PostgreSQL version: %v", err)
	}
	keyDigest := sha256.Sum256([]byte(keys[0]))
	evidence := recoverySettledModelEvidence{
		SchemaVersion: 1, Status: "passed", GeneratedAt: time.Now().UTC(), DurationMilliseconds: time.Since(startedAt).Milliseconds(),
		PostgreSQLVersion: postgresqlVersion, SingleServiceSequential: true, SameAddress: true, SameDatabaseSchema: true,
		BeforeKill: beforeKill, AfterKill: afterKill, AfterRecovery: finalState, TerminalBeforeKill: beforeKill.KernelStatus == "completed", TerminalAfterKill: afterKill.KernelStatus == "completed",
		ProviderCalls: len(keys), ReusedSettledReceipt: len(keys) == 1 && finalState.ProductAttempt == beforeKill.ProductAttempt,
		IdempotencyKeySHA256: hex.EncodeToString(keyDigest[:]), ModelEffects: modelEffects, StaleFenceRowsAffected: affected,
		ConversationMessageCount: len(messages.Items), Logs: []recoveryDrillLogSummary{beforeLog, afterLog},
	}
	if err = writeRecoveryDrillEvidence(os.Getenv("DOMAINRY_SETTLED_MODEL_RECOVERY_EVIDENCE_PATH"), evidence); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneAgentRecoveryPersistsRevokedZeroProviderAttempt(t *testing.T) {
	startedAt := time.Now().UTC()
	postgresql := databasetest.OpenPostgreSQL(t)
	identity := configureIdentityFixture(t)
	modelState := newRecoveryDrillModel()
	modelServer := httptest.NewServer(modelState)
	defer modelServer.Close()
	providerReleased := false
	defer func() {
		if !providerReleased {
			close(modelState.releaseFirst)
		}
	}()

	projectRoot, binary := buildRecoveryDrillAgent(t)
	address := recoveryDrillAddress(t)
	baseURL := "http://" + address
	environment := recoveryDrillAgentEnvironment(postgresql, os.Getenv("IDENTITY_ENDPOINT"), os.Getenv("IDENTITY_ISSUER"), modelServer.URL)

	first, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-before-revoked-recovery.log"))
	if err != nil {
		t.Fatal(err)
	}
	firstCleanup := true
	t.Cleanup(func() {
		if firstCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := first.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup first revoked recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = first.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}

	binding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-agent-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	service := binding.(agentsdk.ConversationBinding).Conversations()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "revoked-process-recovery"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "revoked-process-recovery-send", Message: "deny recovery before provider"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-modelState.firstEntered:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("revoked recovery drill Model call did not start")
	}
	beforeKill, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if beforeKill.ExecutingEffect != 1 || beforeKill.SettledEffect != 0 || beforeKill.ProductAttempt != 1 {
		t.Fatalf("revoked recovery drill did not reach executing Model Effect: %+v", beforeKill)
	}

	killCtx, cancelKill := context.WithTimeout(t.Context(), 5*time.Second)
	err = first.kill(killCtx)
	cancelKill()
	firstCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	afterKill, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if afterKill != beforeKill {
		t.Fatalf("SIGKILL changed revoked recovery boundary: before=%+v after=%+v", beforeKill, afterKill)
	}

	runs := qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs")
	if _, err = postgresql.Database().ExecContext(t.Context(), "UPDATE "+runs+" SET lease_expires_at=1 WHERE run_kind='conversation' AND run_id=$1", run.ID); err != nil {
		t.Fatalf("expire revoked recovery lease as one set operation: %v", err)
	}
	identity.revoked.Store(true)

	second, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-after-revoked-recovery.log"))
	if err != nil {
		t.Fatal(err)
	}
	secondCleanup := true
	t.Cleanup(func() {
		if secondCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := second.stop(ctx); cleanupErr != nil {
				t.Errorf("cleanup second revoked recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady = context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}
	terminalCtx, cancelTerminal := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	finalState, terminalCode, err := waitForRecoveryDrillDurableTerminal(terminalCtx, postgresql.Database(), postgresql.Schema(), run.ID)
	cancelTerminal()
	if err != nil {
		logBytes, logErr := recoveryDrillLogTail(second.logPath, recoveryProcessDiagnosticBytes)
		t.Fatalf("%v; log_error=%v\n%s", err, logErr, logBytes)
	}
	if finalState.ProductStatus != "failed" || finalState.KernelStatus != "failed" || finalState.ProductAttempt != 2 || finalState.Fence <= beforeKill.Fence || finalState.LeaseOwner != "" || finalState.ExecutingEffect != 0 || finalState.SettledEffect != 2 || terminalCode != "execution_access_denied" {
		t.Fatalf("revoked recovery durable state is invalid: before=%+v final=%+v code=%q", beforeKill, finalState, terminalCode)
	}
	keys := modelState.idempotencyKeys()
	if len(keys) != 1 || keys[0] == "" {
		t.Fatalf("revoked recovery reached Provider again: %q", keys)
	}
	if serveErr := modelState.serveError(); serveErr != nil {
		t.Fatalf("revoked recovery drill Model server failed: %v", serveErr)
	}
	modelEffects, err := readRecoveryDrillModelEffects(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(modelEffects) != 2 || modelEffects[0].RunAttempt != 1 || modelEffects[0].Status != "cancelled" || modelEffects[0].FailureCode != "model_attempt_superseded" || modelEffects[0].ProviderAttempts != 0 || modelEffects[0].ReceiptPresent || modelEffects[1].RunAttempt != 2 || modelEffects[1].Status != "failed" || modelEffects[1].FailureCode != "model_access_denied" || modelEffects[1].ProviderAttempts != 0 || !modelEffects[1].ReceiptPresent {
		t.Fatalf("revoked recovery Model Effect states are invalid: %+v", modelEffects)
	}
	stale, err := postgresql.Database().ExecContext(t.Context(), "UPDATE "+runs+" SET updated_at=updated_at WHERE run_kind='conversation' AND run_id=$1 AND lease_owner=$2 AND fencing_token=$3", run.ID, beforeKill.LeaseOwner, beforeKill.Fence)
	if err != nil {
		t.Fatal(err)
	}
	affected, err := stale.RowsAffected()
	if err != nil {
		t.Fatal(err)
	}
	if affected != 0 {
		t.Fatalf("old killed owner/fence still authorized %d revoked recovery row(s)", affected)
	}

	identity.revoked.Store(false)
	public, err := service.Run(t.Context(), conversation.ID, run.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	if public.Status != "failed" || public.ErrorCode != "execution_access_denied" || public.Attempt != 2 || public.Metrics.ModelCalls != 0 || len(public.ModelAttempts) != 2 || public.ModelAttempts[1].ErrorCode != "execution_access_denied" {
		t.Fatalf("revoked recovery public receipt is invalid: %+v", public)
	}
	if err = binding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	stopCtx, cancelStop := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.stop(stopCtx)
	cancelStop()
	secondCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	providerReleased = true
	close(modelState.releaseFirst)

	beforeLog, err := summarizeRecoveryDrillLog("before_kill", first.logPath)
	if err != nil {
		t.Fatal(err)
	}
	afterLog, err := summarizeRecoveryDrillLog("after_kill", second.logPath)
	if err != nil {
		t.Fatal(err)
	}
	var postgresqlVersion string
	if err = postgresql.Database().QueryRowContext(t.Context(), "SHOW server_version").Scan(&postgresqlVersion); err != nil {
		t.Fatalf("read revoked recovery PostgreSQL version: %v", err)
	}
	evidence := recoveryRevokedModelEvidence{
		SchemaVersion: 1, Status: "passed", GeneratedAt: time.Now().UTC(), DurationMilliseconds: time.Since(startedAt).Milliseconds(),
		PostgreSQLVersion: postgresqlVersion, SingleServiceSequential: true, SameAddress: true, SameDatabaseSchema: true,
		BeforeKill: beforeKill, AfterKill: afterKill, AfterRecovery: finalState, TerminalErrorCode: terminalCode,
		ProviderCalls: len(keys), ModelEffects: modelEffects, StaleFenceRowsAffected: affected,
		Logs: []recoveryDrillLogSummary{beforeLog, afterLog},
	}
	if err = writeRecoveryDrillEvidence(os.Getenv("DOMAINRY_REVOKED_MODEL_RECOVERY_EVIDENCE_PATH"), evidence); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneAgentDrainsInFlightModelBeforeShutdown(t *testing.T) {
	postgresql := databasetest.OpenPostgreSQL(t)
	identity := configureIdentityFixture(t)
	_ = identity
	modelState := newRecoveryDrillModel()
	modelServer := httptest.NewServer(modelState)
	defer modelServer.Close()
	projectRoot, binary := buildRecoveryDrillAgent(t)
	address := recoveryDrillAddress(t)
	baseURL := "http://" + address
	environment := recoveryDrillAgentEnvironment(postgresql, os.Getenv("IDENTITY_ENDPOINT"), os.Getenv("IDENTITY_ISSUER"), modelServer.URL)
	process, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-drain.log"))
	if err != nil {
		t.Fatal(err)
	}
	cleanup := true
	t.Cleanup(func() {
		if cleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := process.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup drain recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = process.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-agent-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	service := binding.(agentsdk.ConversationBinding).Conversations()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "process-drain"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "process-drain-send", Message: "drain this in-flight model"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-modelState.firstEntered:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("drain recovery drill Model call did not start")
	}
	stopResult := make(chan error, 1)
	go func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), recoveryProcessTimeout)
		defer cancel()
		stopResult <- process.stop(stopCtx)
	}()
	admissionCtx, cancelAdmission := context.WithTimeout(t.Context(), 5*time.Second)
	err = waitForRecoveryDrillAdmissionClosed(admissionCtx, baseURL, "recovery-agent-key")
	cancelAdmission()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case stopErr := <-stopResult:
		t.Fatalf("Agent exited before the in-flight Model reached a durable boundary: %v", stopErr)
	case <-time.After(100 * time.Millisecond):
	}
	close(modelState.releaseFirst)
	select {
	case <-modelState.firstResponded:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("drain recovery drill Model did not finish")
	}
	select {
	case err = <-stopResult:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("Agent did not exit after the in-flight Model reached its durable boundary")
	}
	cleanup = false
	if err != nil {
		t.Fatal(err)
	}
	state, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state.ProductStatus != "completed" || state.KernelStatus != "completed" || state.ExecutingEffect != 0 || state.SettledEffect != 1 || state.LeaseOwner != "" {
		t.Fatalf("drained Run did not reach its durable terminal boundary: %+v", state)
	}
	keys := modelState.idempotencyKeys()
	if len(keys) != 1 || keys[0] == "" {
		t.Fatalf("drain replayed or lost the in-flight Provider call: %q", keys)
	}
	logSummary, err := summarizeRecoveryDrillLog("drain", process.logPath)
	if err != nil {
		t.Fatal(err)
	}
	logBytes, err := os.ReadFile(process.logPath)
	if err != nil {
		t.Fatal(err)
	}
	if logSummary.Warnings != 0 || strings.Contains(string(logBytes), `"msg":"conversation_execution_failed"`) || strings.Contains(string(logBytes), `"msg":"worker_recovery_failed"`) {
		logTail, tailErr := recoveryDrillLogTail(process.logPath, recoveryProcessDiagnosticBytes)
		t.Fatalf("graceful drain emitted failure logs: %+v tail_error=%v\n%s", logSummary, tailErr, logTail)
	}
	if err = binding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestStandaloneAgentDrainsInFlightPostgreSQLReadBeforeShutdown(t *testing.T) {
	postgresql := databasetest.OpenPostgreSQL(t)
	identity := configureIdentityFixture(t)
	_ = identity
	modelServer := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer modelServer.Close()
	projectRoot, binary := buildRecoveryDrillAgent(t)
	address := recoveryDrillAddress(t)
	baseURL := "http://" + address
	environment := recoveryDrillAgentEnvironment(postgresql, os.Getenv("IDENTITY_ENDPOINT"), os.Getenv("IDENTITY_ISSUER"), modelServer.URL)
	process, err := startRecoveryDrillAgentProcess(binary, projectRoot, address, environment, filepath.Join(t.TempDir(), "agent-read-drain.log"))
	if err != nil {
		t.Fatal(err)
	}
	cleanup := true
	t.Cleanup(func() {
		if cleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := process.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup read-drain recovery drill Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = process.waitReady(readyCtx, baseURL, "recovery-agent-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-agent-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	service := binding.(agentsdk.ConversationBinding).Conversations()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "process-read-drain"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	lockTx, err := postgresql.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			if rollbackErr := lockTx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				t.Errorf("release read-drain table lock: %v", rollbackErr)
			}
		}
	}()
	if _, err = lockTx.ExecContext(t.Context(), "LOCK TABLE "+qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_conversation_items")+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	readResult := make(chan error, 1)
	go func() {
		_, readErr := service.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{}, authority)
		readResult <- readErr
	}()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	err = waitForRecoveryDrillTableLock(waitCtx, postgresql.Database(), postgresql.Schema(), "_agent_conversation_items")
	cancelWait()
	if err != nil {
		t.Fatal(err)
	}
	stopResult := make(chan error, 1)
	go func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), recoveryProcessTimeout)
		defer cancel()
		stopResult <- process.stop(stopCtx)
	}()
	admissionCtx, cancelAdmission := context.WithTimeout(t.Context(), 5*time.Second)
	err = waitForRecoveryDrillAdmissionClosed(admissionCtx, baseURL, "recovery-agent-key")
	cancelAdmission()
	if err != nil {
		t.Fatal(err)
	}
	select {
	case stopErr := <-stopResult:
		t.Fatalf("Agent exited before the in-flight PostgreSQL read returned: %v", stopErr)
	case <-time.After(100 * time.Millisecond):
	}
	if err = lockTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	lockReleased = true
	select {
	case err = <-readResult:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("in-flight PostgreSQL read did not return after releasing its table lock")
	}
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-stopResult:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("Agent did not exit after the in-flight PostgreSQL read completed")
	}
	cleanup = false
	if err != nil {
		t.Fatal(err)
	}
	if err = binding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
}

type recoveryDrillWriteModel struct {
	calls atomic.Int32
}

func (*recoveryDrillWriteModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected non-streaming recovery drill Model call")
}

func (*recoveryDrillWriteModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "recovery", Protocol: "responses", Model: "write-drain", Fingerprint: "write-drain-v1"}
}

func (model *recoveryDrillWriteModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	switch model.calls.Add(1) {
	case 1:
		return agentsdk.ConversationStepResult{
			Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{
				ID: "write-drain-call", Name: "write_drain_record", Arguments: `{"value":"durable"}`,
			}}},
			FinishReason: "tool_calls", Model: "write-drain",
		}, nil
	case 2:
		if len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Role != "tool" || request.Messages[len(request.Messages)-1].ToolCallID != "write-drain-call" {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("write-drain Tool receipt is missing from the second Model request")
		}
		const content = "write settled before shutdown"
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: content}); err != nil {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("emit write-drain completion: %w", err)
		}
		return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: content}, FinishReason: "stop", Model: "write-drain"}, nil
	default:
		return agentsdk.ConversationStepResult{}, fmt.Errorf("unexpected write-drain Model call")
	}
}

type recoveryDrillWriteToolHost struct {
	entered    chan struct{}
	release    chan struct{}
	invokes    atomic.Int32
	reconciles atomic.Int32
	cancelled  atomic.Bool
}

func newRecoveryDrillWriteToolHost() *recoveryDrillWriteToolHost {
	return &recoveryDrillWriteToolHost{entered: make(chan struct{}), release: make(chan struct{})}
}

func (*recoveryDrillWriteToolHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{{
		Key: "write_drain_record", Version: "1", Description: "Persist one recovery-drill record",
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`),
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
		ActionKey:    "recovery.write", Effect: "write", Idempotency: "reconcile", TimeoutMillis: 30_000, MaxOutputBytes: 1024,
	}}, nil
}

func (*recoveryDrillWriteToolHost) AuthorizeConversationSourceRecords(_ context.Context, ids []string, _ []agentsdk.ConversationToolRequest, _ []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	available := make([]bool, len(ids))
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(ids))
	itemErrors := make([]error, len(ids))
	for index := range ids {
		available[index] = true
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: "recovery-source-v1"}
	}
	return append([]string(nil), ids...), available, authorizations, itemErrors, nil
}

func (*recoveryDrillWriteToolHost) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "recovery-write-v1"}, nil
}

func (host *recoveryDrillWriteToolHost) InvokeConversationTool(ctx context.Context, _ agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	if host.invokes.Add(1) == 1 {
		close(host.entered)
	}
	select {
	case <-host.release:
		return agentsdk.ConversationToolResult{Status: "completed", ResourceID: "write-drain-record", Content: json.RawMessage(`{"id":"write-drain-record"}`)}, nil
	case <-ctx.Done():
		host.cancelled.Store(true)
		return agentsdk.ConversationToolResult{}, fmt.Errorf("write-drain Tool cancelled: %w", ctx.Err())
	}
}

func (host *recoveryDrillWriteToolHost) ReconcileConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	host.reconciles.Add(1)
	return agentsdk.ConversationToolResult{Status: "completed", ResourceID: "write-drain-record", Content: json.RawMessage(`{"id":"write-drain-record"}`)}, nil
}

type recoveryWriteExternalFixture struct {
	mu            sync.Mutex
	receipts      map[string]agentsdk.ConversationToolResult
	invokeKeys    []string
	reconcileKeys []string
	committed     chan struct{}
	release       chan struct{}
	commitOnce    sync.Once
	releaseOnce   sync.Once
}

func newRecoveryWriteExternalFixture() *recoveryWriteExternalFixture {
	return &recoveryWriteExternalFixture{
		receipts: make(map[string]agentsdk.ConversationToolResult), committed: make(chan struct{}), release: make(chan struct{}),
	}
}

func (fixture *recoveryWriteExternalFixture) ServeHTTP(response http.ResponseWriter, request *http.Request) {
	key := strings.TrimSpace(request.Header.Get("Idempotency-Key"))
	if key == "" {
		http.Error(response, "idempotency key is required", http.StatusBadRequest)
		return
	}
	switch request.Method {
	case http.MethodPost:
		fixture.mu.Lock()
		fixture.invokeKeys = append(fixture.invokeKeys, key)
		result, exists := fixture.receipts[key]
		if !exists {
			result = agentsdk.ConversationToolResult{
				Status: "completed", ResourceID: "external-write-record", Content: json.RawMessage(`{"id":"external-write-record"}`),
			}
			fixture.receipts[key] = result
		}
		fixture.mu.Unlock()
		fixture.commitOnce.Do(func() { close(fixture.committed) })
		select {
		case <-fixture.release:
		case <-request.Context().Done():
			return
		}
		writeRecoveryWriteFixtureResult(request.Context(), response, result)
	case http.MethodGet:
		fixture.mu.Lock()
		fixture.reconcileKeys = append(fixture.reconcileKeys, key)
		result, exists := fixture.receipts[key]
		fixture.mu.Unlock()
		if !exists {
			http.Error(response, "receipt not found", http.StatusNotFound)
			return
		}
		writeRecoveryWriteFixtureResult(request.Context(), response, result)
	default:
		response.Header().Set("Allow", http.MethodPost+", "+http.MethodGet)
		http.Error(response, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeRecoveryWriteFixtureResult(ctx context.Context, response http.ResponseWriter, result agentsdk.ConversationToolResult) {
	response.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(response).Encode(result); err != nil {
		slog.ErrorContext(ctx, "encode recovery write fixture response", "error", err)
	}
}

func (fixture *recoveryWriteExternalFixture) calls() ([]string, []string) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return append([]string(nil), fixture.invokeKeys...), append([]string(nil), fixture.reconcileKeys...)
}

func (fixture *recoveryWriteExternalFixture) releaseResponse() {
	fixture.releaseOnce.Do(func() { close(fixture.release) })
}

type recoveryWriteHTTPToolHost struct {
	endpoint string
	client   *http.Client
}

func newRecoveryWriteHTTPToolHost(endpoint string) (*recoveryWriteHTTPToolHost, error) {
	if strings.TrimSpace(endpoint) == "" {
		return nil, fmt.Errorf("recovery write endpoint is required")
	}
	return &recoveryWriteHTTPToolHost{endpoint: endpoint, client: &http.Client{}}, nil
}

func (*recoveryWriteHTTPToolHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{{
		Key: "write_recovery_record", Version: "1", Description: "Persist one externally reconciled recovery record",
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"value":{"type":"string"}},"required":["value"],"additionalProperties":false}`),
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
		ActionKey:    "recovery.write", Effect: "write", Idempotency: "reconcile", TimeoutMillis: 30_000, MaxOutputBytes: 1024,
	}}, nil
}

func (*recoveryWriteHTTPToolHost) AuthorizeConversationSourceRecords(_ context.Context, ids []string, _ []agentsdk.ConversationToolRequest, _ []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	available := make([]bool, len(ids))
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(ids))
	itemErrors := make([]error, len(ids))
	for index := range ids {
		available[index] = true
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: "recovery-write-source-v1"}
	}
	return append([]string(nil), ids...), available, authorizations, itemErrors, nil
}

func (*recoveryWriteHTTPToolHost) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "recovery-write-v1"}, nil
}

func (host *recoveryWriteHTTPToolHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.call(ctx, http.MethodPost, request)
}

func (host *recoveryWriteHTTPToolHost) ReconcileConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.call(ctx, http.MethodGet, request)
}

func (host *recoveryWriteHTTPToolHost) call(ctx context.Context, method string, toolRequest agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	if host == nil || host.client == nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("recovery write HTTP Tool host is unavailable")
	}
	var body io.Reader
	if method == http.MethodPost {
		body = strings.NewReader(toolRequest.Call.Arguments)
	}
	request, err := http.NewRequestWithContext(ctx, method, host.endpoint, body)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("build recovery write %s request: %w", method, err)
	}
	request.Header.Set("Idempotency-Key", toolRequest.IdempotencyKey)
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := host.client.Do(request)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("execute recovery write %s request: %w", method, err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20+1))
	closeErr := response.Body.Close()
	if err = errors.Join(readErr, closeErr); err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("read recovery write %s response: %w", method, err)
	}
	if len(raw) > 1<<20 {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("recovery write %s response exceeds 1 MiB", method)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("recovery write %s returned status %d: %s", method, response.StatusCode, strings.TrimSpace(string(raw)))
	}
	var result agentsdk.ConversationToolResult
	if err = json.Unmarshal(raw, &result); err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("decode recovery write %s response: %w", method, err)
	}
	return result, nil
}

type recoveryWriteModel struct{}

func (*recoveryWriteModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected non-streaming recovery write Model call")
}

func (*recoveryWriteModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "recovery", Protocol: "responses", Model: "write-recovery", Fingerprint: "write-recovery-v1"}
}

func (*recoveryWriteModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	if len(request.Messages) > 0 && request.Messages[len(request.Messages)-1].Role == "tool" {
		last := request.Messages[len(request.Messages)-1]
		if last.ToolCallID != "write-recovery-call" {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("recovery write receipt belongs to unexpected Tool call %q", last.ToolCallID)
		}
		const content = "external write reconciled exactly once"
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: content}); err != nil {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("emit recovery write completion: %w", err)
		}
		return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: content}, FinishReason: "stop", Model: "write-recovery"}, nil
	}
	return agentsdk.ConversationStepResult{
		Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{
			ID: "write-recovery-call", Name: "write_recovery_record", Arguments: `{"value":"durable"}`,
		}}},
		FinishReason: "tool_calls", Model: "write-recovery",
	}, nil
}

func startRecoveryWriteDrillAgentProcess(projectRoot, address, dsn, schema, endpoint, logPath string) (*recoveryDrillAgentProcess, error) {
	binary, err := filepath.Abs(os.Args[0])
	if err != nil {
		return nil, fmt.Errorf("resolve recovery test binary: %w", err)
	}
	command := exec.Command(binary, "-test.run=^TestRecoveryWriteEffectHelperProcess$", "-test.v")
	command.Dir = projectRoot
	command.Env = append(os.Environ(),
		"DOMAINRY_RECOVERY_WRITE_HELPER=1",
		"DOMAINRY_RECOVERY_WRITE_ADDRESS="+address,
		"DOMAINRY_RECOVERY_WRITE_DSN="+dsn,
		"DOMAINRY_RECOVERY_WRITE_SCHEMA="+schema,
		"DOMAINRY_RECOVERY_WRITE_ENDPOINT="+endpoint,
	)
	return startRecoveryDrillProcess(command, logPath)
}

func TestRecoveryWriteEffectHelperProcess(t *testing.T) {
	if os.Getenv("DOMAINRY_RECOVERY_WRITE_HELPER") != "1" {
		t.Skip("recovery write helper is started only by its process drill")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runRecoveryWriteEffectHelper(ctx); err != nil {
		t.Fatal(err)
	}
}

func runRecoveryWriteEffectHelper(signalCtx context.Context) (runErr error) {
	address := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_WRITE_ADDRESS"))
	dsn := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_WRITE_DSN"))
	schema := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_WRITE_SCHEMA"))
	endpoint := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_WRITE_ENDPOINT"))
	if address == "" || dsn == "" || schema == "" || endpoint == "" {
		return fmt.Errorf("recovery write helper address, DSN, schema, and endpoint are required")
	}
	database, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open recovery write PostgreSQL: %w", err)
	}
	defer func() { runErr = errors.Join(runErr, database.Close()) }()
	if err = database.PingContext(signalCtx); err != nil {
		return fmt.Errorf("connect recovery write PostgreSQL: %w", err)
	}
	if err = agentpersistence.EnsureSchema(signalCtx, database, "postgres", schema); err != nil {
		return fmt.Errorf("ensure recovery write schema: %w", err)
	}
	renderer, err := agentpersistence.Renderer("postgres", schema)
	if err != nil {
		return fmt.Errorf("create recovery write renderer: %w", err)
	}
	store, err := agentpersistence.NewAgentStore(database, renderer, "postgres", "runtime")
	if err != nil {
		return fmt.Errorf("create recovery write Agent store: %w", err)
	}
	repository, err := assembleConversationStore(store)
	if err != nil {
		return fmt.Errorf("assemble recovery write Conversation store: %w", err)
	}
	host, err := newRecoveryWriteHTTPToolHost(endpoint)
	if err != nil {
		return err
	}
	definitions, err := host.ConversationTools(signalCtx, agentsdk.ConversationAuthority{})
	if err != nil {
		return fmt.Errorf("load recovery write Tool definitions: %w", err)
	}
	serviceCtx, stopService := context.WithCancel(context.WithoutCancel(signalCtx))
	defer stopService()
	service, err := conversationassembly.NewService(serviceCtx, repository, &recoveryWriteModel{}, "runtime", agentapplication.ConversationOptions{
		ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: definitions, Workers: 1, Poll: 100 * time.Millisecond, Lease: 2 * time.Second,
		RunTimeout: time.Minute, ExternalCallTimeout: 30 * time.Second, MaxInputBytes: 8192, MaxOutputBytes: 8192, ContextBytes: 32 << 10,
	})
	if err != nil {
		return fmt.Errorf("assemble recovery write Conversation service: %w", err)
	}
	defer func() { runErr = errors.Join(runErr, service.Close()) }()
	transport, err := agentserver.New(agentserver.Config{
		APIKey: "recovery-write-key", Conversations: service, ConversationRuntimeID: "runtime", ConversationTenantID: "tenant",
	})
	if err != nil {
		return fmt.Errorf("assemble recovery write transport: %w", err)
	}
	admission := newDeployAdmissionGate(transport.Handler())
	server := &http.Server{
		Addr: address, Handler: admission, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 35 * time.Second, WriteTimeout: 35 * time.Second, IdleTimeout: 30 * time.Second,
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return fmt.Errorf("listen for recovery write helper: %w", err)
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err = <-served:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve recovery write helper: %w", err)
	case <-signalCtx.Done():
		admission.Stop()
		drainCtx, cancelDrain := context.WithTimeout(context.WithoutCancel(signalCtx), 15*time.Second)
		admissionErr := admission.Wait(drainCtx)
		drainErr := service.Drain(drainCtx)
		cancelDrain()
		shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(signalCtx), 15*time.Second)
		shutdownErr := server.Shutdown(shutdownCtx)
		cancelShutdown()
		serveErr := <-served
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		return errors.Join(admissionErr, drainErr, shutdownErr, serveErr)
	}
}

func TestStandaloneAgentReconcilesExternalWriteAfterSIGKILL(t *testing.T) {
	startedAt := time.Now().UTC()
	postgresql := databasetest.OpenPostgreSQL(t)
	fixture := newRecoveryWriteExternalFixture()
	fixtureServer := httptest.NewServer(fixture)
	t.Cleanup(func() {
		fixture.releaseResponse()
		fixtureServer.Close()
	})
	projectRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	address := recoveryDrillAddress(t)
	baseURL := "http://" + address
	logDirectory := t.TempDir()
	firstLogPath := filepath.Join(logDirectory, "write-before-kill.log")
	first, err := startRecoveryWriteDrillAgentProcess(projectRoot, address, postgresql.DSN(), postgresql.Schema(), fixtureServer.URL, firstLogPath)
	if err != nil {
		t.Fatal(err)
	}
	firstCleanup := true
	t.Cleanup(func() {
		if firstCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := first.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup first recovery write Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = first.waitReady(readyCtx, baseURL, "recovery-write-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}
	binding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-write-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	firstBindingOpen := true
	t.Cleanup(func() {
		if firstBindingOpen {
			if closeErr := binding.Close(context.Background()); closeErr != nil {
				t.Errorf("close first recovery write SaaS binding: %v", closeErr)
			}
		}
	})
	service := binding.(agentsdk.ConversationBinding).Conversations()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "external-write-recovery"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "external-write-recovery-send", Message: "persist one external record"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-fixture.committed:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("external write did not commit before the recovery deadline")
	}

	lockTx, err := postgresql.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			if rollbackErr := lockTx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				t.Errorf("release recovery write row lock: %v", rollbackErr)
			}
		}
	}()
	var lockedFence int64
	var lockedOwner string
	lockStatement := "SELECT fencing_token,lease_owner FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs") + " WHERE run_kind='conversation' AND run_id=$1 FOR UPDATE"
	if err = lockTx.QueryRowContext(t.Context(), lockStatement, run.ID).Scan(&lockedFence, &lockedOwner); err != nil {
		t.Fatal(err)
	}
	beforeKill, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var executingWrite, settledWrite int
	writeBoundaryQuery := "SELECT COUNT(*) FILTER (WHERE status='executing'),COUNT(*) FILTER (WHERE status IN ('succeeded','failed','cancelled','uncertain')) FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_run_effects") + " WHERE run_namespace='conversation' AND run_id=$1 AND effect_kind='tool' AND effect_mutability='write'"
	if err = postgresql.Database().QueryRowContext(t.Context(), writeBoundaryQuery, run.ID).Scan(&executingWrite, &settledWrite); err != nil {
		t.Fatalf("read external-write Effect boundary: %v", err)
	}
	if beforeKill.ExecutingEffect != 1 || executingWrite != 1 || settledWrite != 0 || beforeKill.Fence != lockedFence || beforeKill.LeaseOwner != lockedOwner {
		t.Fatalf("external write did not stop at the unpersisted receipt boundary: %+v", beforeKill)
	}
	fixture.releaseResponse()
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	err = waitForRecoveryDrillLock(waitCtx, postgresql.Database(), postgresql.Schema())
	cancelWait()
	if err != nil {
		t.Fatal(err)
	}

	killCtx, cancelKill := context.WithTimeout(t.Context(), 5*time.Second)
	err = first.kill(killCtx)
	cancelKill()
	firstCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	afterKill, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var afterKillExecutingWrite, afterKillSettledWrite int
	if err = postgresql.Database().QueryRowContext(t.Context(), writeBoundaryQuery, run.ID).Scan(&afterKillExecutingWrite, &afterKillSettledWrite); err != nil {
		t.Fatalf("read external-write Effect boundary after SIGKILL: %v", err)
	}
	if afterKill != beforeKill {
		t.Fatalf("SIGKILL persisted a partial external-write receipt: before=%+v after=%+v", beforeKill, afterKill)
	}
	if afterKillExecutingWrite != executingWrite || afterKillSettledWrite != settledWrite {
		t.Fatalf("SIGKILL changed the external-write receipt boundary: before=%d/%d after=%d/%d", executingWrite, settledWrite, afterKillExecutingWrite, afterKillSettledWrite)
	}
	if err = lockTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	lockReleased = true
	runs := qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs")
	if _, err = postgresql.Database().ExecContext(t.Context(), "UPDATE "+runs+" SET lease_expires_at=1 WHERE run_kind='conversation' AND run_id=$1", run.ID); err != nil {
		t.Fatalf("expire killed recovery write lease: %v", err)
	}
	if err = binding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	firstBindingOpen = false

	secondLogPath := filepath.Join(logDirectory, "write-after-kill.log")
	second, err := startRecoveryWriteDrillAgentProcess(projectRoot, address, postgresql.DSN(), postgresql.Schema(), fixtureServer.URL, secondLogPath)
	if err != nil {
		t.Fatal(err)
	}
	secondCleanup := true
	t.Cleanup(func() {
		if secondCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := second.stop(ctx); cleanupErr != nil {
				t.Errorf("cleanup second recovery write Agent: %v", cleanupErr)
			}
		}
	})
	readyCtx, cancelReady = context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.waitReady(readyCtx, baseURL, "recovery-write-key")
	cancelReady()
	if err != nil {
		t.Fatal(err)
	}
	secondBinding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: baseURL, APIKey: "recovery-write-key", Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	secondBindingOpen := true
	t.Cleanup(func() {
		if secondBindingOpen {
			if closeErr := secondBinding.Close(context.Background()); closeErr != nil {
				t.Errorf("close second recovery write SaaS binding: %v", closeErr)
			}
		}
	})
	secondService := secondBinding.(agentsdk.ConversationBinding).Conversations()
	terminalCtx, cancelTerminal := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	terminal, err := waitForRecoveryDrillTerminal(terminalCtx, secondService, conversation.ID, run.ID, authority)
	cancelTerminal()
	if err != nil {
		state, stateErr := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
		logBytes, logErr := recoveryDrillLogTail(second.logPath, recoveryProcessDiagnosticBytes)
		t.Fatalf("%v; durable=%+v durable_error=%v; log_error=%v\n%s", err, state, stateErr, logErr, logBytes)
	}
	if terminal.Status != "completed" {
		t.Fatalf("reconciled external-write Run did not complete: %+v", terminal)
	}
	finalState, err := readRecoveryDrillDurableState(t.Context(), postgresql.Database(), postgresql.Schema(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finalState.Fence <= beforeKill.Fence || finalState.ExecutingEffect != 0 || finalState.KernelStatus != "completed" {
		t.Fatalf("reconciled external-write durable state is invalid: before=%+v final=%+v", beforeKill, finalState)
	}
	invokeKeys, reconcileKeys := fixture.calls()
	if len(invokeKeys) != 1 || len(reconcileKeys) != 1 || invokeKeys[0] == "" || invokeKeys[0] != reconcileKeys[0] {
		t.Fatalf("external write was not reconciled exactly once with its original key: invokes=%q reconciles=%q", invokeKeys, reconcileKeys)
	}
	var effectStatus, effectMutability string
	var effectCount int
	effectQuery := "SELECT MIN(status),MIN(effect_mutability),COUNT(*) FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_run_effects") + " WHERE run_namespace='conversation' AND run_id=$1 AND effect_kind='tool'"
	if err = postgresql.Database().QueryRowContext(t.Context(), effectQuery, run.ID).Scan(&effectStatus, &effectMutability, &effectCount); err != nil {
		t.Fatalf("read reconciled external-write Effect: %v", err)
	}
	if effectStatus != "succeeded" || effectMutability != "write" || effectCount != 1 {
		t.Fatalf("reconciled external-write Effect is invalid: status=%q mutability=%q count=%d", effectStatus, effectMutability, effectCount)
	}
	messages, err := secondService.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{}, authority)
	if err != nil || len(messages.Items) != 2 || messages.Items[1].Content != "external write reconciled exactly once" {
		t.Fatalf("reconciled external-write messages=%+v err=%v", messages, err)
	}
	if err = secondBinding.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	secondBindingOpen = false
	stopCtx, cancelStop := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.stop(stopCtx)
	cancelStop()
	secondCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	beforeLog, err := summarizeRecoveryDrillLog("write_before_kill", firstLogPath)
	if err != nil {
		t.Fatal(err)
	}
	afterLog, err := summarizeRecoveryDrillLog("write_after_kill", secondLogPath)
	if err != nil {
		t.Fatal(err)
	}
	if beforeLog.Errors != 0 || afterLog.Errors != 0 {
		t.Fatalf("recovery write process logged errors: before=%+v after=%+v", beforeLog, afterLog)
	}
	var postgresqlVersion string
	if err = postgresql.Database().QueryRowContext(t.Context(), "SHOW server_version").Scan(&postgresqlVersion); err != nil {
		t.Fatalf("read recovery write PostgreSQL version: %v", err)
	}
	keyDigest := sha256.Sum256([]byte(invokeKeys[0]))
	evidence := recoveryWriteDrillEvidence{
		SchemaVersion: 1, Status: "passed", GeneratedAt: time.Now().UTC(), DurationMilliseconds: time.Since(startedAt).Milliseconds(), PostgreSQLVersion: postgresqlVersion,
		SingleServiceSequential: true, SameAddress: true, SameDatabaseSchema: true, BeforeKill: beforeKill, AfterKill: afterKill, AfterRecovery: finalState,
		BeforeKillWriteExecuting: executingWrite, BeforeKillWriteSettled: settledWrite, AfterKillWriteExecuting: afterKillExecutingWrite, AfterKillWriteSettled: afterKillSettledWrite,
		ExternalWriteCalls: len(invokeKeys), ReconcileCalls: len(reconcileKeys), StableIdempotencyKey: invokeKeys[0] == reconcileKeys[0], IdempotencyKeySHA256: hex.EncodeToString(keyDigest[:]),
		WriteEffectCount: effectCount, ConversationMessages: len(messages.Items), Logs: []recoveryDrillLogSummary{beforeLog, afterLog},
	}
	if err = writeRecoveryDrillEvidence(os.Getenv("DOMAINRY_WRITE_RECOVERY_EVIDENCE_PATH"), evidence); err != nil {
		t.Fatal(err)
	}
}

type recoveryProjectionHandler struct {
	table string
}

func (recoveryProjectionHandler) HandlerKey() string { return "recovery_projection" }

func (handler recoveryProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []agentharness.ProjectionMutation) error {
	if strings.TrimSpace(handler.table) == "" || len(mutations) != 1 {
		return fmt.Errorf("recovery projection batch is invalid")
	}
	mutation := mutations[0]
	if mutation.HandlerKey != handler.HandlerKey() || mutation.Payload.Contract() != "recovery.projection" || mutation.Payload.Version() != 1 {
		return fmt.Errorf("recovery projection contract is invalid")
	}
	if _, err := executor.ExecContext(ctx, "INSERT INTO "+handler.table+" (idempotency_key,payload_digest) VALUES ($1,$2)", mutation.IdempotencyKey, string(mutation.Payload.Digest())); err != nil {
		return fmt.Errorf("insert recovery projection batch: %w", err)
	}
	return nil
}

func startRecoveryProjectionProcess(projectRoot, dsn, schema, logPath string) (*recoveryDrillAgentProcess, error) {
	binary, err := filepath.Abs(os.Args[0])
	if err != nil {
		return nil, fmt.Errorf("resolve recovery projection test binary: %w", err)
	}
	command := exec.Command(binary, "-test.run=^TestRecoveryProjectionAtomicityHelperProcess$", "-test.v")
	command.Dir = projectRoot
	command.Env = append(os.Environ(),
		"DOMAINRY_RECOVERY_PROJECTION_HELPER=1",
		"DOMAINRY_RECOVERY_PROJECTION_DSN="+dsn,
		"DOMAINRY_RECOVERY_PROJECTION_SCHEMA="+schema,
	)
	return startRecoveryDrillProcess(command, logPath)
}

func TestRecoveryProjectionAtomicityHelperProcess(t *testing.T) {
	if os.Getenv("DOMAINRY_RECOVERY_PROJECTION_HELPER") != "1" {
		t.Skip("recovery projection helper is started only by its process drill")
	}
	if err := runRecoveryProjectionAtomicityHelper(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func runRecoveryProjectionAtomicityHelper(ctx context.Context) (runErr error) {
	dsn := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_PROJECTION_DSN"))
	schema := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_PROJECTION_SCHEMA"))
	if dsn == "" || schema == "" {
		return fmt.Errorf("recovery projection helper DSN and schema are required")
	}
	database, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open recovery projection PostgreSQL: %w", err)
	}
	defer func() { runErr = errors.Join(runErr, database.Close()) }()
	if err = database.PingContext(ctx); err != nil {
		return fmt.Errorf("connect recovery projection PostgreSQL: %w", err)
	}
	renderer, err := agentpersistence.Renderer("postgres", schema)
	if err != nil {
		return fmt.Errorf("create recovery projection renderer: %w", err)
	}
	store, err := agentpersistence.NewAgentStore(database, renderer, "postgres", "runtime")
	if err != nil {
		return fmt.Errorf("create recovery projection Agent store: %w", err)
	}
	commits, err := agentstore.NewHarnessCommitStore(store, recoveryProjectionHandler{table: qualifiedRecoveryDrillTable(schema, "_recovery_projection_atomic")})
	if err != nil {
		return fmt.Errorf("assemble recovery projection commit store: %w", err)
	}
	state, err := agentharness.NewState(agentharness.RunID("projection-atomic-run"))
	if err != nil {
		return fmt.Errorf("create recovery projection Harness state: %w", err)
	}
	decision, err := agentharness.NewStateMachineKernel().Advance(state, agentharness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		return fmt.Errorf("compile recovery projection decision: %w", err)
	}
	payload, err := agentharness.FreezeInputSnapshot("recovery.projection", 1, map[string]any{"run_id": "projection-atomic-run"})
	if err != nil {
		return fmt.Errorf("freeze recovery projection payload: %w", err)
	}
	request := agentharness.CommitRequest{
		RunNamespace: "conversation", ScopeKey: "projection-atomic-scope", ExpectedRevision: 0,
		Fence: agentharness.LeaseFence{Owner: "projection-atomic-worker", Token: 1}, Decision: decision,
		Projections: []agentharness.ProjectionMutation{{HandlerKey: "recovery_projection", IdempotencyKey: "projection-atomic-1", Payload: payload}},
	}
	if _, err = commits.CommitDecision(ctx, request); err != nil {
		return fmt.Errorf("commit recovery projection decision: %w", err)
	}
	return nil
}

func seedRecoveryProjectionRun(ctx context.Context, database *sql.DB, schema string) error {
	state, err := agentharness.NewState(agentharness.RunID("projection-atomic-run"))
	if err != nil {
		return fmt.Errorf("create recovery projection seed state: %w", err)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode recovery projection seed state: %w", err)
	}
	statement := "INSERT INTO " + qualifiedRecoveryDrillTable(schema, "_agent_runs") + " (run_kind,scope_key,tenant_id,run_id,idempotency_key,status,lease_owner,fencing_token,harness_envelope_json,harness_release_digest,kernel_revision,kernel_state_json,kernel_commit_digest,kernel_lease_owner,kernel_fencing_token,payload_json,created_at,updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)"
	if _, err = database.ExecContext(ctx, statement,
		"conversation", "projection-atomic-scope", "tenant", "projection-atomic-run", "projection-atomic-run", "running", "projection-atomic-worker", int64(1),
		[]byte(`{}`), string(agentharness.DevelopmentReleaseDigest()), int64(0), raw, string(agentharness.NewDigest(raw)), "projection-atomic-worker", int64(1), []byte(`{}`), int64(1), int64(1),
	); err != nil {
		return fmt.Errorf("insert recovery projection seed Run: %w", err)
	}
	return nil
}

func readRecoveryProjectionState(ctx context.Context, database *sql.DB, schema string) (recoveryProjectionState, error) {
	var state recoveryProjectionState
	runs := qualifiedRecoveryDrillTable(schema, "_agent_runs")
	journal := qualifiedRecoveryDrillTable(schema, "_agent_run_journal")
	projection := qualifiedRecoveryDrillTable(schema, "_recovery_projection_atomic")
	statement := "SELECT r.kernel_revision," +
		"(SELECT COUNT(*) FROM " + journal + " j WHERE j.run_namespace='conversation' AND j.run_id=r.run_id)," +
		"(SELECT COUNT(*) FROM " + projection + ") " +
		"FROM " + runs + " r WHERE r.run_kind='conversation' AND r.run_id='projection-atomic-run'"
	if err := database.QueryRowContext(ctx, statement).Scan(&state.KernelRevision, &state.JournalRows, &state.ProjectionRows); err != nil {
		return state, fmt.Errorf("read recovery projection atomic state: %w", err)
	}
	return state, nil
}

func TestHarnessDecisionAndProjectionRemainAtomicAcrossProcessCrash(t *testing.T) {
	startedAt := time.Now().UTC()
	postgresql := databasetest.OpenPostgreSQL(t)
	_ = openRecoveryDrillAgentStore(t, postgresql)
	projectionTable := qualifiedRecoveryDrillTable(postgresql.Schema(), "_recovery_projection_atomic")
	if _, err := postgresql.Database().ExecContext(t.Context(), "CREATE TABLE "+projectionTable+" (idempotency_key TEXT PRIMARY KEY,payload_digest TEXT NOT NULL)"); err != nil {
		t.Fatalf("create recovery projection table: %v", err)
	}
	if err := seedRecoveryProjectionRun(t.Context(), postgresql.Database(), postgresql.Schema()); err != nil {
		t.Fatal(err)
	}
	beforeCrash, err := readRecoveryProjectionState(t.Context(), postgresql.Database(), postgresql.Schema())
	if err != nil {
		t.Fatal(err)
	}
	if beforeCrash != (recoveryProjectionState{}) {
		t.Fatalf("recovery projection seed is not empty: %+v", beforeCrash)
	}
	lockTx, err := postgresql.Database().BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	lockReleased := false
	defer func() {
		if !lockReleased {
			if rollbackErr := lockTx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
				t.Errorf("release recovery projection table lock: %v", rollbackErr)
			}
		}
	}()
	if _, err = lockTx.ExecContext(t.Context(), "LOCK TABLE "+projectionTable+" IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatalf("lock recovery projection table: %v", err)
	}
	projectRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	logDirectory := t.TempDir()
	beforeLogPath := filepath.Join(logDirectory, "projection-before-crash.log")
	first, err := startRecoveryProjectionProcess(projectRoot, postgresql.DSN(), postgresql.Schema(), beforeLogPath)
	if err != nil {
		t.Fatal(err)
	}
	firstCleanup := true
	t.Cleanup(func() {
		if firstCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := first.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup recovery projection crash process: %v", cleanupErr)
			}
		}
	})
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 5*time.Second)
	err = waitForRecoveryDrillTableLock(waitCtx, postgresql.Database(), postgresql.Schema(), "_recovery_projection_atomic")
	cancelWait()
	if err != nil {
		logBytes, logErr := recoveryDrillLogTail(first.logPath, recoveryProcessDiagnosticBytes)
		t.Fatalf("%v; log_error=%v\n%s", err, logErr, logBytes)
	}
	killCtx, cancelKill := context.WithTimeout(t.Context(), 5*time.Second)
	err = first.kill(killCtx)
	cancelKill()
	firstCleanup = false
	if err != nil {
		t.Fatal(err)
	}
	if err = lockTx.Rollback(); err != nil {
		t.Fatal(err)
	}
	lockReleased = true
	afterCrash, err := readRecoveryProjectionState(t.Context(), postgresql.Database(), postgresql.Schema())
	if err != nil {
		t.Fatal(err)
	}
	if afterCrash != beforeCrash {
		t.Fatalf("process crash split the decision and projection transaction: before=%+v after=%+v", beforeCrash, afterCrash)
	}

	afterLogPath := filepath.Join(logDirectory, "projection-after-crash.log")
	second, err := startRecoveryProjectionProcess(projectRoot, postgresql.DSN(), postgresql.Schema(), afterLogPath)
	if err != nil {
		t.Fatal(err)
	}
	secondCleanup := true
	t.Cleanup(func() {
		if secondCleanup {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if cleanupErr := second.kill(ctx); cleanupErr != nil {
				t.Errorf("cleanup recovery projection retry process: %v", cleanupErr)
			}
		}
	})
	completeCtx, cancelComplete := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	err = second.wait(completeCtx)
	cancelComplete()
	secondCleanup = false
	if err != nil {
		logBytes, logErr := recoveryDrillLogTail(second.logPath, recoveryProcessDiagnosticBytes)
		t.Fatalf("retry recovery projection decision: %v; log_error=%v\n%s", err, logErr, logBytes)
	}
	afterRetry, err := readRecoveryProjectionState(t.Context(), postgresql.Database(), postgresql.Schema())
	if err != nil {
		t.Fatal(err)
	}
	if afterRetry.KernelRevision != 1 || afterRetry.JournalRows != 1 || afterRetry.ProjectionRows != 1 {
		t.Fatalf("retried decision and projection did not commit exactly once: %+v", afterRetry)
	}
	beforeLog, err := summarizeRecoveryDrillLog("projection_before_crash", beforeLogPath)
	if err != nil {
		t.Fatal(err)
	}
	afterLog, err := summarizeRecoveryDrillLog("projection_after_crash", afterLogPath)
	if err != nil {
		t.Fatal(err)
	}
	if beforeLog.Errors != 0 || afterLog.Errors != 0 {
		t.Fatalf("recovery projection process logged errors: before=%+v after=%+v", beforeLog, afterLog)
	}
	var postgresqlVersion string
	if err = postgresql.Database().QueryRowContext(t.Context(), "SHOW server_version").Scan(&postgresqlVersion); err != nil {
		t.Fatalf("read recovery projection PostgreSQL version: %v", err)
	}
	evidence := recoveryProjectionEvidence{
		SchemaVersion: 1, Status: "passed", GeneratedAt: time.Now().UTC(), DurationMilliseconds: time.Since(startedAt).Milliseconds(), PostgreSQLVersion: postgresqlVersion,
		AtomicTransaction: true, BeforeCrash: beforeCrash, AfterCrash: afterCrash, AfterRetry: afterRetry, CrashProcessReaped: true,
		Logs: []recoveryDrillLogSummary{beforeLog, afterLog},
	}
	if err = writeRecoveryDrillEvidence(os.Getenv("DOMAINRY_PROJECTION_RECOVERY_EVIDENCE_PATH"), evidence); err != nil {
		t.Fatal(err)
	}
}

const recoveryBatchSize = 10

type recoveryBatchEffectHandler struct {
	database   *sql.DB
	schema     string
	scenario   string
	descriptor harnessports.EffectDescriptor
}

func newRecoveryBatchEffectHandler(database *sql.DB, schema, scenario string) (*recoveryBatchEffectHandler, error) {
	if database == nil || strings.TrimSpace(schema) == "" || strings.TrimSpace(scenario) == "" {
		return nil, fmt.Errorf("recovery batch Effect handler configuration is invalid")
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: agentharness.EffectKindTool, HandlerKey: "recovery_batch_write", Version: "1", ResourceClass: "recovery_batch",
		Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyReconcile,
		CommitPoint: "external_batch_committed", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true, SupportsBatchPrepare: true, SupportsBatchExecute: true, SupportsBatchReconcile: true, SupportsCommutativeWrite: true,
	})
	if err != nil {
		return nil, fmt.Errorf("compile recovery batch Effect descriptor: %w", err)
	}
	return &recoveryBatchEffectHandler{database: database, schema: schema, scenario: scenario, descriptor: descriptor}, nil
}

func (handler *recoveryBatchEffectHandler) Describe() harnessports.EffectDescriptor {
	if handler == nil {
		return harnessports.EffectDescriptor{}
	}
	return handler.descriptor
}

func (handler *recoveryBatchEffectHandler) Prepare(_ context.Context, _ agentharness.EffectRequest) (agentharness.PreparedEffect, error) {
	return agentharness.PreparedEffect{}, fmt.Errorf("recovery batch Effect used a forbidden single-item Prepare")
}

func (handler *recoveryBatchEffectHandler) Execute(_ context.Context, _ agentharness.PreparedEffect) (harnessports.EffectResult, error) {
	return harnessports.EffectResult{}, fmt.Errorf("recovery batch Effect used a forbidden single-item Execute")
}

func (handler *recoveryBatchEffectHandler) Reconcile(_ context.Context, _ agentharness.PreparedEffect) (harnessports.EffectResult, error) {
	return harnessports.EffectResult{}, fmt.Errorf("recovery batch Effect used a forbidden single-item Reconcile")
}

func (handler *recoveryBatchEffectHandler) PrepareBatch(_ context.Context, requests []agentharness.EffectRequest) ([]harnessports.EffectPreparationOutcome, error) {
	if len(requests) != recoveryBatchSize {
		return nil, fmt.Errorf("recovery batch Prepare cardinality is %d, want %d", len(requests), recoveryBatchSize)
	}
	outcomes := make([]harnessports.EffectPreparationOutcome, len(requests))
	for index, request := range requests {
		authorization, err := agentharness.FreezeInputSnapshot("recovery.batch-authorization", 1, map[string]any{"effect_id": request.ID})
		if err != nil {
			return nil, fmt.Errorf("freeze recovery batch authorization at index %d: %w", index, err)
		}
		plan, err := agentharness.FreezeInputSnapshot("recovery.batch-plan", 1, map[string]any{"idempotency_key": request.IdempotencyKey})
		if err != nil {
			return nil, fmt.Errorf("freeze recovery batch plan at index %d: %w", index, err)
		}
		prepared, err := harnessports.NewPreparedEffect(request, handler.descriptor, authorization, plan)
		if err != nil {
			return nil, fmt.Errorf("prepare recovery batch Effect at index %d: %w", index, err)
		}
		outcomes[index] = harnessports.EffectPreparationOutcome{Index: index, EffectID: request.ID, Prepared: prepared}
	}
	return outcomes, nil
}

func (handler *recoveryBatchEffectHandler) VerifyCommutativeBatch(_ context.Context, effects []agentharness.PreparedEffect) error {
	if len(effects) != recoveryBatchSize {
		return fmt.Errorf("recovery commutative batch cardinality is %d, want %d", len(effects), recoveryBatchSize)
	}
	keys := make(map[string]struct{}, len(effects))
	for _, effect := range effects {
		key := effect.Request().IdempotencyKey
		if _, exists := keys[key]; exists {
			return fmt.Errorf("recovery commutative batch contains duplicate idempotency key")
		}
		keys[key] = struct{}{}
	}
	return nil
}

func (handler *recoveryBatchEffectHandler) ExecuteBatch(ctx context.Context, effects []agentharness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	if len(effects) != recoveryBatchSize {
		return nil, fmt.Errorf("recovery ExecuteBatch cardinality is %d, want %d", len(effects), recoveryBatchSize)
	}
	if err := handler.storeExternalReceipts(ctx, effects); err != nil {
		return nil, err
	}
	return recoveryBatchOutcomes(effects)
}

func (handler *recoveryBatchEffectHandler) ReconcileBatch(ctx context.Context, effects []agentharness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	if len(effects) != recoveryBatchSize {
		return nil, fmt.Errorf("recovery ReconcileBatch cardinality is %d, want %d", len(effects), recoveryBatchSize)
	}
	keys, err := handler.loadExternalReceipts(ctx, effects)
	if err != nil {
		return nil, err
	}
	if len(keys) != len(effects) {
		return nil, fmt.Errorf("recovery ReconcileBatch found %d receipts, want %d", len(keys), len(effects))
	}
	for _, effect := range effects {
		if _, exists := keys[effect.Request().IdempotencyKey]; !exists {
			return nil, fmt.Errorf("recovery ReconcileBatch receipt is missing for Effect %q", effect.Request().ID)
		}
	}
	return recoveryBatchOutcomes(effects)
}

func (handler *recoveryBatchEffectHandler) storeExternalReceipts(ctx context.Context, effects []agentharness.PreparedEffect) (returnErr error) {
	tx, err := handler.database.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("begin recovery external batch transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback recovery external batch transaction: %w", rollbackErr))
		}
	}()
	calls := qualifiedRecoveryDrillTable(handler.schema, "_recovery_batch_calls")
	if _, err = tx.ExecContext(ctx, "INSERT INTO "+calls+" (scenario,operation,item_count) VALUES ($1,'execute',$2)", handler.scenario, len(effects)); err != nil {
		return fmt.Errorf("record recovery external ExecuteBatch: %w", err)
	}
	receipts := qualifiedRecoveryDrillTable(handler.schema, "_recovery_batch_receipts")
	var statement strings.Builder
	statement.WriteString("INSERT INTO ")
	statement.WriteString(receipts)
	statement.WriteString(" (scenario,idempotency_key) VALUES ")
	arguments := make([]any, 0, len(effects)*2)
	for index, effect := range effects {
		if index > 0 {
			statement.WriteByte(',')
		}
		base := index*2 + 1
		fmt.Fprintf(&statement, "($%d,$%d)", base, base+1)
		arguments = append(arguments, handler.scenario, effect.Request().IdempotencyKey)
	}
	statement.WriteString(" ON CONFLICT (scenario,idempotency_key) DO NOTHING")
	result, err := tx.ExecContext(ctx, statement.String(), arguments...)
	if err != nil {
		return fmt.Errorf("persist recovery external receipt batch: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read recovery external receipt batch rows: %w", err)
	}
	if rows != int64(len(effects)) {
		return fmt.Errorf("recovery external receipt batch inserted %d rows, want %d", rows, len(effects))
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit recovery external batch transaction: %w", err)
	}
	return nil
}

func (handler *recoveryBatchEffectHandler) loadExternalReceipts(ctx context.Context, effects []agentharness.PreparedEffect) (keys map[string]struct{}, returnErr error) {
	tx, err := handler.database.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted, ReadOnly: false})
	if err != nil {
		return nil, fmt.Errorf("begin recovery external reconcile transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback recovery external reconcile transaction: %w", rollbackErr))
		}
	}()
	calls := qualifiedRecoveryDrillTable(handler.schema, "_recovery_batch_calls")
	if _, err = tx.ExecContext(ctx, "INSERT INTO "+calls+" (scenario,operation,item_count) VALUES ($1,'reconcile',$2)", handler.scenario, len(effects)); err != nil {
		return nil, fmt.Errorf("record recovery external ReconcileBatch: %w", err)
	}
	arguments := make([]any, 0, len(effects)+1)
	arguments = append(arguments, handler.scenario)
	var statement strings.Builder
	statement.WriteString("SELECT idempotency_key FROM ")
	statement.WriteString(qualifiedRecoveryDrillTable(handler.schema, "_recovery_batch_receipts"))
	statement.WriteString(" WHERE scenario=$1 AND idempotency_key IN (")
	for index, effect := range effects {
		if index > 0 {
			statement.WriteByte(',')
		}
		fmt.Fprintf(&statement, "$%d", index+2)
		arguments = append(arguments, effect.Request().IdempotencyKey)
	}
	statement.WriteByte(')')
	rows, err := tx.QueryContext(ctx, statement.String(), arguments...)
	if err != nil {
		return nil, fmt.Errorf("query recovery external receipt batch: %w", err)
	}
	keys = make(map[string]struct{}, len(effects))
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			return nil, errors.Join(fmt.Errorf("scan recovery external receipt: %w", err), rows.Close())
		}
		keys[key] = struct{}{}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("read recovery external receipt batch: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit recovery external reconcile transaction: %w", err)
	}
	return keys, nil
}

func recoveryBatchOutcomes(effects []agentharness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	outcomes := make([]harnessports.EffectExecutionOutcome, len(effects))
	for index, effect := range effects {
		request := effect.Request()
		receipt, err := agentharness.FreezeInputSnapshot("recovery.batch-receipt", 1, map[string]any{"effect_id": request.ID})
		if err != nil {
			return nil, fmt.Errorf("freeze recovery batch receipt at index %d: %w", index, err)
		}
		result, err := harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
			Outcome: agentharness.EffectOutcomeSucceeded, Receipt: receipt, ProviderOperation: "external-" + string(request.ID),
			IdempotencyReceipt: request.IdempotencyKey, ExternalVersion: "1",
		})
		if err != nil {
			return nil, fmt.Errorf("compile recovery batch result at index %d: %w", index, err)
		}
		outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: request.ID, Result: result}
	}
	return outcomes, nil
}

func recoveryBatchRequests(scenario string) ([]agentharness.EffectRequest, error) {
	requests := make([]agentharness.EffectRequest, recoveryBatchSize)
	for index := range requests {
		input, err := agentharness.FreezeInputSnapshot("recovery.batch-input", 1, map[string]any{"scenario": scenario, "index": index})
		if err != nil {
			return nil, fmt.Errorf("freeze recovery batch input at index %d: %w", index, err)
		}
		requests[index] = agentharness.EffectRequest{
			ID: agentharness.EffectID(fmt.Sprintf("%s-effect-%02d", scenario, index)), IdempotencyKey: fmt.Sprintf("%s:key:%02d", scenario, index),
			Kind: agentharness.EffectKindTool, HandlerKey: "recovery_batch_write", HandlerVersion: "1", Input: input,
		}
	}
	return requests, nil
}

func startRecoveryBatchProcess(projectRoot, dsn, schema, stage, mode, logPath string) (*recoveryDrillAgentProcess, error) {
	binary, err := filepath.Abs(os.Args[0])
	if err != nil {
		return nil, fmt.Errorf("resolve recovery batch test binary: %w", err)
	}
	command := exec.Command(binary, "-test.run=^TestRecoveryBatchEffectHelperProcess$", "-test.v")
	command.Dir = projectRoot
	command.Env = append(os.Environ(),
		"DOMAINRY_RECOVERY_BATCH_HELPER=1",
		"DOMAINRY_RECOVERY_BATCH_DSN="+dsn,
		"DOMAINRY_RECOVERY_BATCH_SCHEMA="+schema,
		"DOMAINRY_RECOVERY_BATCH_STAGE="+stage,
		"DOMAINRY_RECOVERY_BATCH_MODE="+mode,
	)
	return startRecoveryDrillProcess(command, logPath)
}

func TestRecoveryBatchEffectHelperProcess(t *testing.T) {
	if os.Getenv("DOMAINRY_RECOVERY_BATCH_HELPER") != "1" {
		t.Skip("recovery batch helper is started only by its process drill")
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := runRecoveryBatchEffectHelper(ctx); err != nil {
		t.Fatal(err)
	}
}

func runRecoveryBatchEffectHelper(ctx context.Context) (runErr error) {
	dsn := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_BATCH_DSN"))
	schema := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_BATCH_SCHEMA"))
	stage := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_BATCH_STAGE"))
	mode := strings.TrimSpace(os.Getenv("DOMAINRY_RECOVERY_BATCH_MODE"))
	if dsn == "" || schema == "" || (stage != "dispatch" && stage != "started" && stage != "settled") || (mode != "before" && mode != "recover") {
		return fmt.Errorf("recovery batch helper configuration is invalid")
	}
	database, err := sql.Open("pgx", dsn)
	if err != nil {
		return fmt.Errorf("open recovery batch PostgreSQL: %w", err)
	}
	defer func() { runErr = errors.Join(runErr, database.Close()) }()
	if err = database.PingContext(ctx); err != nil {
		return fmt.Errorf("connect recovery batch PostgreSQL: %w", err)
	}
	renderer, err := agentpersistence.Renderer("postgres", schema)
	if err != nil {
		return fmt.Errorf("create recovery batch renderer: %w", err)
	}
	store, err := agentpersistence.NewAgentStore(database, renderer, "postgres", "runtime")
	if err != nil {
		return fmt.Errorf("create recovery batch Agent store: %w", err)
	}
	commits, err := agentstore.NewHarnessCommitStore(store)
	if err != nil {
		return fmt.Errorf("assemble recovery batch commit store: %w", err)
	}
	stores, err := harnessports.NewRunStores(commits, commits)
	if err != nil {
		return fmt.Errorf("assemble recovery batch Run stores: %w", err)
	}
	runRuntime, err := agentexecution.NewRunRuntime(agentharness.NewStateMachineKernel(), stores, agentexecution.WallClock{})
	if err != nil {
		return fmt.Errorf("assemble recovery batch Run Runtime: %w", err)
	}
	handler, err := newRecoveryBatchEffectHandler(database, schema, stage)
	if err != nil {
		return err
	}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		return fmt.Errorf("assemble recovery batch Effect registry: %w", err)
	}
	dispatcher, err := agentexecution.NewEffectDispatcher(registry)
	if err != nil {
		return fmt.Errorf("assemble recovery batch Effect dispatcher: %w", err)
	}
	effectRuntime, err := agentexecution.NewEffectRuntime(dispatcher, 5*time.Second)
	if err != nil {
		return fmt.Errorf("assemble recovery batch Effect Runtime: %w", err)
	}
	requests, err := recoveryBatchRequests(stage)
	if err != nil {
		return err
	}
	lease := agentexecution.RunLease{
		Namespace: "conversation", ScopeKey: "recovery-batch-" + stage, RunID: agentharness.RunID("recovery-batch-" + stage),
		Fence: agentharness.LeaseFence{Owner: "recovery-batch-worker", Token: 1},
	}
	session, err := runRuntime.Open(ctx, lease)
	if err != nil {
		return fmt.Errorf("open recovery batch Run: %w", err)
	}
	if mode == "recover" {
		_, err = effectRuntime.RunBatch(ctx, session, requests, agentexecution.EffectDecisionParticipants{})
		if stage == "settled" && errors.Is(err, agentexecution.ErrEffectAlreadySettled) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("recover %s Effect batch: %w", stage, err)
		}
		return nil
	}
	if _, err = session.Start(ctx, agentexecution.DecisionParticipants{}); err != nil {
		return fmt.Errorf("start recovery batch Run: %w", err)
	}
	if stage == "settled" {
		if _, err = effectRuntime.RunBatch(ctx, session, requests, agentexecution.EffectDecisionParticipants{}); err != nil {
			return fmt.Errorf("settle recovery Effect batch before crash: %w", err)
		}
		<-ctx.Done()
		return fmt.Errorf("recovery settled batch helper stopped without SIGKILL: %w", ctx.Err())
	}
	preparation, err := dispatcher.PrepareBatch(ctx, requests)
	if err != nil {
		return fmt.Errorf("prepare recovery Effect batch before crash: %w", err)
	}
	prepared := make([]agentharness.PreparedEffect, len(preparation))
	ids := make([]agentharness.EffectID, len(preparation))
	for index, outcome := range preparation {
		if outcome.Err != nil {
			return fmt.Errorf("prepare recovery Effect at index %d: %w", index, outcome.Err)
		}
		if !outcome.Prepared.Valid() {
			return fmt.Errorf("prepare recovery Effect at index %d returned an invalid plan", index)
		}
		prepared[index], ids[index] = outcome.Prepared, outcome.EffectID
	}
	if _, err = session.Dispatch(ctx, prepared, agentexecution.DecisionParticipants{}); err != nil {
		return fmt.Errorf("dispatch recovery Effect batch before crash: %w", err)
	}
	if stage == "dispatch" {
		<-ctx.Done()
		return fmt.Errorf("recovery dispatch batch helper stopped without SIGKILL: %w", ctx.Err())
	}
	if _, err = session.StartEffects(ctx, ids, agentexecution.DecisionParticipants{}); err != nil {
		return fmt.Errorf("start recovery Effect batch before crash: %w", err)
	}
	outcomes, err := handler.ExecuteBatch(ctx, prepared)
	if err != nil {
		return fmt.Errorf("execute recovery Effect batch before crash: %w", err)
	}
	if len(outcomes) != recoveryBatchSize {
		return fmt.Errorf("execute recovery Effect batch before crash returned %d outcomes, want %d", len(outcomes), recoveryBatchSize)
	}
	<-ctx.Done()
	return fmt.Errorf("recovery started batch helper stopped without SIGKILL: %w", ctx.Err())
}

func seedRecoveryBatchRun(ctx context.Context, database *sql.DB, schema, stage string) error {
	runID := "recovery-batch-" + stage
	state, err := agentharness.NewState(agentharness.RunID(runID))
	if err != nil {
		return fmt.Errorf("create %s recovery batch seed state: %w", stage, err)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("encode %s recovery batch seed state: %w", stage, err)
	}
	statement := "INSERT INTO " + qualifiedRecoveryDrillTable(schema, "_agent_runs") + " (run_kind,scope_key,tenant_id,run_id,idempotency_key,status,lease_owner,fencing_token,harness_envelope_json,harness_release_digest,kernel_revision,kernel_state_json,kernel_commit_digest,kernel_lease_owner,kernel_fencing_token,payload_json,created_at,updated_at) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)"
	if _, err = database.ExecContext(ctx, statement,
		"conversation", runID, "tenant", runID, runID, "running", "recovery-batch-worker", int64(1), []byte(`{}`), string(agentharness.DevelopmentReleaseDigest()),
		int64(0), raw, string(agentharness.NewDigest(raw)), "recovery-batch-worker", int64(1), []byte(`{}`), int64(1), int64(1),
	); err != nil {
		return fmt.Errorf("insert %s recovery batch seed Run: %w", stage, err)
	}
	return nil
}

func readRecoveryBatchStageState(ctx context.Context, database *sql.DB, schema, stage string) (recoveryBatchStageState, error) {
	var state recoveryBatchStageState
	runID := "recovery-batch-" + stage
	runs := qualifiedRecoveryDrillTable(schema, "_agent_runs")
	effects := qualifiedRecoveryDrillTable(schema, "_agent_run_effects")
	journal := qualifiedRecoveryDrillTable(schema, "_agent_run_journal")
	calls := qualifiedRecoveryDrillTable(schema, "_recovery_batch_calls")
	receipts := qualifiedRecoveryDrillTable(schema, "_recovery_batch_receipts")
	statement := "SELECT r.kernel_revision," +
		"(SELECT COUNT(*) FROM " + effects + " e WHERE e.run_namespace='conversation' AND e.run_id=r.run_id AND e.status='prepared')," +
		"(SELECT COUNT(*) FROM " + effects + " e WHERE e.run_namespace='conversation' AND e.run_id=r.run_id AND e.status='executing')," +
		"(SELECT COUNT(*) FROM " + effects + " e WHERE e.run_namespace='conversation' AND e.run_id=r.run_id AND e.status='succeeded')," +
		"(SELECT COUNT(*) FROM " + journal + " j WHERE j.run_namespace='conversation' AND j.run_id=r.run_id AND j.signal_kind='dispatch')," +
		"(SELECT COUNT(*) FROM " + journal + " j WHERE j.run_namespace='conversation' AND j.run_id=r.run_id AND j.signal_kind='effects_started')," +
		"(SELECT COUNT(*) FROM " + journal + " j WHERE j.run_namespace='conversation' AND j.run_id=r.run_id AND j.signal_kind='effects_settled')," +
		"(SELECT COUNT(*) FROM " + calls + " c WHERE c.scenario=$1 AND c.operation='execute')," +
		"(SELECT COUNT(*) FROM " + calls + " c WHERE c.scenario=$1 AND c.operation='reconcile')," +
		"(SELECT COUNT(*) FROM " + receipts + " x WHERE x.scenario=$1) " +
		"FROM " + runs + " r WHERE r.run_kind='conversation' AND r.run_id=$2"
	if err := database.QueryRowContext(ctx, statement, stage, runID).Scan(
		&state.KernelRevision, &state.Prepared, &state.Executing, &state.Succeeded,
		&state.DispatchRows, &state.StartedRows, &state.SettledRows, &state.ExecuteBatches, &state.ReconcileBatches, &state.ExternalReceipts,
	); err != nil {
		return state, fmt.Errorf("read %s recovery batch stage: %w", stage, err)
	}
	return state, nil
}

func waitForRecoveryBatchStage(ctx context.Context, database *sql.DB, schema, stage string) (recoveryBatchStageState, error) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		state, err := readRecoveryBatchStageState(ctx, database, schema, stage)
		if err != nil {
			return state, err
		}
		ready := stage == "dispatch" && state.KernelRevision == 2 && state.Prepared == recoveryBatchSize && state.ExecuteBatches == 0 && state.ExternalReceipts == 0 ||
			stage == "started" && state.KernelRevision == 3 && state.Executing == recoveryBatchSize && state.ExecuteBatches == 1 && state.ExternalReceipts == recoveryBatchSize ||
			stage == "settled" && state.KernelRevision == 4 && state.Succeeded == recoveryBatchSize && state.ExecuteBatches == 1 && state.ExternalReceipts == recoveryBatchSize
		if ready {
			return state, nil
		}
		select {
		case <-ctx.Done():
			return state, fmt.Errorf("wait for %s recovery batch stage: %w", stage, ctx.Err())
		case <-ticker.C:
		}
	}
}

func TestBatchEffectsRecoverAcrossDispatchStartedAndSettledProcessCrashes(t *testing.T) {
	startedAt := time.Now().UTC()
	postgresql := databasetest.OpenPostgreSQL(t)
	_ = openRecoveryDrillAgentStore(t, postgresql)
	calls := qualifiedRecoveryDrillTable(postgresql.Schema(), "_recovery_batch_calls")
	receipts := qualifiedRecoveryDrillTable(postgresql.Schema(), "_recovery_batch_receipts")
	if _, err := postgresql.Database().ExecContext(t.Context(), "CREATE TABLE "+calls+" (id BIGSERIAL PRIMARY KEY,scenario TEXT NOT NULL,operation TEXT NOT NULL,item_count BIGINT NOT NULL)"); err != nil {
		t.Fatalf("create recovery batch call ledger: %v", err)
	}
	if _, err := postgresql.Database().ExecContext(t.Context(), "CREATE TABLE "+receipts+" (scenario TEXT NOT NULL,idempotency_key TEXT NOT NULL,PRIMARY KEY (scenario,idempotency_key))"); err != nil {
		t.Fatalf("create recovery batch external receipts: %v", err)
	}
	projectRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	logDirectory := t.TempDir()
	evidence := recoveryBatchEvidence{
		SchemaVersion: 1, Status: "passed", GeneratedAt: time.Now().UTC(), BatchSize: recoveryBatchSize, SingleServiceSequential: true,
	}
	for _, stage := range []string{"dispatch", "started", "settled"} {
		if err = seedRecoveryBatchRun(t.Context(), postgresql.Database(), postgresql.Schema(), stage); err != nil {
			t.Fatal(err)
		}
		beforeLogPath := filepath.Join(logDirectory, "batch-"+stage+"-before.log")
		before, startErr := startRecoveryBatchProcess(projectRoot, postgresql.DSN(), postgresql.Schema(), stage, "before", beforeLogPath)
		if startErr != nil {
			t.Fatal(startErr)
		}
		beforeCleanup := true
		t.Cleanup(func() {
			if beforeCleanup {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if cleanupErr := before.kill(ctx); cleanupErr != nil {
					t.Errorf("cleanup %s pre-crash batch process: %v", stage, cleanupErr)
				}
			}
		})
		stageCtx, cancelStage := context.WithTimeout(t.Context(), recoveryProcessTimeout)
		beforeCrash, waitErr := waitForRecoveryBatchStage(stageCtx, postgresql.Database(), postgresql.Schema(), stage)
		cancelStage()
		if waitErr != nil {
			logBytes, logErr := recoveryDrillLogTail(before.logPath, recoveryProcessDiagnosticBytes)
			t.Fatalf("%v; state=%+v log_error=%v\n%s", waitErr, beforeCrash, logErr, logBytes)
		}
		killCtx, cancelKill := context.WithTimeout(t.Context(), 5*time.Second)
		err = before.kill(killCtx)
		cancelKill()
		beforeCleanup = false
		if err != nil {
			t.Fatal(err)
		}
		afterCrash, err := readRecoveryBatchStageState(t.Context(), postgresql.Database(), postgresql.Schema(), stage)
		if err != nil {
			t.Fatal(err)
		}
		if afterCrash != beforeCrash {
			t.Fatalf("%s process crash changed its durable batch boundary: before=%+v after=%+v", stage, beforeCrash, afterCrash)
		}

		afterLogPath := filepath.Join(logDirectory, "batch-"+stage+"-after.log")
		after, startErr := startRecoveryBatchProcess(projectRoot, postgresql.DSN(), postgresql.Schema(), stage, "recover", afterLogPath)
		if startErr != nil {
			t.Fatal(startErr)
		}
		afterCleanup := true
		t.Cleanup(func() {
			if afterCleanup {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if cleanupErr := after.kill(ctx); cleanupErr != nil {
					t.Errorf("cleanup %s recovery batch process: %v", stage, cleanupErr)
				}
			}
		})
		recoverCtx, cancelRecover := context.WithTimeout(t.Context(), recoveryProcessTimeout)
		err = after.wait(recoverCtx)
		cancelRecover()
		afterCleanup = false
		if err != nil {
			logBytes, logErr := recoveryDrillLogTail(after.logPath, recoveryProcessDiagnosticBytes)
			t.Fatalf("recover %s batch process: %v; log_error=%v\n%s", stage, err, logErr, logBytes)
		}
		afterRecovery, err := readRecoveryBatchStageState(t.Context(), postgresql.Database(), postgresql.Schema(), stage)
		if err != nil {
			t.Fatal(err)
		}
		wantReconcile := 0
		if stage == "started" {
			wantReconcile = 1
		}
		if afterRecovery.KernelRevision != 4 || afterRecovery.Prepared != 0 || afterRecovery.Executing != 0 || afterRecovery.Succeeded != recoveryBatchSize ||
			afterRecovery.DispatchRows != 1 || afterRecovery.StartedRows != 1 || afterRecovery.SettledRows != 1 || afterRecovery.ExecuteBatches != 1 ||
			afterRecovery.ReconcileBatches != wantReconcile || afterRecovery.ExternalReceipts != recoveryBatchSize {
			t.Fatalf("%s recovery did not preserve one true batch lifecycle: %+v", stage, afterRecovery)
		}
		beforeLog, err := summarizeRecoveryDrillLog("batch_"+stage+"_before", beforeLogPath)
		if err != nil {
			t.Fatal(err)
		}
		afterLog, err := summarizeRecoveryDrillLog("batch_"+stage+"_after", afterLogPath)
		if err != nil {
			t.Fatal(err)
		}
		if beforeLog.Errors != 0 || afterLog.Errors != 0 {
			t.Fatalf("%s recovery batch process logged errors: before=%+v after=%+v", stage, beforeLog, afterLog)
		}
		evidence.Stages = append(evidence.Stages, recoveryBatchStageEvidence{
			Stage: stage, BeforeCrash: beforeCrash, AfterCrash: afterCrash, AfterRecovery: afterRecovery, BeforeLog: beforeLog, AfterLog: afterLog,
		})
	}
	if err = postgresql.Database().QueryRowContext(t.Context(), "SHOW server_version").Scan(&evidence.PostgreSQLVersion); err != nil {
		t.Fatalf("read recovery batch PostgreSQL version: %v", err)
	}
	evidence.DurationMilliseconds = time.Since(startedAt).Milliseconds()
	if err = writeRecoveryDrillEvidence(os.Getenv("DOMAINRY_BATCH_RECOVERY_EVIDENCE_PATH"), evidence); err != nil {
		t.Fatal(err)
	}
}

func openRecoveryDrillAgentStore(t *testing.T, postgresql *databasetest.PostgreSQL) *agentstore.Store {
	t.Helper()
	if err := agentpersistence.EnsureSchema(t.Context(), postgresql.Database(), "postgres", postgresql.Schema()); err != nil {
		t.Fatalf("ensure recovery-drill PostgreSQL schema: %v", err)
	}
	renderer, err := agentpersistence.Renderer("postgres", postgresql.Schema())
	if err != nil {
		t.Fatalf("create recovery-drill PostgreSQL renderer: %v", err)
	}
	store, err := agentpersistence.NewAgentStore(postgresql.Database(), renderer, "postgres", "runtime")
	if err != nil {
		t.Fatalf("create recovery-drill Agent store: %v", err)
	}
	return store
}

func openRecoveryDrillConversationService(t *testing.T, postgresql *databasetest.PostgreSQL, model agentsdk.ConversationModel, options agentapplication.ConversationOptions) *agentapplication.ConversationService {
	t.Helper()
	store := openRecoveryDrillAgentStore(t, postgresql)
	repository, err := assembleConversationStore(store)
	if err != nil {
		t.Fatalf("assemble recovery-drill Conversation store: %v", err)
	}
	service, err := conversationassembly.NewService(t.Context(), repository, model, "runtime", options)
	if err != nil {
		t.Fatalf("assemble recovery-drill Conversation service: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := service.Close(); closeErr != nil {
			t.Errorf("close recovery-drill Conversation service: %v", closeErr)
		}
	})
	return service
}

func TestEnterpriseServiceDrainsInFlightWriteEffectBeforeShutdown(t *testing.T) {
	postgresql := databasetest.OpenPostgreSQL(t)
	host := newRecoveryDrillWriteToolHost()
	definitions, err := host.ConversationTools(t.Context(), agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"})
	if err != nil {
		t.Fatal(err)
	}
	service := openRecoveryDrillConversationService(t, postgresql, &recoveryDrillWriteModel{}, agentapplication.ConversationOptions{
		ToolHost: host, ToolDefinitions: definitions, Workers: 1, Poll: 10 * time.Millisecond, Lease: 2 * time.Second,
		RunTimeout: time.Minute, ExternalCallTimeout: 30 * time.Second, MaxInputBytes: 8192, MaxOutputBytes: 8192, ContextBytes: 32 << 10,
	})
	transport, err := agentserver.New(agentserver.Config{
		APIKey: "write-drain-key", Conversations: service, ConversationRuntimeID: "runtime", ConversationTenantID: "tenant",
	})
	if err != nil {
		t.Fatal(err)
	}
	admission := newDeployAdmissionGate(transport.Handler())
	httpServer := httptest.NewServer(admission)
	t.Cleanup(httpServer.Close)
	binding, err := agentmodule.NewSaaSFactory(agentmodule.SaaSOptions{BaseURL: httpServer.URL, APIKey: "write-drain-key", Client: httpServer.Client(), Timeout: 5 * time.Second}).OpenSaaS(t.Context(), agentsdk.ApplicationRef{RuntimeID: "runtime"}, executableRuntime("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := binding.Close(context.Background()); closeErr != nil {
			t.Errorf("close write-drain SaaS binding: %v", closeErr)
		}
	})
	remote := binding.(agentsdk.ConversationBinding).Conversations()
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "member"}
	conversation, err := remote.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "write-drain"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := remote.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "write-drain-send", Message: "persist the durable record"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-host.entered:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("write Effect did not enter its external execution")
	}

	var executing, mutability, handler string
	query := "SELECT status,effect_mutability,handler_key FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_run_effects") + " WHERE run_namespace='conversation' AND run_id=$1 AND effect_kind='tool'"
	if err = postgresql.Database().QueryRowContext(t.Context(), query, run.ID).Scan(&executing, &mutability, &handler); err != nil {
		t.Fatalf("read in-flight write Effect: %v", err)
	}
	if executing != "executing" || mutability != "write" || handler != "conversation_tool.write_drain_record" {
		t.Fatalf("in-flight Effect is not the expected durable write: status=%q mutability=%q handler=%q", executing, mutability, handler)
	}

	admission.Stop()
	drainCtx, cancelDrain := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	defer cancelDrain()
	if err = admission.Wait(drainCtx); err != nil {
		t.Fatal(err)
	}
	probe := httptest.NewRecorder()
	admission.ServeHTTP(probe, httptest.NewRequest(http.MethodGet, "/agent/v1/descriptor", nil))
	if probe.Code != http.StatusServiceUnavailable || probe.Header().Get("Retry-After") == "" {
		t.Fatalf("write-drain admission remained open: status=%d retry_after=%q", probe.Code, probe.Header().Get("Retry-After"))
	}
	drained := make(chan error, 1)
	go func() { drained <- service.Drain(drainCtx) }()
	select {
	case drainErr := <-drained:
		t.Fatalf("Drain returned before the write Effect reached a durable boundary: %v", drainErr)
	case <-time.After(100 * time.Millisecond):
	}
	if host.cancelled.Load() {
		t.Fatal("Drain cancelled an in-flight write Effect")
	}
	close(host.release)
	select {
	case err = <-drained:
	case <-drainCtx.Done():
		t.Fatalf("Drain did not return after write settlement: %v", drainCtx.Err())
	}
	if err != nil {
		t.Fatal(err)
	}
	final, err := waitForRecoveryDrillTerminal(t.Context(), service, conversation.ID, run.ID, authority)
	if err != nil {
		t.Fatal(err)
	}
	if final.Status != "completed" || host.invokes.Load() != 1 || host.reconciles.Load() != 0 || host.cancelled.Load() {
		t.Fatalf("write-drain terminal state is invalid: status=%q invokes=%d reconciles=%d cancelled=%t", final.Status, host.invokes.Load(), host.reconciles.Load(), host.cancelled.Load())
	}
	var settled string
	var effectCount int
	query = "SELECT MIN(status),COUNT(*) FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_run_effects") + " WHERE run_namespace='conversation' AND run_id=$1 AND effect_kind='tool' AND effect_mutability='write'"
	if err = postgresql.Database().QueryRowContext(t.Context(), query, run.ID).Scan(&settled, &effectCount); err != nil {
		t.Fatalf("read settled write Effect: %v", err)
	}
	if settled != "succeeded" || effectCount != 1 {
		t.Fatalf("write Effect settlement is invalid: status=%q count=%d", settled, effectCount)
	}
}

type recoveryDrillParentChildSource struct {
	runtime    *agentexecution.RunRuntime
	supervisor *agentexecution.ChildSupervisor
	child      agentexecution.RunLease
	entered    chan struct{}
	release    chan struct{}
	executed   atomic.Bool
	cancelled  atomic.Bool
}

func (*recoveryDrillParentChildSource) Name() string { return "parent_child_drain" }

func (*recoveryDrillParentChildSource) Recover(context.Context) (workerplatform.TickResult, error) {
	return workerplatform.TickResult{}, nil
}

func (source *recoveryDrillParentChildSource) Execute(ctx context.Context, _ agentapplication.RunExecutionLocator) (workerplatform.TickResult, error) {
	if source == nil || source.runtime == nil || source.supervisor == nil || !source.executed.CompareAndSwap(false, true) {
		return workerplatform.TickResult{}, nil
	}
	session, err := source.runtime.Open(ctx, source.child)
	if err != nil {
		return workerplatform.TickResult{}, fmt.Errorf("open recovery-drill child Run: %w", err)
	}
	if _, err = session.Start(ctx, agentexecution.DecisionParticipants{}); err != nil {
		return workerplatform.TickResult{}, fmt.Errorf("start recovery-drill child Run: %w", err)
	}
	close(source.entered)
	select {
	case <-source.release:
	case <-ctx.Done():
		source.cancelled.Store(true)
		return workerplatform.TickResult{}, fmt.Errorf("wait for recovery-drill child settlement: %w", ctx.Err())
	}
	if _, err = session.Complete(ctx, agentexecution.DecisionParticipants{}); err != nil {
		return workerplatform.TickResult{}, fmt.Errorf("complete recovery-drill child Run: %w", err)
	}
	joined, err := source.supervisor.ProcessNext(ctx)
	if err != nil {
		return workerplatform.TickResult{}, fmt.Errorf("join recovery-drill parent Run: %w", err)
	}
	if !joined {
		return workerplatform.TickResult{}, fmt.Errorf("recovery-drill parent had no pending child delivery")
	}
	return workerplatform.TickResult{Worked: true, ProcessedCount: 2}, nil
}

func prepareRecoveryDrillParentChild(t *testing.T, postgresql *databasetest.PostgreSQL) (*agentstore.AgentTaskRunStore, agentexecution.RunLease, string, string) {
	t.Helper()
	store := openRecoveryDrillAgentStore(t, postgresql)
	repository := agentstore.NewAgentTaskRunStore(store)
	projectors, err := agentstore.TaskHarnessProjectionHandlers(repository)
	if err != nil {
		t.Fatalf("compile recovery-drill Task projection handlers: %v", err)
	}
	if err = repository.BindHarnessProjectionHandlers(projectors...); err != nil {
		t.Fatalf("bind recovery-drill Task projection handlers: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	state := agentapplication.NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	principal := modulehost.Principal{
		Known: true, TenantID: "tenant", UserID: "user", RoleKey: "operator",
		AuthorizationRevision: "parent-child-auth-v1", AuthorizedActionKey: "agent.interactive.run",
	}
	global := agentsdk.GlobalContext{
		ContractVersion: "1", ContextRevision: "parent-child-context-v1", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference(),
	}
	model := agentharness.SnapshotRef{Key: "parent-child-model", Version: "1", Digest: agentharness.NewDigest([]byte("parent-child-model-v1"))}
	handlerDigest := agentharness.NewDigest([]byte("parent-child-handler-v1"))
	releaseDigest := agentharness.NewDigest([]byte("parent-child-release-v1"))
	const parentID = "drain-parent"
	parentEnvelope, err := enterpriseinteractive.NewRunCompiler().Compile(enterpriseinteractive.RunCompileRequest{
		RunID: parentID, SessionID: "drain-parent-session", IdempotencyKey: "drain-parent-command", Message: "delegate one durable child",
		Model: model, HandlerDigest: handlerDigest, ReleaseDigest: releaseDigest,
		Authorization: modulehost.InteractiveAuthorization{Principal: principal, Context: global, Agent: agentsdk.AgentSchema{
			Key: "assistant", Version: "1", ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 4, MaxToolCalls: 1, TimeoutSeconds: 60, CostBudget: "low"},
		}},
	})
	if err != nil {
		t.Fatalf("compile recovery-drill parent Run: %v", err)
	}
	parent, replayed, err := state.CreateInteractiveRun(t.Context(), agentmodel.AgentInteractiveRun{
		ID: parentID, SessionID: "drain-parent-session", IdempotencyKey: "drain-parent-command", Context: global,
	}, sdkpersistence.AgentInteractiveAuthority{
		Known: true, TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision,
	}, parentEnvelope)
	if err != nil || replayed {
		t.Fatalf("admit recovery-drill parent Run replayed=%t err=%v", replayed, err)
	}
	parentClaim, found, err := repository.ClaimInteractiveRun(t.Context(), parent.TenantID, parent.ID, "parent-child-worker", now, time.Minute)
	if err != nil || !found {
		t.Fatalf("claim recovery-drill parent Run found=%t err=%v", found, err)
	}

	taskDefinition := agentsdk.AgentTaskDefinition{
		ContractVersion: agentsdk.AgentTaskContractVersion, Key: "drain_child", Version: "1", AgentKey: "assistant", Instruction: "Complete the durable child",
		InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
		SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 2, MaxToolCalls: 1, TimeoutSeconds: 60, CostBudget: "low"}, Enabled: true,
	}
	const childID = "drain-child"
	taskRequest := agentsdk.TaskRequest{
		TaskRunID: childID, TenantID: parent.TenantID, Task: taskDefinition, Input: map[string]any{"value": "durable"},
		IdempotencyKey: parent.ID + ":child", MaxAttempts: 1, AllowedOutcomes: []string{"success"},
	}
	taskModel, err := enterprisetask.FreezeSnapshotReference("parent-child-task-model", "1", map[string]any{"model": "parent-child-model"})
	if err != nil {
		t.Fatalf("freeze recovery-drill child Model: %v", err)
	}
	supervision, err := agentharness.NewSupervisionPolicy(agentharness.JoinPolicyFailFast, 2, 1, 1, 20)
	if err != nil {
		t.Fatalf("compile recovery-drill supervision policy: %v", err)
	}
	childEnvelope, err := enterprisetask.NewRunCompiler().Compile(enterprisetask.RunCompileRequest{
		Task: taskRequest, Model: taskModel, HandlerDigest: handlerDigest, ReleaseDigest: releaseDigest,
		Parent: &agentharness.RunReference{
			Kind: agentharness.RunRelationSupervised, Namespace: enterpriseinteractive.RunNamespace, ScopeKey: enterpriseinteractive.RunScopeKey(parent.TenantID),
			RunID: agentharness.RunID(parent.ID), EffectID: agentharness.EffectID("handoff:" + taskRequest.IdempotencyKey), DelegatedCostUnits: 20, Supervision: &supervision,
		},
	})
	if err != nil {
		t.Fatalf("compile recovery-drill child Run: %v", err)
	}
	child := agentmodel.AgentTaskRun{
		ID: childID, TenantID: parent.TenantID, InteractiveRunID: parent.ID, TaskKey: taskDefinition.Key, TaskVersion: taskDefinition.Version,
		Status: agentmodel.AgentTaskRunPending, Input: taskRequest.Input, MaxAttempts: 1, MaxCostUnits: 20, IdempotencyKey: taskRequest.IdempotencyKey,
		CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	parent, replayed, err = state.HandoffTaskRun(agentapplication.ContextWithInteractiveRunClaim(t.Context(), parentClaim), parent, sdkpersistence.AgentInteractiveRoute{
		RouteType: agentsdk.AgentRouteTask, TargetKey: child.TaskKey, TargetVersion: child.TaskVersion, IdempotencyKey: child.IdempotencyKey,
	}, child, childEnvelope)
	if err != nil || replayed || parent.TaskRunID != child.ID {
		t.Fatalf("handoff recovery-drill child replayed=%t parent=%+v err=%v", replayed, parent, err)
	}
	claim, found, err := repository.ClaimAgentTaskRun(t.Context(), child.TenantID, child.ID, "parent-child-worker", now.Add(time.Second), time.Minute)
	if err != nil || !found {
		t.Fatalf("claim recovery-drill child Run found=%t err=%v", found, err)
	}
	lease := agentexecution.RunLease{
		Namespace: enterprisetask.RunNamespace, ScopeKey: enterprisetask.RunScopeKey(child.TenantID), RunID: agentharness.RunID(child.ID),
		Fence: agentharness.LeaseFence{Owner: claim.Lease.Owner, Token: claim.Lease.FencingToken},
	}
	return repository, lease, parent.ID, child.ID
}

func TestEnterpriseRuntimeDrainsParentWaitingForChildSettlement(t *testing.T) {
	postgresql := databasetest.OpenPostgreSQL(t)
	repository, childLease, parentID, childID := prepareRecoveryDrillParentChild(t, postgresql)
	stores, err := harnessports.NewRunStores(repository, repository)
	if err != nil {
		t.Fatal(err)
	}
	runRuntime, err := agentexecution.NewRunRuntime(agentharness.NewStateMachineKernel(), stores, agentexecution.WallClock{})
	if err != nil {
		t.Fatal(err)
	}
	supervisor, err := agentexecution.NewChildSupervisor(repository, runRuntime, agentexecution.WallClock{})
	if err != nil {
		t.Fatal(err)
	}
	source := &recoveryDrillParentChildSource{
		runtime: runRuntime, supervisor: supervisor, child: childLease, entered: make(chan struct{}), release: make(chan struct{}),
	}
	runtime, err := agentapplication.NewRunExecutionRuntime(1, time.Hour, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := runtime.Close(); closeErr != nil {
			t.Errorf("close parent-child recovery-drill Runtime: %v", closeErr)
		}
	})
	admission := newDeployAdmissionGate(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
		runtime.Wake(agentapplication.RunExecutionLocator{Source: source.Name(), TenantID: "tenant", RunID: childID})
		response.WriteHeader(http.StatusAccepted)
	}))
	accepted := httptest.NewRecorder()
	admission.ServeHTTP(accepted, httptest.NewRequest(http.MethodPost, "/run", nil))
	if accepted.Code != http.StatusAccepted {
		t.Fatalf("parent-child work was not admitted: status=%d", accepted.Code)
	}
	select {
	case <-source.entered:
	case <-time.After(recoveryProcessTimeout):
		t.Fatal("child Run did not enter its active settlement boundary")
	}

	var parentStatus, parentWait, childStatus string
	parentQuery := "SELECT kernel_status,kernel_wait_state FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs") + " WHERE run_kind='interactive' AND run_id=$1"
	if err = postgresql.Database().QueryRowContext(t.Context(), parentQuery, parentID).Scan(&parentStatus, &parentWait); err != nil {
		t.Fatalf("read waiting recovery-drill parent: %v", err)
	}
	childQuery := "SELECT kernel_status FROM " + qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_runs") + " WHERE run_kind='task' AND run_id=$1"
	if err = postgresql.Database().QueryRowContext(t.Context(), childQuery, childID).Scan(&childStatus); err != nil {
		t.Fatalf("read running recovery-drill child: %v", err)
	}
	if parentStatus != "waiting" || parentWait != "children" || childStatus != "running" {
		t.Fatalf("parent-child pre-drain state is invalid: parent=%s/%s child=%s", parentStatus, parentWait, childStatus)
	}

	admission.Stop()
	drainCtx, cancelDrain := context.WithTimeout(t.Context(), recoveryProcessTimeout)
	defer cancelDrain()
	if err = admission.Wait(drainCtx); err != nil {
		t.Fatal(err)
	}
	rejected := httptest.NewRecorder()
	admission.ServeHTTP(rejected, httptest.NewRequest(http.MethodPost, "/run", nil))
	if rejected.Code != http.StatusServiceUnavailable || rejected.Header().Get("Retry-After") == "" {
		t.Fatalf("parent-child admission remained open: status=%d retry_after=%q", rejected.Code, rejected.Header().Get("Retry-After"))
	}
	drained := make(chan error, 1)
	go func() {
		report, drainErr := runtime.Drain(drainCtx)
		if drainErr == nil && (report.ActiveAtStart != 1 || report.ActiveRemaining != 0 || report.TimedOut) {
			drainErr = fmt.Errorf("invalid parent-child Drain report: %+v", report)
		}
		drained <- drainErr
	}()
	select {
	case drainErr := <-drained:
		t.Fatalf("Drain returned while the parent was waiting for its active child: %v", drainErr)
	case <-time.After(100 * time.Millisecond):
	}
	if source.cancelled.Load() {
		t.Fatal("Drain cancelled the active child before its durable settlement")
	}
	close(source.release)
	select {
	case err = <-drained:
	case <-drainCtx.Done():
		t.Fatalf("Drain did not return after the child and parent join settled: %v", drainCtx.Err())
	}
	if err != nil {
		t.Fatal(err)
	}
	if source.cancelled.Load() {
		t.Fatal("parent-child settlement observed cancellation during graceful Drain")
	}
	if err = postgresql.Database().QueryRowContext(t.Context(), parentQuery, parentID).Scan(&parentStatus, &parentWait); err != nil {
		t.Fatalf("read terminal recovery-drill parent: %v", err)
	}
	if err = postgresql.Database().QueryRowContext(t.Context(), childQuery, childID).Scan(&childStatus); err != nil {
		t.Fatalf("read terminal recovery-drill child: %v", err)
	}
	var delivered, joinSignals int
	if err = postgresql.Database().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_run_child_results")+" WHERE parent_run_id=$1 AND child_run_id=$2 AND delivery_status='delivered'", parentID, childID).Scan(&delivered); err != nil {
		t.Fatalf("read recovery-drill child delivery: %v", err)
	}
	if err = postgresql.Database().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+qualifiedRecoveryDrillTable(postgresql.Schema(), "_agent_run_journal")+" WHERE run_namespace='interactive' AND run_id=$1 AND signal_kind='child_join'", parentID).Scan(&joinSignals); err != nil {
		t.Fatalf("read recovery-drill parent join Journal: %v", err)
	}
	if parentStatus != "completed" || parentWait != "none" || childStatus != "completed" || delivered != 1 || joinSignals != 1 {
		t.Fatalf("parent-child Drain terminal state is invalid: parent=%s/%s child=%s delivered=%d joins=%d", parentStatus, parentWait, childStatus, delivered, joinSignals)
	}
}
