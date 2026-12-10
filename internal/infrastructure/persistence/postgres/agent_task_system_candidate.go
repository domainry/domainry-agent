package postgres

import (
	"fmt"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

// BuildAgentTaskSystemCandidate keeps fairness cardinality at one row per
// tenant. The LATERAL subquery reads only that tenant's first ready Run; the
// outer query then orders those bounded candidates by the durable tenant turn.
func (Engine) BuildAgentTaskSystemCandidate(renderer query.Renderer, plan agentdriver.AgentTaskSystemCandidatePlan) (string, []any, bool, error) {
	if renderer == nil {
		return "", nil, true, fmt.Errorf("PostgreSQL Agent Task system candidate renderer is unavailable")
	}
	if err := plan.Validate(); err != nil {
		return "", nil, true, err
	}
	build := &harnessAtomicSQL{renderer: renderer}
	queueKey := build.value(plan.QueueKey)
	recoveryStaleBefore := build.value(plan.RecoveryStaleBefore)
	workerOwner := build.value(plan.WorkerOwner)
	runKind := build.value("task")
	pending := build.value("pending")
	retryScheduled := build.value("retry_scheduled")
	readyAt := build.value(plan.ReadyAt)
	worker := renderer.Identifier("task_worker_scope")
	clock := renderer.Identifier("task_scheduler_clock")
	turn := renderer.Identifier("task_scheduler_scope")
	run := renderer.Identifier("ready_run")
	lockCandidate := ""
	if plan.LockCandidate {
		lockCandidate = " FOR UPDATE SKIP LOCKED"
	}
	statement := "SELECT " + postgresQualifiedColumns(renderer, "ready_run", plan.ReturningColumns) +
		" FROM " + renderer.Table(plan.WorkerScopeTable) + " AS " + worker +
		" JOIN " + renderer.Table(plan.SchedulerClockTable) + " AS " + clock + " ON " + clock + "." + renderer.Identifier("queue_key") + "=" + queueKey +
		" AND " + clock + "." + renderer.Identifier("last_recovery_at") + ">" + recoveryStaleBefore +
		" LEFT JOIN " + renderer.Table(plan.SchedulerScopeTable) + " AS " + turn + " ON " + turn + "." + renderer.Identifier("queue_key") + "=" + queueKey +
		" AND " + turn + "." + renderer.Identifier("scope_kind") + "='tenant' AND " + turn + "." + renderer.Identifier("tenant_key") + "=" + worker + "." + renderer.Identifier("scope_key") +
		" AND " + turn + "." + renderer.Identifier("subject_key") + "=''" +
		" JOIN LATERAL (SELECT " + harnessAtomicColumns(renderer, plan.ReturningColumns) + " FROM " + renderer.Table(plan.RunTable) +
		" WHERE " + renderer.Identifier("tenant_id") + "=" + worker + "." + renderer.Identifier("scope_key") +
		" AND " + renderer.Identifier("run_kind") + "=" + runKind + " AND " + renderer.Identifier("status") + " IN (" + pending + "," + retryScheduled + ")" +
		" AND " + renderer.Identifier("ready_at") + "<=" + readyAt + " ORDER BY " + renderer.Identifier("ready_at") + "," + renderer.Identifier("created_at") + "," + renderer.Identifier("run_id") + " LIMIT 1" + lockCandidate + ") AS " + run + " ON TRUE" +
		" WHERE " + worker + "." + renderer.Identifier("owner") + "=" + workerOwner +
		" ORDER BY COALESCE(" + turn + "." + renderer.Identifier("last_sequence") + ",0)," + worker + "." + renderer.Identifier("scope_key") + " LIMIT 1"
	return statement, build.args, true, nil
}
