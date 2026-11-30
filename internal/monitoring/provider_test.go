package monitoring

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	identitysdk "github.com/domainry/domainry-identity-sdk"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
)

type persistenceStub struct {
	snapshot monitoringmodel.PersistenceSnapshot
	err      error
}

type traceDetailPersistenceStub struct {
	persistenceStub
	detail    monitoringcontract.TraceDetail
	request   monitoringcontract.TraceDetailRequest
	principal monitoringcontract.TraceDetailPrincipal
}

func (stub *traceDetailPersistenceStub) AgentTraceDetail(_ context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	stub.request, stub.principal = request, principal
	return stub.detail, nil
}

func (stub persistenceStub) AgentMonitoringSnapshot(context.Context, time.Time) (monitoringmodel.PersistenceSnapshot, error) {
	return stub.snapshot, stub.err
}

type runtimeStub struct {
	snapshot monitoringmodel.RuntimeSnapshot
}

type controlStateStub struct {
	run   agentmodel.AgentTaskRun
	found bool
	err   error
}

func (stub *controlStateStub) Get(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error) {
	return stub.run, stub.found, stub.err
}

func (stub runtimeStub) AgentRuntimeMonitoringSnapshot() monitoringmodel.RuntimeSnapshot {
	return stub.snapshot
}

func TestAgentProviderPublishesLowCardinalityCapacityQueueAndSLO(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	persistence := monitoringmodel.PersistenceSnapshot{
		ObservedAt: now, Window: monitoringmodel.CompletionWindow,
		QueueDepth: 7, OldestQueuedAge: 8 * time.Minute, ArrivalRate: .2, CompletionRate: .1,
		WaitingByReason: map[string]int{"queued": 3, "retry_scheduled": 1, "waiting_approval": 1, "waiting_confirmation": 1, "waiting_user": 0, "needs_reconciliation": 1},
		LiveRunning:     3, PeakWorkspaceQueue: 7, PeakWorkspaceRunning: 3,
		WorkspaceQueueLimit: 10, WorkspaceRunningLimit: 4, CapacityConfigured: true,
		ModelBudgetConfigured: true, ModelBudgetKnown: true, ModelBudgetCurrent: .82, ModelBudgetLimit: 1,
		CompletionTotal: 10, CompletionGood: 9, CompletionBad: 1,
	}
	runtime := runtimeStub{snapshot: monitoringmodel.RuntimeSnapshot{
		WorkerSlots: 4, WorkerRunning: true, ModelConfigured: true, ModelReady: true, ToolsConfigured: true, ToolsReady: true,
	}}
	provider, err := NewProvider(Sources{Persistence: persistenceStub{snapshot: persistence}, Conversation: func() RuntimeSource { return runtime }, Control: &controlStateStub{}}, "module")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = func() time.Time { return now }
	observation, err := provider.Observe(t.Context())
	if err != nil || observation.Validate() != nil {
		t.Fatalf("observation=%+v err=%v validate=%v", observation, err, observation.Validate())
	}
	if observation.Status != monitoringcontract.OwnerStatusDegraded || len(observation.Capacities) != 4 || len(observation.Queues) != 1 || len(observation.Dependencies) != 2 || len(observation.SLOInputs) != 1 || len(observation.Controls) != 1 || observation.Controls[0].Permission != "agent.tasks.retry" {
		t.Fatalf("unexpected observation=%+v", observation)
	}
	capacities := map[string]monitoringcontract.CapacityObservation{}
	for _, capacity := range observation.Capacities {
		capacities[capacity.Key] = capacity
	}
	if value := capacities[capacityWorkspaceQueue]; value.Current == nil || *value.Current != 7 || value.ConfiguredLimit == nil || *value.ConfiguredLimit != 10 || value.Headroom == nil || *value.Headroom != 3 || value.State != monitoringcontract.CapacityStateWarning {
		t.Fatalf("workspace queue capacity=%+v", value)
	}
	if value := capacities[capacityWorkerSlots]; value.Current == nil || *value.Current != 3 || value.ConfiguredLimit == nil || *value.ConfiguredLimit != 4 {
		t.Fatalf("worker capacity=%+v", value)
	}
	if observation.Queues[0].State != monitoringcontract.QueueStateNotConverging || observation.Queues[0].Depth == nil || *observation.Queues[0].Depth != 7 || observation.Queues[0].OldestAgeSeconds == nil || *observation.Queues[0].OldestAgeSeconds != 480 {
		t.Fatalf("queue=%+v", observation.Queues[0])
	}

	var output bytes.Buffer
	if err = provider.WritePrometheus(t.Context(), &output); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	for _, fragment := range []string{
		`domainry_owner_signal_availability{owner="agent",kind="capacity",key="workspace_queue",availability="available"} 1`,
		`domainry_owner_capacity_current{owner="agent",key="workspace_queue",unit="runs"} 7`,
		`domainry_owner_queue_depth{owner="agent",key="task"} 7`,
		`domainry_agent_task_waiting{reason="needs_reconciliation"} 1`,
		`domainry_owner_slo_bad{owner="agent",key="task_completion"} 1`,
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("metrics missing %q:\n%s", fragment, text)
		}
	}
	for _, forbidden := range []string{"workspace-secret", "user-secret", "prompt", "tool_arguments"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("metrics leaked %q", forbidden)
		}
	}
}

func TestAgentProviderKeepsUnavailableBudgetUnknown(t *testing.T) {
	now := time.Now().UTC()
	provider, err := NewProvider(Sources{
		Persistence: persistenceStub{snapshot: monitoringmodel.PersistenceSnapshot{
			ObservedAt: now, Window: monitoringmodel.CompletionWindow, WaitingByReason: map[string]int{},
			CapacityConfigured: true, WorkspaceQueueLimit: 10, WorkspaceRunningLimit: 2,
			ModelBudgetKnown: false,
		}},
		Static: monitoringmodel.RuntimeSnapshot{WorkerSlots: 2, WorkerRunning: true, ModelConfigured: true, ModelReady: true},
	}, "saas")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = func() time.Time { return now }
	observation, err := provider.Observe(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, capacity := range observation.Capacities {
		if capacity.Key == capacityModelBudget {
			if capacity.Meta.Availability != monitoringcontract.AvailabilityUnknown || capacity.Current != nil || capacity.ConfiguredLimit != nil {
				t.Fatalf("unknown model budget masqueraded as zero: %+v", capacity)
			}
			return
		}
	}
	t.Fatal("model budget capacity missing")
}

func TestAgentProviderRejectsMissingPersistence(t *testing.T) {
	if _, err := NewProvider(Sources{}, "module"); err == nil {
		t.Fatal("missing persistence source accepted")
	}
}

func TestAgentProviderRoutesAuthorizedTraceDetailToOwnerSource(t *testing.T) {
	request := monitoringcontract.TraceDetailRequest{
		ContractVersion: monitoringcontract.TraceDetailContractVersion, Owner: "agent", OwnerExecutionID: "run-1",
		SpanKind: "agent", OperationKey: "agent.task.run",
	}
	content := []byte(`{"status":"succeeded"}`)
	digest := sha256.Sum256(content)
	source := &traceDetailPersistenceStub{detail: monitoringcontract.TraceDetail{
		ContractVersion: monitoringcontract.TraceDetailContractVersion, Owner: request.Owner, OwnerExecutionID: request.OwnerExecutionID,
		SpanKind: request.SpanKind, Title: "Agent task", Redacted: true, RetrievedAt: time.Now().UTC(),
		Sections: []monitoringcontract.TraceDetailSection{{Key: "run", Label: "Run", MediaType: monitoringcontract.TraceDetailMediaTypeJSON, Content: content, PayloadSHA256: hex.EncodeToString(digest[:]), OriginalBytes: int64(len(content))}},
	}}
	provider, err := NewProvider(Sources{Persistence: source}, "module")
	if err != nil {
		t.Fatal(err)
	}
	principal := monitoringcontract.TraceDetailPrincipal{WorkspaceID: "workspace", SubjectID: "operator", RequestID: strings.Repeat("a", 32)}
	detail, err := provider.ResolveTraceDetail(t.Context(), request, principal)
	if err != nil || detail.Title != "Agent task" || source.request != request || source.principal != principal {
		t.Fatalf("detail=%+v source=%+v err=%v", detail, source, err)
	}
}

func TestAgentProviderVerifiesCurrentTaskAndQueueMembership(t *testing.T) {
	now := time.Date(2026, time.November, 30, 13, 0, 0, 0, time.UTC)
	state := &controlStateStub{found: true, run: agentmodel.AgentTaskRun{ID: "task-1", WorkspaceID: "workspace", Status: agentmodel.AgentTaskRunRetryScheduled, Revision: 4}}
	provider, err := NewProvider(Sources{Persistence: persistenceStub{}, Control: state}, "module")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = func() time.Time { return now }
	principal := monitoringcontract.ControlPrincipal{WorkspaceID: "workspace", SubjectID: "operator", AuthorizationRevision: "revision-1", RequestID: "request-1"}
	ctx := identitysdk.WithRequestIdentity(t.Context(), identitysdk.RequestIdentity{Principal: identitysdk.Principal{Known: true, WorkspaceID: principal.WorkspaceID, UserID: principal.SubjectID, AuthorizationRevision: principal.AuthorizationRevision}})
	request := monitoringcontract.ControlRequest{ContractVersion: monitoringcontract.ControlContractVersion, Owner: ownerAgent, Control: "agent.retry", ResourceType: "agent_task", ResourceID: "task-1", Reason: "Recover failed task"}
	receipt := monitoringcontract.ControlReceipt{ContractVersion: monitoringcontract.ControlContractVersion, Owner: request.Owner, Control: request.Control, ResourceType: request.ResourceType, ResourceID: request.ResourceID, OperationID: "operation-1", Outcome: "succeeded", ResourceState: "retry_scheduled", ExecutedAt: now.Add(-time.Second)}
	verification, err := provider.VerifyControl(ctx, request, principal, "control-1", receipt)
	if err != nil || verification.Status != monitoringcontract.ControlVerificationPending || verification.QueueState != monitoringcontract.ControlQueuePending || verification.ResourceState != "retry_scheduled" {
		t.Fatalf("pending verification=%+v err=%v", verification, err)
	}
	state.run.Status, state.run.Revision = agentmodel.AgentTaskRunSucceeded, 5
	verification, err = provider.VerifyControl(ctx, request, principal, "control-1", receipt)
	if err != nil || verification.Status != monitoringcontract.ControlVerificationVerified || verification.QueueState != monitoringcontract.ControlQueueConverged || verification.Revision == nil || *verification.Revision != 5 {
		t.Fatalf("verified=%+v err=%v", verification, err)
	}
}

func TestAgentProviderOmitsControlWhenNoExecutorStateIsBound(t *testing.T) {
	provider, err := NewProvider(Sources{Persistence: persistenceStub{}}, "saas")
	if err != nil {
		t.Fatal(err)
	}
	observation, err := provider.Observe(t.Context())
	if err != nil || len(observation.Controls) != 0 || len(observation.Descriptor.ControlKeys) != 0 {
		t.Fatalf("observation=%+v err=%v", observation, err)
	}
}
