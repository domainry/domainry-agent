package agent

import (
	"testing"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

func TestTaskWorkflowCompletionDeliveryUsesDurableSingleOwnerCAS(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	completedAt := now.Add(-time.Second)
	run := agentmodel.AgentTaskRun{
		ID: "workflow-delivery-run", TenantID: "workflow-delivery-tenant", ProcessID: "process-1", NodeInstanceID: "node-1",
		TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunSucceeded, Outcome: "success",
		IdempotencyKey: "workflow-delivery-command", Revision: 4, CreatedAt: now.Add(-time.Minute), UpdatedAt: completedAt, CompletedAt: &completedAt,
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"},
	}
	created, replayed, err := createAgentTestTaskRun(t, repository, run)
	if err != nil || replayed {
		t.Fatalf("create replayed=%v err=%v", replayed, err)
	}
	monitoring := newTestConversationStore(t, store)
	snapshot, err := monitoring.AgentMonitoringSnapshot(t.Context(), now)
	if err != nil || snapshot.ReconciliationBacklog.TaskDeliveries != 1 {
		t.Fatalf("pending Task delivery backlog=%+v err=%v", snapshot.ReconciliationBacklog, err)
	}

	claimed := created
	claimed.Reconciliation.State = "workflow_callback_delivering"
	claimed.Reconciliation.Reason = "workflow completion callback delivery is in progress"
	claimed.Reconciliation.LastCheckedAt = &now
	claimed.Revision++
	claimed.UpdatedAt = now
	owned, err := repository.ClaimTaskWorkflowCompletionDelivery(t.Context(), claimed, created.Revision, now.Add(-2*time.Minute))
	if err != nil || !owned {
		t.Fatalf("first claim owned=%v err=%v", owned, err)
	}
	if secondOwned, secondErr := repository.ClaimTaskWorkflowCompletionDelivery(t.Context(), claimed, created.Revision, now.Add(-2*time.Minute)); secondErr != nil || secondOwned {
		t.Fatalf("second claim owned=%v err=%v", secondOwned, secondErr)
	}

	delivered := claimed
	delivered.Reconciliation.Required = false
	delivered.Reconciliation.State = "workflow_callback_delivered"
	delivered.Reconciliation.Reason = ""
	delivered.Revision++
	delivered.UpdatedAt = now.Add(time.Millisecond)
	acknowledged, err := repository.UpdateTaskWorkflowCompletionDelivered(t.Context(), delivered, claimed.Revision)
	if err != nil || !acknowledged {
		t.Fatalf("acknowledged=%v err=%v", acknowledged, err)
	}
	var required bool
	var state string
	var revision int64
	if err = database.QueryRowContext(t.Context(), `SELECT task_reconciliation_required, task_reconciliation_state, task_revision FROM _agent_runs WHERE scope_key=? AND run_id=?`, run.TenantID, run.ID).Scan(&required, &state, &revision); err != nil {
		t.Fatal(err)
	}
	if required || state != "workflow_callback_delivered" || revision != delivered.Revision {
		t.Fatalf("required=%v state=%q revision=%d want_revision=%d", required, state, revision, delivered.Revision)
	}
	snapshot, err = monitoring.AgentMonitoringSnapshot(t.Context(), now.Add(time.Second))
	if err != nil || snapshot.ReconciliationBacklog.TaskDeliveries != 0 {
		t.Fatalf("delivered Task backlog=%+v err=%v", snapshot.ReconciliationBacklog, err)
	}
}
