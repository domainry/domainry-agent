package agent

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
)

type agentTaskOperatorAuditRecorder struct {
	requests []agentpersistence.AgentTaskAuditRequest
}

func (recorder *agentTaskOperatorAuditRecorder) AppendAgentTaskAudit(_ context.Context, request agentpersistence.AgentTaskAuditRequest) error {
	recorder.requests = append(recorder.requests, request)
	return nil
}

func TestTaskOperatorActionsUsePhysicalLedgerAndHydrateReadModel(t *testing.T) {
	store, database := openAgentStore(t)
	repository := NewAgentTaskRunStore(store)
	now := time.Date(2026, 12, 3, 18, 0, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{
		ID: "task-operator-ledger", TenantID: "tenant-operator-ledger", TaskKey: "review", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunDeadLetter, Outcome: "uncertain", Output: map[string]any{"decision": "unknown"},
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, State: "provider_outcome_uncertain", ExternalRunID: "provider-operator-ledger"},
		IdempotencyKey: "task-operator-ledger", MaxAttempts: 1, Revision: 4, CreatedAt: now, UpdatedAt: now,
	}
	if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
		t.Fatalf("create replayed=%t err=%v", replayed, err)
	}
	clock := now.Add(time.Minute)
	service := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return clock })
	actor := agentpersistence.AgentTaskActor{Known: true, TenantID: run.TenantID, UserID: "operator-1"}
	audit := &agentTaskOperatorAuditRecorder{}
	resolved, replayed, err := service.Operate(t.Context(), run.TenantID, run.ID, "resolve", "resolve-once", "operator verified provider outcome", actor, audit)
	if err != nil || replayed || resolved.Status != agentmodel.AgentTaskRunManualReview {
		t.Fatalf("resolve replayed=%t run=%+v err=%v", replayed, resolved, err)
	}
	clock = clock.Add(time.Minute)
	overridden, err := service.OverrideOutput(t.Context(), run.TenantID, run.ID, map[string]any{"decision": "approved"}, actor, "operator supplied final output", audit)
	if err != nil || overridden.Output["decision"] != "approved" {
		t.Fatalf("override run=%+v err=%v", overridden, err)
	}
	stored, found, err := repository.Get(t.Context(), run.TenantID, run.ID)
	if err != nil || !found || len(stored.Operations) != 1 || len(stored.ManualOverrides) != 1 || len(stored.Evidence.AuditRefs) != 2 {
		t.Fatalf("stored=%+v found=%t err=%v", stored, found, err)
	}
	if stored.Operations[0].IdempotencyKey != "resolve-once" || stored.ManualOverrides[0].NewOutput["decision"] != "approved" || len(audit.requests) != 2 {
		t.Fatalf("operation=%+v override=%+v audits=%d", stored.Operations, stored.ManualOverrides, len(audit.requests))
	}
	replayedRun, replayed, err := service.Operate(t.Context(), run.TenantID, run.ID, "resolve", "resolve-once", "same command", actor, audit)
	if err != nil || !replayed || replayedRun.Revision != stored.Revision || len(audit.requests) != 2 {
		t.Fatalf("replay=%+v replayed=%t audits=%d err=%v", replayedRun, replayed, len(audit.requests), err)
	}
	var actionCount int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+agentTaskOperatorActionTable+" WHERE scope_key=? AND run_id=?", run.TenantID, run.ID).Scan(&actionCount); err != nil || actionCount != 2 {
		t.Fatalf("action rows=%d err=%v", actionCount, err)
	}
	var payload []byte
	if err = database.QueryRowContext(t.Context(), "SELECT payload_json FROM "+agentRunTable+" WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindTask, run.TenantID, run.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var snapshot map[string]json.RawMessage
	if err = json.Unmarshal(payload, &snapshot); err != nil {
		t.Fatal(err)
	}
	if _, exists := snapshot["operations"]; exists {
		t.Fatal("operator actions remained duplicated in Task payload_json")
	}
	if _, exists := snapshot["manual_overrides"]; exists {
		t.Fatal("output overrides remained duplicated in Task payload_json")
	}
	var evidence map[string]json.RawMessage
	if err = json.Unmarshal(snapshot["evidence"], &evidence); err != nil {
		t.Fatal(err)
	}
	if _, exists := evidence["audit_refs"]; exists {
		t.Fatal("audit references remained duplicated in Task payload_json")
	}
}
