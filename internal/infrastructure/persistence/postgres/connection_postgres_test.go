package postgres

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/base"
	"github.com/domainry/domainry-agent/internal/testsupport/databasetest"
)

func TestOpenConnectionAppliesProductionPolicy(t *testing.T) {
	postgresql := databasetest.OpenPostgreSQL(t)
	connection, err := OpenConnection(t.Context(), base.ConnectionOptions{DSN: postgresql.DSN(), Schema: postgresql.Schema()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if closeErr := connection.Close(); closeErr != nil {
			t.Errorf("close production-policy PostgreSQL connection: %v", closeErr)
		}
	})

	if maximum := connection.DB.Stats().MaxOpenConnections; maximum != 8 {
		t.Fatalf("max open connections = %d, want 8", maximum)
	}
	settings := map[string]string{}
	for _, name := range []string{"statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout", "default_transaction_isolation"} {
		var value string
		if err = connection.DB.QueryRowContext(t.Context(), "SHOW "+name).Scan(&value); err != nil {
			t.Fatalf("read PostgreSQL setting %s: %v", name, err)
		}
		settings[name] = value
	}
	if settings["statement_timeout"] != "30s" || settings["lock_timeout"] != "5s" || settings["idle_in_transaction_session_timeout"] != "30s" || settings["default_transaction_isolation"] != "read committed" {
		t.Fatalf("PostgreSQL runtime settings = %#v", settings)
	}
}
