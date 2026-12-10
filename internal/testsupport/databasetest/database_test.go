package databasetest

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestQueryTraceStatementShapeSeparatesClaimCandidateFromCommittedStateReload(t *testing.T) {
	tests := []struct {
		name      string
		statement string
		want      string
	}{
		{
			name: "direct claim candidate",
			statement: `SELECT "ready_run"."run_id", "ready_run"."kernel_state_json", "ready_run"."harness_memory_read"
				FROM "domainry"."_agent_runs" AS "ready_run" WHERE "ready_run"."tenant_id"=$1`,
			want: "SELECT task_direct_candidate",
		},
		{
			name: "durable committed state reload",
			statement: `SELECT "harness_release_digest", "harness_memory_read", "kernel_state_json", "kernel_revision"
				FROM "domainry"."_agent_runs" WHERE "run_kind"=$1 AND "scope_key"=$2 AND "run_id"=$3`,
			want: "SELECT harness_committed_state",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := queryTraceStatementShape(test.statement); got != test.want {
				t.Fatalf("queryTraceStatementShape()=%q want=%q", got, test.want)
			}
		})
	}
}

func TestQueryTraceStatementFingerprintSeparatesLongStatementsWithSamePrefix(t *testing.T) {
	prefix := "SELECT " + strings.Repeat("column_name,", 40)
	first := queryTraceStatementFingerprint(prefix + " first_tail FROM table_name")
	second := queryTraceStatementFingerprint(prefix + " second_tail FROM table_name")
	if first == second {
		t.Fatalf("long statements with different predicates share fingerprint %q", first)
	}
	if len(first) > 337 || len(second) > 337 {
		t.Fatalf("query fingerprints are not bounded: first=%d second=%d", len(first), len(second))
	}
}

func TestStatementCounterCapturesBoundedClaimEvidence(t *testing.T) {
	counter := &statementCounter{}
	claimContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: `
		SELECT id FROM domainry_agent_runs
		WHERE status = 'pending'
		FOR UPDATE SKIP LOCKED
	`, Args: []any{"task"}})
	counter.TraceQueryEnd(claimContext, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 1")})

	transientContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	counter.TraceQueryEnd(transientContext, nil, pgx.TraceQueryEndData{Err: &pgconn.PgError{Code: "40001"}})
	fatalContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT broken"})
	counter.TraceQueryEnd(fatalContext, nil, pgx.TraceQueryEndData{Err: &pgconn.PgError{Code: "42601", Message: "syntax error"}})
	updateContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: `UPDATE "schema"."_agent_runs" SET "status"=$1`})
	counter.TraceQueryEnd(updateContext, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("UPDATE 1")})

	atomicContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: `
		WITH updated_run AS (UPDATE "schema"."_agent_runs" SET "status"=$1 RETURNING "run_id"),
		queue_delete AS (DELETE FROM "schema"."_agent_task_ready_queue" RETURNING 1),
		scope_write AS (INSERT INTO "schema"."_agent_run_scheduler_scopes" ("queue_key") VALUES ($2) RETURNING 1)
		SELECT "run_id" FROM updated_run
	`, Args: []any{"running", "task"}})
	counter.TraceQueryEnd(atomicContext, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 1")})

	snapshot := counter.snapshot()
	if snapshot.Statements != 5 || snapshot.ClaimStatements != 2 || snapshot.ClaimRows != 2 || len(snapshot.ClaimDurations) != 2 || len(snapshot.ClaimDurationsByKind["task"]) != 2 || snapshot.StatementCounts["UPDATE _agent_runs"] != 1 {
		t.Fatalf("unexpected query trace snapshot: %+v", snapshot)
	}
	if snapshot.TransientErrors != 1 || snapshot.Errors != 1 || len(snapshot.TransientErrorSamples) != 1 || len(snapshot.ErrorSamples) != 1 {
		t.Fatalf("unexpected query error evidence: %+v", snapshot)
	}

	counter.reset()
	if snapshot = counter.snapshot(); snapshot.Statements != 0 || snapshot.Errors != 0 || snapshot.TransientErrors != 0 || snapshot.ClaimStatements != 0 || snapshot.ClaimRows != 0 || len(snapshot.ClaimDurations) != 0 || len(snapshot.ClaimDurationsByKind) != 0 || len(snapshot.TransientErrorSamples) != 0 || len(snapshot.ErrorSamples) != 0 || len(snapshot.StatementCounts) != 0 || len(snapshot.StatementFingerprints) != 0 {
		t.Fatalf("query trace reset left evidence: %+v", snapshot)
	}
}

func TestAppendBoundedQueryTraceDurationKeepsRecentSamples(t *testing.T) {
	values := []time.Duration{time.Millisecond, 2 * time.Millisecond, 3 * time.Millisecond}
	cursor := 0
	values = appendBoundedQueryTraceDuration(values, 4*time.Millisecond, 3, &cursor)
	values = appendBoundedQueryTraceDuration(values, 5*time.Millisecond, 3, &cursor)
	if len(values) != 3 || values[0] != 4*time.Millisecond || values[1] != 5*time.Millisecond || values[2] != 3*time.Millisecond {
		t.Fatalf("bounded durations=%v", values)
	}
}

func TestIsTransientPostgreSQLCleanupError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "recovery", err: &pgconn.PgError{Code: "57P03"}, want: true},
		{name: "connection class", err: &pgconn.PgError{Code: "08006"}, want: true},
		{name: "bad connection", err: driver.ErrBadConn, want: true},
		{name: "unexpected EOF", err: io.ErrUnexpectedEOF, want: true},
		{name: "wrapped EOF", err: errors.Join(errors.New("cleanup failed"), io.EOF), want: true},
		{name: "syntax", err: &pgconn.PgError{Code: "42601"}, want: false},
		{name: "ordinary error", err: errors.New("permission denied"), want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := isTransientPostgreSQLCleanupError(test.err); got != test.want {
				t.Fatalf("isTransientPostgreSQLCleanupError(%v) = %t, want %t", test.err, got, test.want)
			}
		})
	}
}
