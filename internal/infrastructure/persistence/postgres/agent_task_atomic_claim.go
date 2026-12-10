package postgres

import (
	"fmt"
	"strings"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

func postgresQualifiedColumns(renderer query.Renderer, relation string, columns []string) string {
	values := make([]string, len(columns))
	for index, column := range columns {
		values[index] = renderer.Identifier(relation) + "." + renderer.Identifier(column)
	}
	return strings.Join(values, ",")
}

// BuildAgentTaskAtomicClaim compiles the post-candidate CAS. The Go Kernel has
// already produced the exact Start decision and digests; PostgreSQL atomically
// commits that decision with queue removal and fairness advancement.
func (Engine) BuildAgentTaskAtomicClaim(renderer query.Renderer, plan agentdriver.AgentTaskAtomicClaimPlan) (string, []any, bool, error) {
	if renderer == nil {
		return "", nil, true, fmt.Errorf("PostgreSQL Agent Task atomic claim renderer is unavailable")
	}
	if err := plan.Validate(); err != nil {
		return "", nil, true, err
	}
	runStatement, args, err := plan.RunUpdate.Returning(plan.ReturningColumns...).Build()
	if err != nil {
		return "", nil, true, fmt.Errorf("build PostgreSQL Agent Task claim Run CAS: %w", err)
	}
	build := &harnessAtomicSQL{renderer: renderer, args: args}
	journal, expectedJournalCount := "journal_write AS (SELECT 1 AS applied FROM updated_run WHERE FALSE)", "0"
	if plan.Journal != nil {
		journal = "journal_write AS (INSERT INTO " + renderer.Table(plan.Journal.Table) + " (" + harnessAtomicColumns(renderer, plan.Journal.Columns) + ") SELECT " +
			build.values(plan.Journal.Values) + " FROM updated_run RETURNING 1 AS applied)"
		expectedJournalCount = "1"
	}
	queueDelete, expectedQueueCount := "queue_delete AS (SELECT 1 AS applied FROM updated_run WHERE FALSE)", "0"
	if plan.DeleteReadyQueue {
		queueDelete = "queue_delete AS (DELETE FROM " + renderer.Table(plan.ReadyQueueTable) + " WHERE " + renderer.Identifier("tenant_id") + "=" + build.value(plan.ReadyQueueTenantID) +
			" AND " + renderer.Identifier("run_id") + "=" + build.value(plan.ReadyQueueRunID) + " AND EXISTS (SELECT 1 FROM updated_run) RETURNING 1 AS applied)"
		expectedQueueCount = "1"
	}
	turn := "fairness_turn AS (SELECT nextval(" + build.value(renderer.Table(plan.SchedulerSequence)) + "::regclass) AS sequence FROM updated_run)"
	queueKey := build.value(plan.SchedulerQueueKey)
	scopeKind := build.value("tenant")
	tenantID := build.value(plan.SchedulerTenantID)
	subjectKey := build.value("")
	updatedAt := build.value(plan.SchedulerUpdatedAt)
	scopeAlias := renderer.Identifier("fairness_scope")
	scopeWrite := "scope_write AS (INSERT INTO " + renderer.Table(plan.SchedulerScopeTable) + " AS " + scopeAlias + " (" +
		harnessAtomicColumns(renderer, []string{"queue_key", "scope_kind", "tenant_key", "subject_key", "last_sequence", "updated_at"}) + ") SELECT " +
		queueKey + "," + scopeKind + "," + tenantID + "," + subjectKey + ",fairness_turn.sequence," + updatedAt + " FROM fairness_turn ON CONFLICT (" +
		harnessAtomicColumns(renderer, []string{"queue_key", "scope_kind", "tenant_key", "subject_key"}) + ") DO UPDATE SET " +
		renderer.Identifier("last_sequence") + "=CASE WHEN " + scopeAlias + "." + renderer.Identifier("last_sequence") + "<EXCLUDED." + renderer.Identifier("last_sequence") +
		" THEN EXCLUDED." + renderer.Identifier("last_sequence") + " ELSE " + scopeAlias + "." + renderer.Identifier("last_sequence") + " END," +
		renderer.Identifier("updated_at") + "=EXCLUDED." + renderer.Identifier("updated_at") + " RETURNING 1 AS applied)"
	assertion := "(SELECT CASE WHEN run_count=0 THEN 1 WHEN run_count=1 AND journal_count=" + expectedJournalCount + " AND queue_count=" + expectedQueueCount + " AND scope_count=1 THEN 1 ELSE 1/(run_count-run_count) END FROM (" +
		"SELECT (SELECT count(*) FROM updated_run) AS run_count,(SELECT count(*) FROM journal_write) AS journal_count,(SELECT count(*) FROM queue_delete) AS queue_count,(SELECT count(*) FROM scope_write) AS scope_count) AS counts)=1"
	statement := "WITH updated_run AS (" + runStatement + ")," + journal + "," + queueDelete + "," + turn + "," + scopeWrite +
		" SELECT " + postgresQualifiedColumns(renderer, "updated_run", plan.ReturningColumns) + " FROM updated_run WHERE " + assertion
	return statement, build.args, true, nil
}
