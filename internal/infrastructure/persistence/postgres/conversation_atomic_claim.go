package postgres

import (
	"fmt"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

// BuildConversationAtomicClaim compiles the already-authorized queued->running
// Decision. Capacity and source validation stay in Go/Repository code; only
// the four physical writes belonging to the same Decision are collapsed.
func (Engine) BuildConversationAtomicClaim(renderer query.Renderer, plan agentdriver.ConversationAtomicClaimPlan) (string, []any, bool, error) {
	if renderer == nil {
		return "", nil, true, fmt.Errorf("PostgreSQL Conversation atomic claim renderer is unavailable")
	}
	if err := plan.Validate(); err != nil {
		return "", nil, true, err
	}
	runStatement, args, err := plan.RunUpdate.Returning("run_id").Build()
	if err != nil {
		return "", nil, true, fmt.Errorf("build PostgreSQL Conversation claim Run CAS: %w", err)
	}
	build := &harnessAtomicSQL{renderer: renderer, args: args}
	eventWrite := "event_write AS (INSERT INTO " + renderer.Table(plan.Event.Table) + " (" + harnessAtomicColumns(renderer, plan.Event.Columns) + ") SELECT " +
		build.values(plan.Event.Values) + " FROM updated_run RETURNING 1 AS applied)"
	queueDelete := "queue_delete AS (DELETE FROM " + renderer.Table(plan.ReadyQueueTable) + " WHERE " +
		renderer.Identifier("scope_key") + "=" + build.value(plan.ReadyQueueScopeKey) + " AND " + renderer.Identifier("run_id") + "=" + build.value(plan.ReadyQueueRunID) +
		" AND EXISTS (SELECT 1 FROM updated_run) RETURNING 1 AS applied)"
	queueKey := build.value(plan.SchedulerQueueKey)
	tenantID := build.value(plan.SchedulerTenantID)
	sequence := build.value(plan.SchedulerSequence)
	updatedAt := build.value(plan.SchedulerUpdatedAt)
	subjectID := build.value(plan.SchedulerSubjectID)
	scopeAlias := renderer.Identifier("fairness_scope")
	columns := harnessAtomicColumns(renderer, []string{"queue_key", "scope_kind", "tenant_key", "subject_key", "last_sequence", "updated_at"})
	scopeWrite := "scope_write AS (INSERT INTO " + renderer.Table(plan.SchedulerScopeTable) + " AS " + scopeAlias + " (" + columns + ") " +
		"SELECT " + queueKey + "::text," + build.value("tenant") + "::text," + tenantID + "::text," + build.value("") + "::text," + sequence + "::bigint," + updatedAt + "::bigint FROM updated_run UNION ALL " +
		"SELECT " + queueKey + "::text," + build.value("subject") + "::text," + tenantID + "::text," + subjectID + "::text," + sequence + "::bigint," + updatedAt + "::bigint FROM updated_run ON CONFLICT (" +
		harnessAtomicColumns(renderer, []string{"queue_key", "scope_kind", "tenant_key", "subject_key"}) + ") DO UPDATE SET " +
		renderer.Identifier("last_sequence") + "=CASE WHEN " + scopeAlias + "." + renderer.Identifier("last_sequence") + "<EXCLUDED." + renderer.Identifier("last_sequence") +
		" THEN EXCLUDED." + renderer.Identifier("last_sequence") + " ELSE " + scopeAlias + "." + renderer.Identifier("last_sequence") + " END," +
		renderer.Identifier("updated_at") + "=EXCLUDED." + renderer.Identifier("updated_at") + " RETURNING 1 AS applied)"
	assertion := "(SELECT CASE WHEN event_count=1 AND queue_count=1 AND scope_count=2 THEN 1 ELSE 1/(event_count-event_count) END FROM (" +
		"SELECT (SELECT count(*) FROM event_write) AS event_count,(SELECT count(*) FROM queue_delete) AS queue_count,(SELECT count(*) FROM scope_write) AS scope_count) AS counts)=1"
	statement := "WITH updated_run AS (" + runStatement + ")," + eventWrite + "," + queueDelete + "," + scopeWrite +
		" SELECT 1 FROM updated_run WHERE " + assertion
	return statement, build.args, true, nil
}
