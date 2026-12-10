package postgres

import (
	"context"
	"fmt"
	"strings"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
	"github.com/domainry/domainry-orm/sqlhost"
)

func postgresAtomicUpsert(build *harnessAtomicSQL, name, source string, value agentdriver.AtomicUpsert) string {
	statement := name + " AS (INSERT INTO " + build.renderer.Table(value.Table) + " (" +
		harnessAtomicColumns(build.renderer, value.Columns) + ") SELECT " + build.values(value.Values) + " FROM " + source +
		" ON CONFLICT (" + harnessAtomicColumns(build.renderer, value.ConflictColumns) + ") "
	if len(value.UpdateColumns) == 0 {
		statement += "DO NOTHING"
	} else {
		assignments := make([]string, len(value.UpdateColumns))
		for index, column := range value.UpdateColumns {
			quoted := build.renderer.Identifier(column)
			assignments[index] = quoted + "=EXCLUDED." + quoted
		}
		statement += "DO UPDATE SET " + strings.Join(assignments, ",")
	}
	return statement + " RETURNING 1 AS applied)"
}

// CommitAgentTaskAdmission persists the Run and every discovery projection in
// one PostgreSQL statement. A replay inserts nothing and therefore cannot
// refresh queue/scope state for a command whose immutable envelope conflicted.
func (Engine) CommitAgentTaskAdmission(
	ctx context.Context,
	database sqlhost.Database,
	renderer query.Renderer,
	plan agentdriver.AgentTaskAtomicAdmissionPlan,
) (agentdriver.AgentTaskAtomicAdmissionResult, error) {
	if database == nil || renderer == nil {
		return agentdriver.AgentTaskAtomicAdmissionResult{Supported: true}, fmt.Errorf("PostgreSQL Agent Task admission dependencies are invalid")
	}
	if err := plan.Validate(); err != nil {
		return agentdriver.AgentTaskAtomicAdmissionResult{Supported: true}, err
	}
	build := &harnessAtomicSQL{renderer: renderer}
	admitted := "admitted_run AS (INSERT INTO " + renderer.Table(plan.Run.Table) + " (" +
		harnessAtomicColumns(renderer, plan.Run.Columns) + ") VALUES (" + build.values(plan.Run.Values) + ") ON CONFLICT DO NOTHING RETURNING 1 AS applied)"
	ctes := []string{
		admitted,
		postgresAtomicUpsert(build, "clock_write", "admitted_run", plan.Clock),
		postgresAtomicUpsert(build, "queue_write", "admitted_run", plan.ReadyQueue),
		postgresAtomicUpsert(build, "worker_scope_write", "admitted_run", plan.WorkerScope),
	}
	statement := "WITH " + strings.Join(ctes, ",") +
		" SELECT CASE WHEN run_count=0 THEN 0 WHEN run_count=1 AND queue_count=1 AND worker_scope_count=1 THEN 1 ELSE 1/(run_count-run_count) END" +
		" FROM (SELECT (SELECT count(*) FROM admitted_run) AS run_count,(SELECT count(*) FROM clock_write) AS clock_count," +
		"(SELECT count(*) FROM queue_write) AS queue_count,(SELECT count(*) FROM worker_scope_write) AS worker_scope_count) AS committed"
	var applied int
	if err := database.QueryRowContext(ctx, statement, build.args...).Scan(&applied); err != nil {
		return agentdriver.AgentTaskAtomicAdmissionResult{Supported: true}, fmt.Errorf("execute PostgreSQL Agent Task atomic admission: %w", err)
	}
	return agentdriver.AgentTaskAtomicAdmissionResult{Supported: true, Applied: applied == 1}, nil
}
