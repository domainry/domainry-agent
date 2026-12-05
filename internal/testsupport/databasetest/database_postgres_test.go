package databasetest

import "testing"

func TestOpenPostgreSQLAppliesProductionAcceptancePolicy(t *testing.T) {
	postgresql := OpenPostgreSQL(t)
	if maximum := postgresql.Database().Stats().MaxOpenConnections; maximum != 8 {
		t.Fatalf("PostgreSQL acceptance pool maximum = %d, want 8", maximum)
	}
	settings := map[string]string{}
	for _, name := range []string{"statement_timeout", "lock_timeout", "idle_in_transaction_session_timeout", "default_transaction_isolation"} {
		var value string
		if err := postgresql.Database().QueryRowContext(t.Context(), "SHOW "+name).Scan(&value); err != nil {
			t.Fatalf("read PostgreSQL acceptance setting %s: %v", name, err)
		}
		settings[name] = value
	}
	if settings["statement_timeout"] != "30s" || settings["lock_timeout"] != "5s" || settings["idle_in_transaction_session_timeout"] != "30s" || settings["default_transaction_isolation"] != "read committed" {
		t.Fatalf("PostgreSQL acceptance settings = %#v", settings)
	}
}
