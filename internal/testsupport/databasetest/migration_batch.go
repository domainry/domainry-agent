package databasetest

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	ormmigration "github.com/domainry/domainry-orm/migration"
)

const maximumPostgreSQLMigrationBatchBytes = 16 << 20

const postgreSQLMigrationSessionControls = "SET LOCAL statement_timeout = '5min';\nSET LOCAL synchronous_commit = off;\n"

// PostgreSQLMigrationBatch installs an already compiled test schema with one
// simple-query protocol call. PostgreSQL executes the statement list as one
// implicit transaction, avoiding one commit/fsync round trip per DDL statement.
// Production migration hosts keep their ordered, per-statement failure index;
// this object is only for disposable schema-per-test fixtures.
type PostgreSQLMigrationBatch struct{}

func (PostgreSQLMigrationBatch) Apply(ctx context.Context, database *sql.DB, migrations []ormmigration.Migration) error {
	if ctx == nil || database == nil || len(migrations) == 0 {
		return fmt.Errorf("PostgreSQL test migration batch input is invalid")
	}
	var query strings.Builder
	// The shared test pool deliberately keeps a 30-second statement timeout for
	// runtime queries. Schema installation is setup I/O and can legitimately
	// cross that bound while PostgreSQL checkpoints a busy local volume. Keep
	// the wider timeout and non-durable commit local to this one implicit
	// transaction; production queries and later pooled statements retain their
	// normal session settings.
	query.WriteString(postgreSQLMigrationSessionControls)
	for migrationIndex, migration := range migrations {
		if len(migration.Statements) == 0 {
			return fmt.Errorf("PostgreSQL test migration %d contains no statements", migrationIndex)
		}
		for statementIndex, raw := range migration.Statements {
			statement := strings.TrimSpace(raw)
			if statement == "" {
				return fmt.Errorf("PostgreSQL test migration %d statement %d is empty", migrationIndex, statementIndex)
			}
			query.WriteString(statement)
			if !strings.HasSuffix(statement, ";") {
				query.WriteByte(';')
			}
			query.WriteByte('\n')
			if query.Len() > maximumPostgreSQLMigrationBatchBytes {
				return fmt.Errorf("PostgreSQL test migration batch exceeds %d bytes", maximumPostgreSQLMigrationBatchBytes)
			}
		}
	}
	if _, err := database.ExecContext(ctx, query.String()); err != nil {
		return fmt.Errorf("apply PostgreSQL test migration batch: %w", err)
	}
	return nil
}
