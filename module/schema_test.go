package module

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/domainry/domainry-foundation/schemaownership"
	ormmigration "github.com/domainry/domainry-orm/migration"
)

func TestMySQLSchemaBaselineChecksumsArePinned(t *testing.T) {
	expected := map[uint]struct {
		name     string
		checksum string
	}{
		1:  {"agent_foundation", "be024830bfe73a02a6e5ec8456ef4dc4376325e52f187d6f21d82c3f0d1bce6e"},
		2:  {"agent_conversations", "077d5c140c6352654edf104c96502af3babc9e7a97d2a64cc81c983d4b1f3d67"},
		3:  {"agent_conversation_execution", "1a613ac2eb66bc389c5e98a08b87638a807b5d212b4c75e9a099dd5b378d90d9"},
		4:  {"agent_conversation_interactions", "a52c73de59e5fc2e655286e0c5da76806fe87621b0b0c83390c96a5aa4d4001b"},
		6:  {"agent_conversation_artifacts", "6ab27125cbdcab1ffc2763c471230bdd8443e844540c33c55e41d2244306e161"},
		15: {"agent_tasks", "b299b4421f2eea22da8266ed7365db1356ebb77884daae43e1ff0638c3ccc755"},
		19: {"agent_conversation_capacity", "a78da2f29a0f52b2292c1dc98ffd3f248d820fa3b41c1fdacaf00ed1eab196af"},
		20: {"agent_peer_collaboration", "7bc97617e6d2a35530eae4f8c1cdd05ac18f809be0aa66ea9ce916c612aed829"},
		27: {"delegation_execution_subjects", "e6ad2cb409dc560d0d09bddd88f53254b1ba216c5c6f55c7e7bf7f15d7b1fc13"},
		28: {"delegation_source_releases", "7f2ec34e01b971a095ae78f6bb42f1dd9d304e9352af18a7d7072c8da748c1dd"},
		29: {"agent_contract_publications", "9694df4aba9b7e1f238c70ae96e2311ce900808b8151f8468f400e39be1dd651"},
		30: {"agent_conversation_work_budget", "1d846122463fa32d1259e0d4a8691dc4815b37c5d19591534dd5720d1c3c9e0b"},
		34: {"agent_conversation_forks", "cbc83366ca48f621e57009a7b4b545765999b94fa6edcde3c703beb1cbb596c3"},
		35: {"agent_capability_improvements", "50403b5909d79086a8026ffed64a696e86e8d8d6c30965aa811886ff9d3eefd6"},
		36: {"agent_scoped_memories", "df24af04cafa726686981cc62aa49a88052a7d69058ee25a689a356bf7afc275"},
		37: {"agent_run_memory_candidates", "0522111c38dae231938439ef723223593cd7d1c902766e5fc965c05cf4b8d020"},
		38: {"agent_context_lineage", "cb1b5c4e4233fbb483a656448bc632f0777e02ec8ac7a264c8f59e2661192a82"},
	}
	migrations, err := SchemaMigrations("mysql", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) != len(expected) {
		t.Errorf("published migrations=%d want=%d", len(migrations), len(expected))
	}
	for _, migration := range migrations {
		want, found := expected[migration.Version]
		if !found {
			t.Errorf("migration v%d %q has no published checksum pin", migration.Version, migration.Name)
			continue
		}
		if migration.Name != want.name {
			t.Errorf("migration v%d name=%q want=%q", migration.Version, migration.Name, want.name)
		}
		if got := runtimeOwnedMigrationChecksum(migration); got != want.checksum {
			t.Errorf("migration v%d %s checksum=%s want=%s", migration.Version, migration.Name, got, want.checksum)
		}
	}
}

func runtimeOwnedMigrationChecksum(migration ormmigration.Migration) string {
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%d\x00%s\x00", migration.Version, strings.TrimSpace(migration.Name))
	for _, statement := range migration.Statements {
		_, _ = fmt.Fprintf(hash, "%s\x00", statement)
	}
	if migration.Baseline != nil {
		for _, table := range migration.Baseline.Tables {
			_, _ = fmt.Fprintf(hash, "table\x00%s\x00", table.Name)
			for _, column := range table.Columns {
				_, _ = fmt.Fprintf(hash, "column\x00%s\x00%s\x00%t\x00%t\x00", column.Name, column.Type, column.Nullable, column.PrimaryKey)
			}
			for _, index := range table.Indexes {
				_, _ = fmt.Fprintf(hash, "index\x00%s\x00%t\x00%s\x00", index.Name, index.Unique, strings.Join(index.Columns, ","))
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func TestModulePublishesOnlyAgentOwnedSchema(t *testing.T) {
	tables := SchemaOwnership()
	if err := schemaownership.ValidateAll(tables); err != nil {
		t.Fatal(err)
	}
	if len(tables) != 50 || !slices.Equal(OwnedTables(), schemaownership.Names(tables)) {
		t.Fatalf("Agent schema ownership=%d tables=%v", len(tables), OwnedTables())
	}
	for _, table := range tables {
		if table.Owner != "agent" || !strings.HasPrefix(table.Name, "_agent_") {
			t.Fatalf("Agent Module claimed foreign table: %+v", table)
		}
	}
}

func TestModulePublishesCanonicalAgentMigrations(t *testing.T) {
	migrations, err := SchemaMigrations("sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	statements := ""
	for _, migration := range migrations {
		statements += strings.Join(migration.Statements, "\n")
	}
	for _, table := range OwnedTables() {
		if !strings.Contains(statements, `CREATE TABLE IF NOT EXISTS "`+table+`"`) {
			t.Fatalf("canonical Agent migrations omit %s", table)
		}
	}
}
