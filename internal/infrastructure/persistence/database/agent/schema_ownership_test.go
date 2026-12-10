package agent

import (
	"slices"
	"strings"
	"testing"

	"github.com/domainry/domainry-foundation/schemaownership"
)

func TestSchemaOwnershipMatchesEveryFreshAgentTableAndPrimaryKey(t *testing.T) {
	tables := SchemaOwnership()
	if err := schemaownership.ValidateAll(tables); err != nil {
		t.Fatal(err)
	}
	migrations, err := schemaMigrationsForTest("sqlite", "")
	if err != nil {
		t.Fatal(err)
	}
	created := map[string]string{}
	for _, migration := range migrations {
		for _, statement := range migration.Statements {
			const prefix = `CREATE TABLE IF NOT EXISTS "`
			if !strings.HasPrefix(statement, prefix) {
				continue
			}
			name, _, found := strings.Cut(strings.TrimPrefix(statement, prefix), `"`)
			if !found || name == "" {
				t.Fatalf("invalid CREATE TABLE statement: %s", statement)
			}
			if _, duplicate := created[name]; duplicate {
				t.Fatalf("Agent table %s is created more than once", name)
			}
			created[name] = statement
		}
	}
	if len(created) != len(tables) {
		t.Fatalf("fresh Agent tables=%d ownership contracts=%d: created=%v owned=%v", len(created), len(tables), sortedKeys(created), OwnedTables())
	}
	for _, table := range tables {
		statement, found := created[table.Name]
		if !found {
			t.Fatalf("Agent table %s has ownership but no canonical DDL", table.Name)
		}
		if !slices.Equal(table.PrimaryKey, []string{"id"}) {
			t.Fatalf("Agent table %s physical primary key=%v want [id]", table.Name, table.PrimaryKey)
		}
		if !strings.Contains(statement, `"id" INTEGER PRIMARY KEY AUTOINCREMENT`) {
			t.Fatalf("Agent table %s has no SQLite BIGINT physical auto-increment ID: %s", table.Name, statement)
		}
		quoted := make([]string, len(table.PrimaryKey))
		for index, column := range table.PrimaryKey {
			quoted[index] = `"` + column + `"`
		}
		if primaryKey := "PRIMARY KEY (" + strings.Join(quoted, ", ") + ")"; !strings.Contains(statement, primaryKey) {
			inlinePrimaryKey := len(table.PrimaryKey) == 1 && table.PrimaryKey[0] == "id" && strings.Contains(statement, `"id" INTEGER PRIMARY KEY AUTOINCREMENT`)
			if !inlinePrimaryKey {
				t.Fatalf("Agent table %s ownership primary key %v does not match DDL: %s", table.Name, table.PrimaryKey, statement)
			}
		}
		if table.Kind == schemaownership.KindEntity && !strings.Contains(statement, `UNIQUE ("`+table.EntityIDColumn+`")`) {
			t.Fatalf("Agent entity table %s has no unique business ID %s: %s", table.Name, table.EntityIDColumn, statement)
		}
	}
}

func TestSchemaOwnershipReturnsIndependentValues(t *testing.T) {
	first, second := SchemaOwnership(), SchemaOwnership()
	if !slices.Equal(OwnedTables(), schemaownership.Names(second)) {
		t.Fatal("Agent owned table names drifted from ownership contracts")
	}
	first[0].PrimaryKey[0] = "changed"
	if second[0].PrimaryKey[0] == "changed" {
		t.Fatal("Agent ownership primary keys share mutable storage")
	}
}

func TestEveryOwnerScopedUserEraseTableParticipatesInSubjectErasure(t *testing.T) {
	indexed := agentSubjectIndexedTables()
	for _, table := range SchemaOwnership() {
		if table.RetentionClass != schemaownership.RetentionUserErase || table.Name == "_agent_runtime_states" {
			continue
		}
		if !slices.Contains(agentSubjectOwnerTables, table.Name) {
			if _, found := indexed[table.Name]; !found {
				t.Fatalf("user-erased Agent table %s is absent from subject erasure", table.Name)
			}
		}
	}
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}
