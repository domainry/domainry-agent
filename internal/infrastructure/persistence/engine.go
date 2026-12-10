package persistence

import (
	"context"
	"fmt"
	"strings"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/migrationhost"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/mysql"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/postgres"
	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/sqlite"
	shareddefinition "github.com/domainry/domainry-foundation/definition"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
	sharedsubjectlifecycle "github.com/domainry/domainry-foundation/subjectlifecycle"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	ormdialect "github.com/domainry/domainry-orm/dialect"
)

var engineRegistry = map[ormdialect.Name]func() agentdriver.Engine{
	ormdialect.SQLite:   sqlite.NewEngine,
	ormdialect.MySQL:    mysql.NewEngine,
	ormdialect.Postgres: postgres.NewEngine,
}

func engineFor(driver string) (agentdriver.Engine, ormdialect.Name, error) {
	parsed, err := ormdialect.Parse(driver)
	if err != nil {
		return nil, "", fmt.Errorf("Agent database driver %q is unsupported: %w", driver, err)
	}
	factory := engineRegistry[parsed.Name()]
	if factory == nil {
		return nil, "", fmt.Errorf("Agent database driver %q is unsupported", driver)
	}
	return factory(), parsed.Name(), nil
}

func Renderer(driver, schema string) (modulehost.Dialect, error) {
	_, name, err := engineFor(driver)
	if err != nil {
		return nil, fmt.Errorf("resolve Agent database renderer: %w", err)
	}
	dialect, err := ormdialect.New(name)
	if err != nil {
		return nil, fmt.Errorf("initialize Agent database renderer: %w", err)
	}
	return dialect.WithSchema(strings.TrimSpace(schema)), nil
}

func SchemaMigrations(driver, schema string) ([]modulehost.SchemaMigration, error) {
	renderer, err := Renderer(driver, schema)
	if err != nil {
		return nil, err
	}
	profile, _, err := engineFor(driver)
	if err != nil {
		return nil, err
	}
	return agentstore.SchemaMigrations(renderer, profile)
}

func NewAgentStore(database modulehost.Database, renderer modulehost.Dialect, driver, installationID string) (*agentstore.Store, error) {
	profile, _, err := engineFor(driver)
	if err != nil {
		return nil, fmt.Errorf("resolve Agent store database profile: %w", err)
	}
	store, err := agentstore.NewStore(database, renderer, profile, installationID)
	if err != nil {
		return nil, fmt.Errorf("initialize Agent store: %w", err)
	}
	return store, nil
}

// EnsureSchema installs shared Foundation kernels and Agent-owned tables into
// a standalone SaaS database through the same owner-aware migration ledger.
// Embedded Module deployments use the Runtime host's registrar instead.
func EnsureSchema(ctx context.Context, database modulehost.Database, driver, schema string) error {
	renderer, err := Renderer(driver, schema)
	if err != nil {
		return fmt.Errorf("initialize Agent schema renderer: %w", err)
	}
	profile, _, err := engineFor(driver)
	if err != nil {
		return fmt.Errorf("initialize Agent schema database profile: %w", err)
	}
	registrar := &migrationhost.Registrar{DatabaseDriver: driver, Namespace: strings.TrimSpace(schema), Profile: profile, DB: database, Renderer: renderer}
	if err := registrar.Prepare(ctx); err != nil {
		return fmt.Errorf("prepare Agent migration host: %w", err)
	}
	if _, err := sharedoperation.Open(ctx, database, sharedoperation.AdaptDialect(renderer), registrar); err != nil {
		return fmt.Errorf("install shared Operation schema: %w", err)
	}
	if _, err := sharedworkerscope.Open(ctx, database, renderer, registrar); err != nil {
		return fmt.Errorf("install shared Worker Scope schema: %w", err)
	}
	subjectDialect, ok := renderer.(sharedsubjectlifecycle.Dialect)
	if !ok {
		return fmt.Errorf("Agent database dialect does not support shared Subject Lifecycle")
	}
	if err := sharedsubjectlifecycle.EnsureSchema(ctx, subjectDialect, registrar); err != nil {
		return fmt.Errorf("install shared Subject Lifecycle schema: %w", err)
	}
	definitionDialect, ok := renderer.(shareddefinition.Dialect)
	if !ok {
		return fmt.Errorf("Agent database dialect does not support shared Definitions")
	}
	definitionMigrations, err := shareddefinition.SchemaMigrationsForDialect(definitionDialect)
	if err != nil {
		return fmt.Errorf("build shared Definition migrations: %w", err)
	}
	if err := registrar.ApplyOwnedMigrations(ctx, shareddefinition.MigrationOwner, definitionMigrations); err != nil {
		return fmt.Errorf("apply shared Definition migrations: %w", err)
	}
	agentMigrations, err := agentstore.SchemaMigrations(renderer, profile)
	if err != nil {
		return fmt.Errorf("build Agent migrations: %w", err)
	}
	if err := registrar.ApplyOwnedMigrations(ctx, agentstore.MigrationOwner, agentMigrations); err != nil {
		return fmt.Errorf("apply Agent migrations: %w", err)
	}
	return nil
}
