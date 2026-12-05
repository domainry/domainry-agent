package migrationhost

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	persistencesqlite "github.com/domainry/domainry-agent/internal/infrastructure/persistence/sqlite"
	ormdialect "github.com/domainry/domainry-orm/dialect"
	_ "modernc.org/sqlite"
)

func newTestRegistrar(t *testing.T) *Registrar {
	t.Helper()
	database, err := sql.Open("sqlite", "file:"+t.Name()+"?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	database.SetMaxOpenConns(1)
	t.Cleanup(func() {
		if err := database.Close(); err != nil {
			t.Errorf("close migration test database: %v", err)
		}
	})
	renderer, err := ormdialect.New(ormdialect.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	registrar := &Registrar{DatabaseDriver: "sqlite", Profile: persistencesqlite.NewEngine(), DB: database, Renderer: renderer.WithSchema("")}
	if err := registrar.Prepare(t.Context()); err != nil {
		t.Fatal(err)
	}
	return registrar
}

func TestApplyOwnedMigrationPreservesInjectedCause(t *testing.T) {
	registrar := newTestRegistrar(t)
	cause := errors.New("injected migration failure")
	err := registrar.ApplyOwnedMigration(t.Context(), "owner", 1, "failure", "checksum", func(context.Context) error {
		return cause
	})
	if !errors.Is(err, cause) {
		t.Fatalf("ApplyOwnedMigration() = %v, want injected cause", err)
	}
	if !strings.Contains(err.Error(), "apply owner/1") {
		t.Fatalf("ApplyOwnedMigration() = %v, want owner/version context", err)
	}
}

func TestApplyOwnedMigrationsReportsFailingStatementIndex(t *testing.T) {
	registrar := newTestRegistrar(t)
	err := registrar.ApplyOwnedMigrations(t.Context(), "owner", []modulehost.SchemaMigration{{
		Version: 1,
		Name:    "statement-context",
		Statements: []string{
			"CREATE TABLE migration_statement_context (id INTEGER PRIMARY KEY)",
			"INVALID MIGRATION STATEMENT",
		},
	}})
	if err == nil {
		t.Fatal("ApplyOwnedMigrations() accepted invalid DDL")
	}
	for _, context := range []string{"apply migration owner/1 (statement-context)", "transactional migration statement 2"} {
		if !strings.Contains(err.Error(), context) {
			t.Fatalf("ApplyOwnedMigrations() = %v, want %q context", err, context)
		}
	}
}
