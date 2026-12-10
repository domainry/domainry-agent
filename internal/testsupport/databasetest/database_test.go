package databasetest

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestStatementCounterCapturesBoundedClaimEvidence(t *testing.T) {
	counter := &statementCounter{}
	claimContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: `
		SELECT id FROM domainry_agent_runs
		WHERE status = 'pending'
		FOR UPDATE SKIP LOCKED
	`})
	counter.TraceQueryEnd(claimContext, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 1")})

	transientContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	counter.TraceQueryEnd(transientContext, nil, pgx.TraceQueryEndData{Err: &pgconn.PgError{Code: "40001"}})
	fatalContext := counter.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT broken"})
	counter.TraceQueryEnd(fatalContext, nil, pgx.TraceQueryEndData{Err: &pgconn.PgError{Code: "42601", Message: "syntax error"}})

	snapshot := counter.snapshot()
	if snapshot.Statements != 3 || snapshot.ClaimStatements != 1 || snapshot.ClaimRows != 1 || len(snapshot.ClaimDurations) != 1 {
		t.Fatalf("unexpected query trace snapshot: %+v", snapshot)
	}
	if snapshot.TransientErrors != 1 || snapshot.Errors != 1 || len(snapshot.TransientErrorSamples) != 1 || len(snapshot.ErrorSamples) != 1 {
		t.Fatalf("unexpected query error evidence: %+v", snapshot)
	}

	counter.reset()
	if snapshot = counter.snapshot(); snapshot.Statements != 0 || snapshot.Errors != 0 || snapshot.TransientErrors != 0 || snapshot.ClaimStatements != 0 || snapshot.ClaimRows != 0 || len(snapshot.ClaimDurations) != 0 || len(snapshot.TransientErrorSamples) != 0 || len(snapshot.ErrorSamples) != 0 {
		t.Fatalf("query trace reset left evidence: %+v", snapshot)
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
