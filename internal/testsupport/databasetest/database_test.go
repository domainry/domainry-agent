package databasetest

import (
	"database/sql/driver"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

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
