// Package databasetest owns real-database fixtures used by persistence,
// recovery, concurrency, and performance acceptance tests.
package databasetest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/domainry/domainry-orm/dialect"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

const PostgreSQLDSNEnvironment = "DOMAINRY_TEST_POSTGRES_DSN"

// PostgreSQL is one isolated schema inside the single local test database.
// The object owns neither another server nor another database: tests share one
// pool target and isolate durable state by schema.
type PostgreSQL struct {
	database    *sql.DB
	dsn         string
	schema      string
	storagePath string
	statements  *statementCounter
}

// OpenPostgreSQL requires the real local PostgreSQL test database. Persistence
// acceptance must fail instead of silently falling back to SQLite or skipping.
func OpenPostgreSQL(testingContext testing.TB) *PostgreSQL {
	testingContext.Helper()
	dsn := strings.TrimSpace(os.Getenv(PostgreSQLDSNEnvironment))
	if dsn == "" {
		testingContext.Fatalf("%s is required for PostgreSQL persistence acceptance", PostgreSQLDSNEnvironment)
	}
	database, statements := openPostgreSQL(testingContext, dsn)
	schema := namespace(testingContext)
	renderer, err := dialect.New(dialect.Postgres)
	if err != nil {
		testingContext.Fatalf("initialize PostgreSQL test dialect: %v", err)
	}
	if _, err = database.ExecContext(testingContext.Context(), "CREATE SCHEMA "+renderer.Identifier(schema)); err != nil {
		testingContext.Fatalf("create PostgreSQL test schema %q: %v", schema, err)
	}
	cleanupSchema(testingContext, database, renderer.Identifier(schema))
	return &PostgreSQL{
		database:    database,
		dsn:         dsn,
		schema:      schema,
		storagePath: filepath.Join(testingContext.TempDir(), "files"),
		statements:  statements,
	}
}

func (database *PostgreSQL) Database() *sql.DB {
	if database == nil {
		return nil
	}
	return database.database
}

func (database *PostgreSQL) DSN() string {
	if database == nil {
		return ""
	}
	return database.dsn
}

func (database *PostgreSQL) Schema() string {
	if database == nil {
		return ""
	}
	return database.schema
}

func (database *PostgreSQL) StoragePath() string {
	if database == nil {
		return ""
	}
	return database.storagePath
}

// StatementCount returns actual Query, QueryRow, and Exec calls observed by
// pgx. It therefore includes work issued inside database/sql transactions.
func (database *PostgreSQL) StatementCount() int64 {
	if database == nil || database.statements == nil {
		return 0
	}
	return database.statements.total.Load()
}

func (database *PostgreSQL) ResetStatementCount() {
	if database != nil && database.statements != nil {
		database.statements.reset()
	}
}

// QueryTraceSnapshot is bounded test evidence captured by the pgx query
// tracer. ClaimDurations contains only Ready Queue candidate SELECTs, which
// are recognizable by their durable table and SKIP LOCKED clause.
type QueryTraceSnapshot struct {
	Statements            int64
	Errors                int64
	TransientErrors       int64
	TransientErrorSamples []string
	ErrorSamples          []string
	ClaimStatements       int64
	ClaimRows             int64
	ClaimDurations        []time.Duration
	ClaimDurationsByKind  map[string][]time.Duration
	StatementCounts       map[string]int64
	StatementFingerprints map[string]int64
}

func (database *PostgreSQL) QueryTraceSnapshot() QueryTraceSnapshot {
	if database == nil || database.statements == nil {
		return QueryTraceSnapshot{}
	}
	return database.statements.snapshot()
}

func namespace(testingContext testing.TB) string {
	testingContext.Helper()
	var identifier [12]byte
	if _, err := rand.Read(identifier[:]); err != nil {
		testingContext.Fatalf("generate PostgreSQL test schema identifier: %v", err)
	}
	return "domainry_test_" + hex.EncodeToString(identifier[:])
}

func openPostgreSQL(testingContext testing.TB, dsn string) (*sql.DB, *statementCounter) {
	testingContext.Helper()
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		testingContext.Fatalf("parse PostgreSQL test DSN: %v", err)
	}
	// Persistence acceptance must exercise the same bounded session and pool
	// policy as the production adapter. Worker-count tests may intentionally
	// exceed this limit to measure queueing; enlarging the fixture pool would
	// hide production saturation and invalidate their conclusions.
	config.ConnectTimeout = 5 * time.Second
	if config.RuntimeParams == nil {
		config.RuntimeParams = make(map[string]string, 4)
	}
	config.RuntimeParams["statement_timeout"] = "30000"
	config.RuntimeParams["lock_timeout"] = "5000"
	config.RuntimeParams["idle_in_transaction_session_timeout"] = "30000"
	config.RuntimeParams["default_transaction_isolation"] = "read committed"
	statements := &statementCounter{}
	config.Tracer = statements
	database := stdlib.OpenDB(*config)
	database.SetMaxOpenConns(8)
	database.SetMaxIdleConns(8)
	database.SetConnMaxLifetime(5 * time.Minute)
	database.SetConnMaxIdleTime(time.Minute)
	testingContext.Cleanup(func() {
		if closeErr := database.Close(); closeErr != nil {
			testingContext.Errorf("close PostgreSQL test database: %v", closeErr)
		}
	})
	if err = database.PingContext(testingContext.Context()); err != nil {
		testingContext.Fatalf("connect to PostgreSQL test database: %v", err)
	}
	return database, statements
}

type statementCounter struct {
	total             atomic.Int64
	errors            atomic.Int64
	transient         atomic.Int64
	claimsTotal       atomic.Int64
	claimRows         atomic.Int64
	mu                sync.Mutex
	claims            []time.Duration
	claimsByKind      map[string][]time.Duration
	claimCursor       int
	claimCursorByKind map[string]int
	errorSamples      []string
	transientSamples  []string
	statementCounts   sync.Map
	statementQueries  sync.Map
}

const (
	queryTraceClaimSampleLimit     = 32_768
	queryTraceClaimKindSampleLimit = 8_192
)

type queryTraceStart struct {
	startedAt time.Time
	claim     bool
	claimKind string
	statement string
}

type queryTraceContextKey struct{}

func (counter *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	counter.total.Add(1)
	shape := queryTraceStatementShape(data.SQL)
	value, _ := counter.statementCounts.LoadOrStore(shape, &atomic.Int64{})
	value.(*atomic.Int64).Add(1)
	fingerprint := queryTraceStatementFingerprint(data.SQL)
	queryValue, _ := counter.statementQueries.LoadOrStore(fingerprint, &atomic.Int64{})
	queryValue.(*atomic.Int64).Add(1)
	normalized := strings.ToUpper(data.SQL)
	lockedClaim := strings.Contains(normalized, "_AGENT_RUNS") && strings.Contains(normalized, "FOR UPDATE") &&
		strings.Contains(normalized, "SKIP LOCKED")
	atomicClaim := strings.Contains(normalized, "WITH UPDATED_RUN AS (UPDATE") && strings.Contains(normalized, "QUEUE_DELETE AS") &&
		strings.Contains(normalized, "SCOPE_WRITE AS")
	start := queryTraceStart{
		startedAt: time.Now(),
		claim:     lockedClaim || atomicClaim,
		claimKind: readyQueueClaimKind(normalized, data.Args),
		statement: boundedQueryTraceStatement(data.SQL),
	}
	return context.WithValue(ctx, queryTraceContextKey{}, start)
}

func queryTraceStatementShape(statement string) string {
	normalized := strings.Join(strings.Fields(statement), " ")
	operation := "OTHER"
	if fields := strings.Fields(normalized); len(fields) > 0 {
		operation = strings.ToUpper(fields[0])
	}
	upper := strings.ToUpper(normalized)
	switch {
	case operation == "WITH" && strings.Contains(upper, "ADMITTED_RUN AS (INSERT INTO") && strings.Contains(upper, "WORKER_SCOPE_WRITE AS"):
		return "WITH task_admission"
	case operation == "WITH" && strings.Contains(upper, "UPDATED_RUN AS (UPDATE") && strings.Contains(upper, "QUEUE_DELETE AS") && strings.Contains(upper, "SCOPE_WRITE AS"):
		return "WITH task_claim"
	case operation == "SELECT" && strings.Contains(upper, "JOIN LATERAL") && strings.Contains(upper, "_WORKER_SCOPES") && strings.Contains(upper, "KERNEL_STATE_JSON"):
		return "SELECT task_system_candidate"
	case operation == "SELECT" && strings.Contains(upper, "_AGENT_RUNS") && strings.Contains(upper, "HARNESS_RELEASE_DIGEST") &&
		strings.Contains(upper, "HARNESS_MEMORY_READ") && strings.Contains(upper, "KERNEL_STATE_JSON"):
		return "SELECT harness_committed_state"
	case operation == "SELECT" && strings.Contains(upper, "_AGENT_RUNS") && strings.Contains(upper, "KERNEL_STATE_JSON") &&
		(strings.Contains(upper, `AS "READY_RUN"`) || strings.Contains(upper, "AS READY_RUN")):
		return "SELECT task_direct_candidate"
	case operation == "SELECT" && strings.Contains(upper, "_AGENT_RUN_SCHEDULER_CLOCKS") && strings.Contains(upper, "LAST_RECOVERY_AT"):
		return "SELECT task_recovery_clock"
	case operation == "SELECT" && strings.Contains(upper, "TASK_RECONCILIATION_STATE"):
		return "SELECT task_workflow_recovery"
	case operation == "SELECT" && strings.Contains(upper, "MEMORY_CANDIDATE_STATE"):
		return "SELECT task_memory_recovery"
	}
	table := "other"
	if marker := strings.Index(normalized, ".\""); marker >= 0 {
		start := marker + 2
		if end := strings.IndexByte(normalized[start:], '"'); end > 0 {
			table = normalized[start : start+end]
		}
	}
	return operation + " " + table
}

func (counter *statementCounter) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	start, traced := ctx.Value(queryTraceContextKey{}).(queryTraceStart)
	if data.Err != nil && !errors.Is(data.Err, context.Canceled) && !errors.Is(data.Err, context.DeadlineExceeded) && !errors.Is(data.Err, sql.ErrNoRows) {
		var postgresError *pgconn.PgError
		if errors.As(data.Err, &postgresError) && postgresError.Code == "40001" {
			counter.transient.Add(1)
			counter.mu.Lock()
			if len(counter.transientSamples) < 16 {
				counter.transientSamples = append(counter.transientSamples, queryTraceErrorSample(data.Err, start, traced))
			}
			counter.mu.Unlock()
		} else {
			counter.errors.Add(1)
			counter.mu.Lock()
			if len(counter.errorSamples) < 16 {
				counter.errorSamples = append(counter.errorSamples, queryTraceErrorSample(data.Err, start, traced))
			}
			counter.mu.Unlock()
		}
	}
	if !traced || !start.claim {
		return
	}
	counter.claimsTotal.Add(1)
	if data.CommandTag.RowsAffected() == 1 {
		counter.claimRows.Add(1)
	}
	counter.mu.Lock()
	duration := time.Since(start.startedAt)
	counter.claims = appendBoundedQueryTraceDuration(counter.claims, duration, queryTraceClaimSampleLimit, &counter.claimCursor)
	if counter.claimsByKind == nil {
		counter.claimsByKind = make(map[string][]time.Duration, 3)
		counter.claimCursorByKind = make(map[string]int, 3)
	}
	cursor := counter.claimCursorByKind[start.claimKind]
	counter.claimsByKind[start.claimKind] = appendBoundedQueryTraceDuration(
		counter.claimsByKind[start.claimKind], duration, queryTraceClaimKindSampleLimit, &cursor,
	)
	counter.claimCursorByKind[start.claimKind] = cursor
	counter.mu.Unlock()
}

func appendBoundedQueryTraceDuration(values []time.Duration, value time.Duration, limit int, cursor *int) []time.Duration {
	if limit <= 0 {
		return values
	}
	if len(values) < limit {
		return append(values, value)
	}
	index := 0
	if cursor != nil {
		index = *cursor % limit
		*cursor = (*cursor + 1) % limit
	}
	values[index] = value
	return values
}

func readyQueueClaimKind(normalized string, args []any) string {
	for _, argument := range args {
		value, ok := argument.(string)
		if !ok {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "task", "conversation", "interactive":
			return strings.ToLower(strings.TrimSpace(value))
		}
	}
	for _, kind := range []string{"task", "conversation", "interactive"} {
		if strings.Contains(normalized, "'"+strings.ToUpper(kind)+"'") {
			return kind
		}
	}
	return "unknown"
}

func queryTraceErrorSample(err error, start queryTraceStart, traced bool) string {
	sample := err.Error()
	if traced && start.statement != "" {
		sample += ` sql="` + start.statement + `"`
	}
	return sample
}

func boundedQueryTraceStatement(statement string) string {
	statement = strings.Join(strings.Fields(statement), " ")
	if len(statement) > 320 {
		statement = statement[:320]
	}
	return statement
}

func queryTraceStatementFingerprint(statement string) string {
	normalized := strings.Join(strings.Fields(statement), " ")
	digest := sha256.Sum256([]byte(normalized))
	return hex.EncodeToString(digest[:8]) + " " + boundedQueryTraceStatement(normalized)
}

func (counter *statementCounter) reset() {
	counter.total.Store(0)
	counter.errors.Store(0)
	counter.transient.Store(0)
	counter.claimsTotal.Store(0)
	counter.claimRows.Store(0)
	counter.mu.Lock()
	counter.claims = nil
	counter.claimsByKind = nil
	counter.claimCursor = 0
	counter.claimCursorByKind = nil
	counter.errorSamples = nil
	counter.transientSamples = nil
	counter.mu.Unlock()
	counter.statementCounts.Range(func(key, _ any) bool {
		counter.statementCounts.Delete(key)
		return true
	})
	counter.statementQueries.Range(func(key, _ any) bool {
		counter.statementQueries.Delete(key)
		return true
	})
}

func (counter *statementCounter) snapshot() QueryTraceSnapshot {
	snapshot := QueryTraceSnapshot{
		Statements: counter.total.Load(), Errors: counter.errors.Load(), TransientErrors: counter.transient.Load(),
		ClaimStatements: counter.claimsTotal.Load(), ClaimRows: counter.claimRows.Load(),
	}
	counter.mu.Lock()
	snapshot.ClaimDurations = append(snapshot.ClaimDurations, counter.claims...)
	if len(counter.claimsByKind) > 0 {
		snapshot.ClaimDurationsByKind = make(map[string][]time.Duration, len(counter.claimsByKind))
		for kind, durations := range counter.claimsByKind {
			snapshot.ClaimDurationsByKind[kind] = append([]time.Duration(nil), durations...)
		}
	}
	snapshot.ErrorSamples = append(snapshot.ErrorSamples, counter.errorSamples...)
	snapshot.TransientErrorSamples = append(snapshot.TransientErrorSamples, counter.transientSamples...)
	counter.mu.Unlock()
	snapshot.StatementCounts = make(map[string]int64)
	counter.statementCounts.Range(func(key, value any) bool {
		snapshot.StatementCounts[key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	snapshot.StatementFingerprints = make(map[string]int64)
	counter.statementQueries.Range(func(key, value any) bool {
		snapshot.StatementFingerprints[key.(string)] = value.(*atomic.Int64).Load()
		return true
	})
	return snapshot
}

func cleanupSchema(testingContext testing.TB, database *sql.DB, quotedSchema string) {
	testingContext.Helper()
	testingContext.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		statement := "DROP SCHEMA IF EXISTS " + quotedSchema + " CASCADE"
		var lastError error
		for {
			if _, err := database.ExecContext(ctx, statement); err == nil {
				return
			} else {
				lastError = fmt.Errorf("drop PostgreSQL test schema %s: %w", quotedSchema, err)
				if !isTransientPostgreSQLCleanupError(err) {
					testingContext.Errorf("%v", lastError)
					return
				}
			}
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				testingContext.Errorf("%v", errors.Join(lastError, fmt.Errorf("wait for PostgreSQL schema cleanup recovery: %w", ctx.Err())))
				return
			case <-timer.C:
			}
		}
	})
}

func isTransientPostgreSQLCleanupError(err error) bool {
	if err == nil {
		return false
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return strings.HasPrefix(postgresError.Code, "08") || postgresError.Code == "57P01" || postgresError.Code == "57P02" || postgresError.Code == "57P03"
	}
	return pgconn.SafeToRetry(err) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed)
}

func (database *PostgreSQL) String() string {
	if database == nil {
		return "PostgreSQL(<nil>)"
	}
	return fmt.Sprintf("PostgreSQL(schema=%s)", database.schema)
}
