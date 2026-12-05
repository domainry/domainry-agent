package databasetest

import (
	"errors"
	"strings"
	"testing"

	ormmigration "github.com/domainry/domainry-orm/migration"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestPostgreSQLMigrationBatchUsesOneRoundTripAndOneImplicitTransaction(t *testing.T) {
	postgresql := OpenPostgreSQL(t)
	migrations := []ormmigration.Migration{{Version: 1, Statements: []string{
		`CREATE TABLE ` + quotedPostgreSQLTestTable(postgresql.Schema(), "batch_one") + ` (id BIGINT PRIMARY KEY)`,
		`CREATE TABLE ` + quotedPostgreSQLTestTable(postgresql.Schema(), "batch_two") + ` (id BIGINT PRIMARY KEY)`,
		`CREATE INDEX batch_two_id_v1 ON ` + quotedPostgreSQLTestTable(postgresql.Schema(), "batch_two") + ` (id)`,
	}}}
	postgresql.ResetStatementCount()
	if err := (PostgreSQLMigrationBatch{}).Apply(t.Context(), postgresql.Database(), migrations); err != nil {
		t.Fatal(err)
	}
	if statements := postgresql.StatementCount(); statements != 1 {
		t.Fatalf("PostgreSQL migration batch used %d round trips, want 1", statements)
	}
	var tables int
	if err := postgresql.Database().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM information_schema.tables WHERE table_schema=$1 AND table_name IN ('batch_one','batch_two')`, postgresql.Schema()).Scan(&tables); err != nil || tables != 2 {
		t.Fatalf("PostgreSQL migration batch tables=%d err=%v", tables, err)
	}
}

func TestPostgreSQLMigrationBatchRejectsInvalidAndOversizedInputBeforeIO(t *testing.T) {
	postgresql := OpenPostgreSQL(t)
	postgresql.ResetStatementCount()
	for name, migrations := range map[string][]ormmigration.Migration{
		"empty batch":     nil,
		"empty migration": {{Version: 1}},
		"empty statement": {{Version: 1, Statements: []string{" "}}},
		"oversized":       {{Version: 1, Statements: []string{"SELECT '" + strings.Repeat("x", maximumPostgreSQLMigrationBatchBytes) + "'"}}},
	} {
		t.Run(name, func(t *testing.T) {
			if err := (PostgreSQLMigrationBatch{}).Apply(t.Context(), postgresql.Database(), migrations); err == nil {
				t.Fatal("expected migration batch error")
			}
		})
	}
	if statements := postgresql.StatementCount(); statements != 0 {
		t.Fatalf("invalid PostgreSQL migration batches used %d round trips", statements)
	}
}

func TestPostgreSQLMigrationBatchRollsBackAllStatementsAndPreservesCause(t *testing.T) {
	postgresql := OpenPostgreSQL(t)
	table := quotedPostgreSQLTestTable(postgresql.Schema(), "batch_rollback")
	migrations := []ormmigration.Migration{{Version: 1, Statements: []string{
		`CREATE TABLE ` + table + ` (id BIGINT PRIMARY KEY)`,
		`INSERT INTO ` + table + ` (missing_column) VALUES (1)`,
	}}}
	postgresql.ResetStatementCount()
	err := (PostgreSQLMigrationBatch{}).Apply(t.Context(), postgresql.Database(), migrations)
	if err == nil {
		t.Fatal("expected PostgreSQL migration batch failure")
	}
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) || postgresError.Code != "42703" {
		t.Fatalf("PostgreSQL migration batch error did not preserve undefined-column cause: %v", err)
	}
	if statements := postgresql.StatementCount(); statements != 1 {
		t.Fatalf("failing PostgreSQL migration batch used %d round trips, want 1", statements)
	}
	var tableExists bool
	if queryErr := postgresql.Database().QueryRowContext(t.Context(), `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&tableExists); queryErr != nil {
		t.Fatalf("inspect rolled-back PostgreSQL migration table: %v", queryErr)
	}
	if tableExists {
		t.Fatal("PostgreSQL migration batch committed statements before the failing statement")
	}
}

func quotedPostgreSQLTestTable(schema, table string) string {
	return `"` + strings.ReplaceAll(schema, `"`, `""`) + `"."` + strings.ReplaceAll(table, `"`, `""`) + `"`
}
