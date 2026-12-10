package agent

import (
	"fmt"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	agentmysql "github.com/domainry/domainry-agent/internal/infrastructure/persistence/mysql"
	agentpostgres "github.com/domainry/domainry-agent/internal/infrastructure/persistence/postgres"
	agentsqlite "github.com/domainry/domainry-agent/internal/infrastructure/persistence/sqlite"
	ormdialect "github.com/domainry/domainry-orm/dialect"
)

var testSchemaEngineRegistry = map[ormdialect.Name]func() agentdriver.Engine{
	ormdialect.SQLite:   agentsqlite.NewEngine,
	ormdialect.MySQL:    agentmysql.NewEngine,
	ormdialect.Postgres: agentpostgres.NewEngine,
}

func schemaMigrationsForTest(driver, schema string) ([]modulehost.SchemaMigration, error) {
	parsed, err := ormdialect.Parse(driver)
	if err != nil {
		return nil, err
	}
	factory := testSchemaEngineRegistry[parsed.Name()]
	if factory == nil {
		return nil, fmt.Errorf("unsupported test database driver %q", driver)
	}
	dialect, err := ormdialect.New(parsed.Name())
	if err != nil {
		return nil, err
	}
	return SchemaMigrations(dialect.WithSchema(schema), factory())
}
