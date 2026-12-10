package postgres

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"testing"

	ormdriver "github.com/domainry/domainry-orm/driver"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestEngineClassifiesPostgreSQLTransportFailuresAsUnavailable(t *testing.T) {
	engine := Engine{Profile: NewEngine().(Engine).Profile}
	for name, test := range map[string]struct {
		err  error
		want ormdriver.ErrorKind
	}{
		"closed connection": {err: fmt.Errorf("commit response: %w", pgconn.ErrConnClosed), want: ormdriver.ErrorUnavailable},
		"connection class":  {err: &pgconn.PgError{Code: "08006"}, want: ormdriver.ErrorUnavailable},
		"bad connection":    {err: driver.ErrBadConn, want: ormdriver.ErrorUnavailable},
		"end of stream":     {err: io.ErrUnexpectedEOF, want: ormdriver.ErrorUnavailable},
		"serialization":     {err: &pgconn.PgError{Code: "40001"}, want: ormdriver.ErrorSerialization},
		"constraint":        {err: &pgconn.PgError{Code: "23505"}, want: ormdriver.ErrorConflict},
		"cancelled caller":  {err: context.Canceled, want: ormdriver.ErrorUnknown},
		"application error": {err: errors.New("invalid request"), want: ormdriver.ErrorUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			if got := engine.ClassifyError(test.err); got != test.want {
				t.Fatalf("ClassifyError(%v)=%q want=%q", test.err, got, test.want)
			}
		})
	}
}
