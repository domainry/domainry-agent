package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-orm/query"
)

func TestMonitoringRuntimeStateUsesOneHotColumnStageWithPostgreSQLPlan(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	now := time.Now().UTC()

	assertOneStage := func(label string) monitoringmodel.PersistenceSnapshot {
		t.Helper()
		fixture.postgresql.ResetStatementCount()
		var snapshot monitoringmodel.PersistenceSnapshot
		if err := repository.monitoringRuntimeStateSLI(t.Context(), now, &snapshot); err != nil {
			t.Fatalf("%s runtime-state monitoring: %v", label, err)
		}
		if statements := fixture.postgresql.StatementCount(); statements != 1 {
			t.Fatalf("%s runtime-state SQL stages=%d want=1", label, statements)
		}
		return snapshot
	}
	assertOneStage("empty")

	insert := query.NewInsertBuilder(fixture.store.Renderer(), agentRunTable).Columns(
		"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "status", "harness_mode", "payload_json", "created_at", "updated_at",
	)
	for index := 0; index < 100; index++ {
		identity := fmt.Sprintf("monitoring-runtime-%03d", index)
		insert.Values(agentRunKindTask, identity, "monitoring-runtime-tenant", identity, identity, "pending", string(harness.RunModeTask), []byte(`{}`), now.UnixMilli(), now.UnixMilli())
	}
	statement, args, err := insert.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	populated := assertOneStage("100 rows")
	if populated.ReadyRuns != 100 || populated.ProjectionDrift != (monitoringmodel.ProjectionDriftSLI{}) {
		t.Fatalf("populated runtime-state snapshot=%+v drift=%+v", populated, populated.ProjectionDrift)
	}

	statement, args, err = repository.monitoringRuntimeStateStatement(now)
	if err != nil {
		t.Fatal(err)
	}
	upper := strings.ToUpper(statement)
	for _, cold := range []string{"PAYLOAD_JSON", "KERNEL_STATE_JSON", "HARNESS_ENVELOPE_JSON"} {
		if strings.Contains(upper, cold) {
			t.Fatalf("runtime-state monitoring selected cold column %s: %s", cold, statement)
		}
	}
	var plan string
	if err = fixture.store.Database().QueryRowContext(t.Context(), "EXPLAIN (FORMAT JSON) "+statement, args...).Scan(&plan); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan, `"Node Type": "Aggregate"`) || !strings.Contains(plan, `"Node Type": "Seq Scan"`) || strings.Count(plan, `"Relation Name": "_agent_runs"`) != 1 {
		t.Fatalf("runtime-state PostgreSQL plan is not one aggregate table stage: %s", plan)
	}
}
