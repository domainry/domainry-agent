//go:build capacity && soak

package integration_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

var productionSoakContainerPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
var productionSoakSchemaPattern = regexp.MustCompile(`^domainry_test_[a-f0-9]{24}$`)

func TestPostgreSQLProductionCandidateSoak(t *testing.T) {
	previousLogger := slog.Default()
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_CAPACITY_VERBOSE")), "true") {
		slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
		defer slog.SetDefault(previousLogger)
	}
	duration, err := requiredProductionSoakDuration("AGENT_SOAK_DURATION")
	if err != nil {
		t.Fatal(err)
	}
	sampleInterval := time.Minute
	if raw := strings.TrimSpace(os.Getenv("AGENT_SOAK_SAMPLE_INTERVAL")); raw != "" {
		sampleInterval, err = time.ParseDuration(raw)
		if err != nil || sampleInterval <= 0 {
			t.Fatal("AGENT_SOAK_SAMPLE_INTERVAL must be a positive duration")
		}
	}
	if sampleInterval >= duration {
		t.Fatal("AGENT_SOAK_SAMPLE_INTERVAL must be shorter than AGENT_SOAK_DURATION")
	}
	waveInterval := 5 * time.Minute
	if raw := strings.TrimSpace(os.Getenv("AGENT_SOAK_WAVE_INTERVAL")); raw != "" {
		waveInterval, err = time.ParseDuration(raw)
		if err != nil || waveInterval <= 0 {
			t.Fatal("AGENT_SOAK_WAVE_INTERVAL must be a positive duration")
		}
	}
	if waveInterval >= duration {
		t.Fatal("AGENT_SOAK_WAVE_INTERVAL must be shorter than AGENT_SOAK_DURATION")
	}
	container := strings.TrimSpace(os.Getenv("DOMAINRY_TEST_POSTGRES_RESTART_CONTAINER"))
	if !productionSoakContainerPattern.MatchString(container) {
		t.Fatalf("DOMAINRY_TEST_POSTGRES_RESTART_CONTAINER %q is missing or invalid", container)
	}
	dsn := strings.TrimSpace(os.Getenv("DOMAINRY_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Fatal("DOMAINRY_TEST_POSTGRES_DSN is required")
	}
	config, err := mixedLoadConfigFromEnvironment()
	if err != nil {
		t.Fatal(err)
	}
	config.SoakDuration = duration
	config.SoakSampleInterval = sampleInterval
	config.SoakWaveInterval = waveInterval
	config.ExpectedInterruption = true
	if config.Timeout < 2*time.Minute {
		config.Timeout = 2 * time.Minute
	}
	config.Qualified = duration >= 24*time.Hour
	if config.Qualified && (config.Workers != 16 || config.DatabaseConnections != 8 || config.Runs != 1_000 || config.TaskPercent != 70 || config.ConversationPercent != 29 || config.InteractivePercent != 1 || config.ProviderDelay != 100*time.Millisecond || config.SoakSampleInterval != time.Minute || config.SoakWaveInterval != 5*time.Minute) {
		t.Fatal("qualified 24-hour Soak requires workers=16, database_connections=8, runs_per_wave=1000, mix=70/29/1, provider_delay=100ms, sample_interval=1m, wave_interval=5m")
	}
	config.ExecutionHook = func(ctx context.Context) error {
		return restartProductionSoakPostgreSQL(ctx, container, dsn)
	}
	var schema string
	config.SchemaObserver = func(value string) {
		if value != "" {
			schema = value
		}
	}

	report, runErr := runPostgreSQLMixedLoad(t, config)
	if schema != "" {
		report.SchemaRemoved, err = removeProductionSoakSchema(t.Context(), dsn, schema)
		runErr = errors.Join(runErr, err)
	}
	if runErr == nil {
		runErr = validateProductionCandidateSoak(report)
	}
	report.Success = runErr == nil
	if runErr != nil {
		report.Error = runErr.Error()
	}
	if evidenceErr := writeCapacityEvidence(config.EvidencePath, report); evidenceErr != nil {
		t.Fatalf("write production candidate Soak evidence: %v", evidenceErr)
	}
	t.Logf("production candidate Soak evidence: %s", config.EvidencePath)
	if runErr != nil {
		t.Fatal(runErr)
	}
}

func requiredProductionSoakDuration(name string) (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, fmt.Errorf("%s is required; use 24h for the qualified candidate", name)
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration", name)
	}
	return duration, nil
}

func restartProductionSoakPostgreSQL(ctx context.Context, container, dsn string) error {
	restartContext, cancelRestart := context.WithTimeout(ctx, 45*time.Second)
	output, err := exec.CommandContext(restartContext, "docker", "restart", container).CombinedOutput()
	cancelRestart()
	if err != nil {
		return fmt.Errorf("restart PostgreSQL container %q: %w: %s", container, err, strings.TrimSpace(string(output)))
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		pingContext, cancelPing := context.WithTimeout(ctx, time.Second)
		connection, connectErr := pgx.Connect(pingContext, dsn)
		if connectErr == nil {
			connectErr = connection.Close(pingContext)
		}
		cancelPing()
		if connectErr == nil {
			return nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	return fmt.Errorf("PostgreSQL container %q did not become ready after restart", container)
}

func removeProductionSoakSchema(ctx context.Context, dsn, schema string) (bool, error) {
	if !productionSoakSchemaPattern.MatchString(schema) {
		return false, fmt.Errorf("refuse to remove unexpected Soak schema %q", schema)
	}
	connection, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return false, err
	}
	defer func() { _ = connection.Close(context.Background()) }()
	if _, err = connection.Exec(ctx, `DROP SCHEMA "`+schema+`" CASCADE`); err != nil {
		return false, err
	}
	var exists bool
	if err = connection.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname=$1)`, schema).Scan(&exists); err != nil {
		return false, err
	}
	return !exists, nil
}

func validateProductionCandidateSoak(report mixedLoadCapacityReport) error {
	if report.Waves < 2 {
		return fmt.Errorf("Soak completed only %d workload wave", report.Waves)
	}
	if len(report.SoakSnapshots) < 2 {
		return fmt.Errorf("Soak captured only %d snapshots", len(report.SoakSnapshots))
	}
	if !report.SchemaRemoved {
		return fmt.Errorf("temporary Soak schema was not removed")
	}
	last := report.SoakSnapshots[len(report.SoakSnapshots)-1]
	totalRuns := int64(report.Counts.Task + report.Counts.Conversation + report.Counts.Interactive)
	if last.TerminalRuns != totalRuns || last.OutboxBacklog != 0 || last.ReconciliationBacklog != 0 || last.DatabaseInUse != 0 || last.LockWaiters != 0 {
		return fmt.Errorf("final Soak snapshot did not settle: %+v total_runs=%d", last, totalRuns)
	}
	if report.Config.Qualified {
		if len(report.SoakSnapshots) < 60 {
			return fmt.Errorf("qualified Soak captured only %d snapshots", len(report.SoakSnapshots))
		}
		if err := validateProductionSoakGrowth(report.SoakSnapshots); err != nil {
			return err
		}
	}
	return nil
}

func validateProductionSoakGrowth(snapshots []capacitySoakSnapshot) error {
	usable := make([]capacitySoakSnapshot, 0, len(snapshots))
	for _, snapshot := range snapshots {
		if snapshot.TerminalRuns > 0 {
			usable = append(usable, snapshot)
		}
	}
	if len(usable) < 3 {
		return fmt.Errorf("not enough non-empty snapshots to validate Soak growth")
	}
	middle := len(usable) / 2
	first, midpoint, last := usable[0], usable[middle], usable[len(usable)-1]
	firstRuns := midpoint.TerminalRuns - first.TerminalRuns
	lastRuns := last.TerminalRuns - midpoint.TerminalRuns
	if firstRuns <= 0 || lastRuns <= 0 {
		return fmt.Errorf("Soak snapshots do not contain increasing terminal Run counts")
	}
	firstSchemaSlope := float64((midpoint.TableBytes+midpoint.IndexBytes)-(first.TableBytes+first.IndexBytes)) / float64(firstRuns)
	lastSchemaSlope := float64((last.TableBytes+last.IndexBytes)-(midpoint.TableBytes+midpoint.IndexBytes)) / float64(lastRuns)
	firstWALSlope := float64(midpoint.WALBytes-first.WALBytes) / float64(firstRuns)
	lastWALSlope := float64(last.WALBytes-midpoint.WALBytes) / float64(lastRuns)
	if lastSchemaSlope > firstSchemaSlope*2+4096 {
		return fmt.Errorf("Schema bytes/Run accelerated from %.2f to %.2f", firstSchemaSlope, lastSchemaSlope)
	}
	if lastWALSlope > firstWALSlope*2+4096 {
		return fmt.Errorf("WAL bytes/Run accelerated from %.2f to %.2f", firstWALSlope, lastWALSlope)
	}
	return nil
}

func TestRequiredProductionSoakDuration(t *testing.T) {
	t.Setenv("AGENT_TEST_SOAK_DURATION", "90s")
	duration, err := requiredProductionSoakDuration("AGENT_TEST_SOAK_DURATION")
	if err != nil || duration != 90*time.Second {
		t.Fatalf("duration=%s err=%v", duration, err)
	}
	t.Setenv("AGENT_TEST_SOAK_DURATION", "")
	if _, err = requiredProductionSoakDuration("AGENT_TEST_SOAK_DURATION"); err == nil {
		t.Fatal("missing Soak duration was accepted")
	}
}

func TestValidateProductionSoakGrowth(t *testing.T) {
	stable := []capacitySoakSnapshot{
		{TerminalRuns: 100, TableBytes: 1_000, IndexBytes: 1_000, WALBytes: 4_000},
		{TerminalRuns: 200, TableBytes: 2_000, IndexBytes: 2_000, WALBytes: 8_000},
		{TerminalRuns: 300, TableBytes: 3_000, IndexBytes: 3_000, WALBytes: 12_000},
	}
	if err := validateProductionSoakGrowth(stable); err != nil {
		t.Fatalf("stable growth rejected: %v", err)
	}
	accelerating := append([]capacitySoakSnapshot(nil), stable...)
	accelerating[2].TableBytes = 2_000_000
	if err := validateProductionSoakGrowth(accelerating); err == nil {
		t.Fatal("accelerating Schema growth was accepted")
	}
}
