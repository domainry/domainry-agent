package agent

import (
	"database/sql"
	"math"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
)

func TestAgentMonitoringSnapshotUsesAdmissionStateAndActiveWorkBudget(t *testing.T) {
	store, _ := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	limits := agentsdk.ConversationExecutionLimits{
		MaxQueuedPerUser: 2, MaxQueuedPerTenant: 4,
		MaxRunningPerUser: 1, MaxRunningPerTenant: 2,
	}
	if err := repo.ConfigureConversationExecutionLimits(limits); err != nil {
		t.Fatal(err)
	}
	a := conversationTestAuthority()
	b := a
	b.UserID = "monitoring-user-b"
	createAndQueue := func(client string, authority agentsdk.ConversationAuthority) agentsdk.ConversationRun {
		conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: client}, authority)
		if err != nil {
			t.Fatal(err)
		}
		run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: client + "-message", Message: "monitor"}, authority)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	createAndQueue("monitor-a", a)
	createAndQueue("monitor-b", b)
	claim, found, err := repo.Claim(t.Context(), a.RuntimeID, "monitoring-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v err=%v", found, err)
	}

	limit := 1.0
	price := &agentsdk.ConversationModelPrice{Currency: "CNY", InputPerMillion: 10000, OutputPerMillion: 10000}
	ledger := conversationWorkLedger{
		Budget: agentsdk.ConversationWorkBudget{MaxInputTokens: 100, MaxOutputTokens: 100, MaxDurationSeconds: 100, MaxModelCost: &limit, Currency: "CNY"},
		Usage:  agentsdk.ConversationWorkUsage{InputTokens: 10, OutputTokens: 5, DurationMilliseconds: 1000, ModelCost: .1, Currency: "CNY", CostKnown: true, StartedAt: time.Now().Add(-time.Minute)},
		Reservations: map[string]conversationWorkReservation{
			"active": {ConversationWorkStepReservation: agentpersistence.ConversationWorkStepReservation{InputTokenUpperBound: 20, MaxOutputTokens: 10, MaxDurationMilliseconds: 9000, Price: price}, StartedAt: time.Now().Add(-time.Second)},
		},
		Allocations: map[string]conversationWorkAllocation{}, UpdatedAt: time.Now(),
	}
	if err = repo.transaction(t.Context(), func(tx *sql.Tx) error {
		return repo.saveConversationWorkLedger(t.Context(), tx, "monitoring-root", a, ledger, true)
	}); err != nil {
		t.Fatal(err)
	}

	snapshot, err := repo.AgentMonitoringSnapshot(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.QueueDepth != 1 || snapshot.WaitingByReason["queued"] != 1 || snapshot.LiveRunning != 1 {
		t.Fatalf("queue/running snapshot=%+v", snapshot)
	}
	if snapshot.ReadyRuns != 1 || snapshot.StaleLeases != 0 || snapshot.RetryScheduledRuns != 0 {
		t.Fatalf("runtime-state snapshot=%+v", snapshot)
	}
	if snapshot.ProjectionDrift != (monitoringmodel.ProjectionDriftSLI{}) {
		t.Fatalf("healthy projection drift=%+v", snapshot.ProjectionDrift)
	}
	if !snapshot.CapacityConfigured || snapshot.PeakTenantQueue != 1 || snapshot.TenantQueueLimit != 4 || snapshot.PeakTenantRunning != 1 || snapshot.TenantRunningLimit != 2 {
		t.Fatalf("tenant capacity snapshot=%+v", snapshot)
	}
	if snapshot.OldestQueuedAge < 0 || snapshot.ArrivalRate <= 0 || snapshot.CompletionRate != 0 {
		t.Fatalf("queue rates snapshot=%+v", snapshot)
	}
	// Usage plus the active reservation consumes 40% of the cost budget.
	if !snapshot.ModelBudgetConfigured || !snapshot.ModelBudgetKnown || math.Abs(snapshot.ModelBudgetCurrent-.4) > 1e-9 || snapshot.ModelBudgetLimit != 1 {
		t.Fatalf("model budget snapshot=%+v", snapshot)
	}

	if err = repo.Finish(t.Context(), claim, agentsdk.ConversationModelResult{Content: "done"}, ""); err != nil {
		t.Fatal(err)
	}
	snapshot, err = repo.AgentMonitoringSnapshot(t.Context(), time.Now().UTC())
	if err != nil || snapshot.CompletionTotal != 1 || snapshot.CompletionGood != 1 || snapshot.CompletionBad != 0 || snapshot.CompletionRate <= 0 {
		t.Fatalf("completion snapshot=%+v err=%v", snapshot, err)
	}
}

func TestAgentMonitoringSnapshotReportsHotProjectionDriftWithoutPayloadScan(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "projection-drift"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "projection-drift-message", Message: "audit hot projections"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET harness_mode='task', kernel_lease_owner='rogue-owner', kernel_status='running', payload_json='{broken', kernel_state_json='{broken' WHERE run_kind='conversation' AND run_id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	snapshot, err := repository.AgentMonitoringSnapshot(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ProjectionDrift.Runs != 1 || snapshot.ProjectionDrift.Identity != 1 || snapshot.ProjectionDrift.Lease != 1 || snapshot.ProjectionDrift.KernelState != 1 {
		t.Fatalf("hot projection drift=%+v", snapshot.ProjectionDrift)
	}
}
