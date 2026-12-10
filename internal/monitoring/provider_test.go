package monitoring

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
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
		LiveRunning:     3, PeakTenantQueue: 7, PeakTenantRunning: 3,
		TenantQueueLimit: 10, TenantRunningLimit: 4, CapacityConfigured: true,
		ModelBudgetConfigured: true, ModelBudgetKnown: true, ModelBudgetCurrent: .82, ModelBudgetLimit: 1,
		ToolBudgetConfigured: true, ToolBudgetKnown: true, ToolBudgetCurrent: .95, ToolBudgetLimit: 1,
		CompletionTotal: 10, CompletionGood: 9, CompletionBad: 1,
		RunLatency: monitoringmodel.LatencySLI{Samples: 10, P50Milliseconds: 700, P95Milliseconds: 1200, P99Milliseconds: 1800},
		ReadyQueueClaim: monitoringmodel.ReadyQueueClaimSLI{
			Aggregate:    monitoringmodel.LatencySLI{Samples: 16, P50Milliseconds: 12, P95Milliseconds: 40, P99Milliseconds: 60},
			Task:         monitoringmodel.LatencySLI{Samples: 5, P50Milliseconds: 10, P95Milliseconds: 30, P99Milliseconds: 30},
			Conversation: monitoringmodel.LatencySLI{Samples: 7, P50Milliseconds: 15, P95Milliseconds: 60, P99Milliseconds: 60},
			Interactive:  monitoringmodel.LatencySLI{Samples: 4, P50Milliseconds: 8, P95Milliseconds: 20, P99Milliseconds: 20},
		},
		LeaseRecovery: monitoringmodel.LeaseRecoverySLI{
			Aggregate:    monitoringmodel.LeaseModeSLI{Heartbeats: 20, HeartbeatErrors: 1, LeaseLost: 2, Takeovers: 3, Recovery: monitoringmodel.LatencySLI{Samples: 3, P50Milliseconds: 40, P95Milliseconds: 80, P99Milliseconds: 80}},
			Task:         monitoringmodel.LeaseModeSLI{Heartbeats: 8, LeaseLost: 1, Takeovers: 1, Recovery: monitoringmodel.LatencySLI{Samples: 1, P50Milliseconds: 30, P95Milliseconds: 30, P99Milliseconds: 30}},
			Conversation: monitoringmodel.LeaseModeSLI{Heartbeats: 9, HeartbeatErrors: 1, LeaseLost: 1, Takeovers: 2, Recovery: monitoringmodel.LatencySLI{Samples: 2, P50Milliseconds: 40, P95Milliseconds: 80, P99Milliseconds: 80}},
			Interactive:  monitoringmodel.LeaseModeSLI{Heartbeats: 3},
		},
		ProjectionDrift:       monitoringmodel.ProjectionDriftSLI{Runs: 2, Identity: 1, Lease: 1, KernelState: 1},
		ReconciliationBacklog: monitoringmodel.ReconciliationBacklogSLI{KernelRuns: 3, TaskDeliveries: 2, Effects: 1},
		Effect: monitoringmodel.EffectSLI{
			Total: 12, Good: 10, Bad: 2, UncertainBacklog: 1, DuplicateWrites: 0, Retries: 2,
			InputTokens: 100, OutputTokens: 20, CostMicros: 42,
			QueueWait:      monitoringmodel.LatencySLI{Samples: 12, P50Milliseconds: 6, P95Milliseconds: 12, P99Milliseconds: 20},
			Execution:      monitoringmodel.LatencySLI{Samples: 12, P50Milliseconds: 150, P95Milliseconds: 300, P99Milliseconds: 800},
			Reconciliation: monitoringmodel.LatencySLI{Samples: 1, P50Milliseconds: 500, P95Milliseconds: 500, P99Milliseconds: 500},
			Settlement:     monitoringmodel.LatencySLI{Samples: 12, P50Milliseconds: 180, P95Milliseconds: 350, P99Milliseconds: 900},
		},
		Model:    monitoringmodel.EffectKindSLI{Total: 8, Good: 7, Bad: 1, InputTokens: 100, OutputTokens: 20, CostMicros: 42, Execution: monitoringmodel.LatencySLI{Samples: 8, P50Milliseconds: 150, P95Milliseconds: 300, P99Milliseconds: 800}},
		Tool:     monitoringmodel.EffectKindSLI{Total: 4, Good: 3, Bad: 1, CostUnits: 9, Execution: monitoringmodel.LatencySLI{Samples: 4, P50Milliseconds: 30, P95Milliseconds: 60, P99Milliseconds: 60}},
		Provider: []monitoringmodel.ProviderSLI{{Kind: "model", Key: "tenant-secret", Total: 12, Good: 10, Bad: 2, InputTokens: 100, OutputTokens: 20, CostMicros: 42, Execution: monitoringmodel.LatencySLI{Samples: 12, P50Milliseconds: 150, P95Milliseconds: 300, P99Milliseconds: 800}}},
		Cache:    monitoringmodel.ProviderCacheSLI{EligibleRequests: 4, HitRequests: 3, PricedRequests: 4, SavingsKnown: true, Currency: "USD", InputTokens: 100, ReadTokens: 60, WriteTokens: 20, CostMicros: 42, UncachedInputCostMicros: 100, ActualInputCostMicros: 55, CacheWriteCostMicros: 10, NetSavingsMicros: 35},
		Memory: monitoringmodel.MemorySLI{
			Queries: 4, NonEmpty: 3, Degraded: 1, CandidateCount: 10, SelectedCount: 5, SelectedBytes: 512,
			SelectedTokenEligible: 4, SelectedTokenKnown: 3, SelectedTokens: 90,
			AdoptionEligible: 4, AdoptionKnown: 2, AdoptedQueries: 1, AdoptionSelectedItems: 4, AdoptedItems: 2,
			Retrieval: monitoringmodel.LatencySLI{Samples: 4, P50Milliseconds: 8, P95Milliseconds: 15, P99Milliseconds: 25},
		},
		Compaction:        monitoringmodel.CompactionSLI{Total: 2, HistorySummaries: 1, ExecutionContexts: 1, ToolResultEvents: 1, BeforeBytes: 1000, AfterBytes: 400},
		Release:           monitoringmodel.ReleaseQualitySLI{Active: true, Known: true, ModelFamilies: 2, ProviderCachePassed: true, MemoryPassed: true, CompactionPassed: true, OverallPassed: true},
		Tenant:            monitoringmodel.TenantSLI{Observed: 2, PeakQueue: 7, PeakRunning: 3},
		ActiveHarnessRuns: 3, ReadyRuns: 4, StaleLeases: 1, RetryScheduledRuns: 2, UnsettledEffects: 2,
		Database: monitoringmodel.DatabaseSLI{
			PoolKnown: true, PoolMaxOpen: 8, PoolOpen: 8, PoolInUse: 6, PoolIdle: 2,
			PoolWaitCount: 11, PoolWaitDuration: 1250 * time.Millisecond,
			LockKnown: true, LockWaiters: 3, LongestLockWait: 240 * time.Millisecond,
		},
	}
	runtime := runtimeStub{snapshot: monitoringmodel.RuntimeSnapshot{
		WorkerSlots: 4, WorkerRunning: true, ModelConfigured: true, ModelReady: true, ToolsConfigured: true, ToolsReady: true,
		Draining: true, ActiveExecution: 2, DrainTimeouts: 1,
		GeneralLane:     monitoringmodel.WorkerLaneSnapshot{Capacity: 3, Active: 2, Queued: 5},
		InteractiveLane: monitoringmodel.WorkerLaneSnapshot{Capacity: 1, Active: 1, Queued: 2},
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
	if observation.Status != monitoringcontract.OwnerStatusDegraded || len(observation.Capacities) != 5 || len(observation.Queues) != 1 || len(observation.Dependencies) != 2 || len(observation.SLOInputs) != 1 || len(observation.Controls) != 1 || observation.Controls[0].Permission != "agent.tasks.retry" {
		t.Fatalf("unexpected observation=%+v", observation)
	}
	capacities := map[string]monitoringcontract.CapacityObservation{}
	for _, capacity := range observation.Capacities {
		capacities[capacity.Key] = capacity
	}
	if value := capacities[capacityTenantQueue]; value.Current == nil || *value.Current != 7 || value.ConfiguredLimit == nil || *value.ConfiguredLimit != 10 || value.Headroom == nil || *value.Headroom != 3 || value.State != monitoringcontract.CapacityStateWarning {
		t.Fatalf("tenant queue capacity=%+v", value)
	}
	if value := capacities[capacityWorkerSlots]; value.Current == nil || *value.Current != 3 || value.ConfiguredLimit == nil || *value.ConfiguredLimit != 4 {
		t.Fatalf("worker capacity=%+v", value)
	}
	if value := capacities[capacityToolBudget]; value.Current == nil || *value.Current != .95 || value.ConfiguredLimit == nil || *value.ConfiguredLimit != 1 || value.State != monitoringcontract.CapacityStateCritical {
		t.Fatalf("tool budget capacity=%+v", value)
	}
	if observation.Queues[0].State != monitoringcontract.QueueStateNotConverging || observation.Queues[0].Depth == nil || *observation.Queues[0].Depth != 7 || observation.Queues[0].OldestAgeSeconds == nil || *observation.Queues[0].OldestAgeSeconds != 480 {
		t.Fatalf("queue=%+v", observation.Queues[0])
	}

	var output bytes.Buffer
	if err = provider.WritePrometheus(t.Context(), &output); err != nil {
		t.Fatal(err)
	}
	text := output.String()
	handlerReference := monitoringmodel.ContentReference("handler", "tenant-secret")
	for _, fragment := range []string{
		`domainry_owner_signal_availability{owner="agent",kind="capacity",key="tenant_queue",availability="available"} 1`,
		`domainry_owner_capacity_current{owner="agent",key="tenant_queue",unit="runs"} 7`,
		`domainry_owner_queue_depth{owner="agent",key="task"} 7`,
		`domainry_agent_task_waiting{reason="needs_reconciliation"} 1`,
		`domainry_agent_worker_lane{lane="general",metric="capacity"} 3`,
		`domainry_agent_worker_lane{lane="general",metric="active"} 2`,
		`domainry_agent_worker_lane{lane="general",metric="queued"} 5`,
		`domainry_agent_worker_lane{lane="general",metric="saturation"} 0.6666666666666666`,
		`domainry_agent_worker_lane{lane="interactive",metric="capacity"} 1`,
		`domainry_agent_worker_lane{lane="interactive",metric="saturation"} 1`,
		`domainry_agent_database{metric="pool_wait_total"} 11`,
		`domainry_agent_database{metric="pool_wait_ms_total"} 1250`,
		`domainry_agent_database{metric="lock_waiters"} 3`,
		`domainry_agent_database{metric="longest_lock_wait_ms"} 240`,
		`domainry_agent_ready_queue_claim{kind="all",metric="samples",quantile=""} 16`,
		`domainry_agent_ready_queue_claim{kind="all",metric="call_latency_ms",quantile="0.95"} 40`,
		`domainry_agent_ready_queue_claim{kind="task",metric="call_latency_ms",quantile="0.5"} 10`,
		`domainry_agent_ready_queue_claim{kind="conversation",metric="call_latency_ms",quantile="0.99"} 60`,
		`domainry_agent_ready_queue_claim{kind="interactive",metric="call_latency_ms",quantile="0.95"} 20`,
		`domainry_agent_lease{kind="all",metric="heartbeat_total",quantile=""} 20`,
		`domainry_agent_lease{kind="all",metric="lost_rate",quantile=""} 0.1`,
		`domainry_agent_lease{kind="all",metric="takeover_total",quantile=""} 3`,
		`domainry_agent_lease{kind="conversation",metric="heartbeat_error_total",quantile=""} 1`,
		`domainry_agent_lease{kind="conversation",metric="recovery_latency_ms",quantile="0.99"} 80`,
		`domainry_agent_projection_drift{kind="run"} 2`,
		`domainry_agent_projection_drift{kind="kernel_state"} 1`,
		`domainry_agent_reconciliation_backlog{kind="kernel_run"} 3`,
		`domainry_agent_reconciliation_backlog{kind="task_delivery"} 2`,
		`domainry_agent_reconciliation_backlog{kind="effect"} 1`,
		`domainry_owner_slo_bad{owner="agent",key="task_completion"} 1`,
		`domainry_agent_harness_sli{dimension="effect",metric="uncertain_backlog",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="effect",metric="execution_ms",quantile="0.99"} 800`,
		`domainry_owner_capacity_state{owner="agent",key="tool_budget",state="critical"} 1`,
		`domainry_agent_harness_sli{dimension="model",metric="execution_ms",quantile="0.5"} 150`,
		`domainry_agent_harness_sli{dimension="model",metric="error_rate",quantile=""} 0.125`,
		`domainry_agent_harness_sli{dimension="tool",metric="cost_units",quantile=""} 9`,
		`domainry_agent_harness_sli{dimension="tool",metric="error_rate",quantile=""} 0.25`,
		`domainry_agent_harness_sli{dimension="provider",kind="model",provider="` + handlerReference + `",metric="cost_micros",quantile=""} 42`,
		`domainry_agent_harness_sli{dimension="provider_cache",metric="request_hit_rate",quantile=""} 0.75`,
		`domainry_agent_harness_sli{dimension="provider_cache",metric="cached_input_token_ratio",quantile=""} 0.6`,
		`domainry_agent_harness_sli{dimension="provider_cache",metric="savings_known",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="provider_cache",metric="net_savings_micros",quantile=""} 35`,
		`domainry_agent_harness_sli{dimension="provider_cache",metric="net_savings_ratio",quantile=""} 0.35`,
		`domainry_agent_harness_sli{dimension="provider_cache",metric="release_gate_passed",quantile=""} 1`,
		`domainry_agent_provider_cache_price_info{currency="USD"} 1`,
		`domainry_agent_harness_sli{dimension="memory",metric="non_empty_rate",quantile=""} 0.75`,
		`domainry_agent_harness_sli{dimension="memory",metric="selected_token_coverage",quantile=""} 0.75`,
		`domainry_agent_harness_sli{dimension="memory",metric="average_selected_tokens",quantile=""} 30`,
		`domainry_agent_harness_sli{dimension="memory",metric="adoption_coverage",quantile=""} 0.5`,
		`domainry_agent_harness_sli{dimension="memory",metric="query_adoption_rate",quantile=""} 0.5`,
		`domainry_agent_harness_sli{dimension="memory",metric="selected_item_adoption_rate",quantile=""} 0.5`,
		`domainry_agent_harness_sli{dimension="memory",metric="degraded_rate",quantile=""} 0.25`,
		`domainry_agent_harness_sli{dimension="memory",metric="average_candidate_count",quantile=""} 2.5`,
		`domainry_agent_harness_sli{dimension="memory",metric="average_selected_count",quantile=""} 1.25`,
		`domainry_agent_harness_sli{dimension="memory",metric="average_selected_bytes",quantile=""} 128`,
		`domainry_agent_harness_sli{dimension="memory",metric="retrieval_ms",quantile="0.5"} 8`,
		`domainry_agent_harness_sli{dimension="memory",metric="retrieval_ms",quantile="0.99"} 25`,
		`domainry_agent_harness_sli{dimension="memory",metric="release_gate_passed",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="compaction",metric="byte_compression_factor",quantile=""} 2.5`,
		`domainry_agent_harness_sli{dimension="compaction",metric="byte_saved_ratio",quantile=""} 0.6`,
		`domainry_agent_harness_sli{dimension="compaction",metric="release_gate_passed",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="release_quality",metric="known",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="release_quality",metric="model_families",quantile=""} 2`,
		`domainry_agent_harness_sli{dimension="release_quality",metric="overall_passed",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="tenant",metric="observed",quantile=""} 2`,
		`domainry_agent_harness_sli{dimension="scheduler",metric="active_runs",quantile=""} 3`,
		`domainry_agent_harness_sli{dimension="scheduler",metric="ready_runs",quantile=""} 4`,
		`domainry_agent_harness_sli{dimension="scheduler",metric="stale_leases",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="scheduler",metric="retry_scheduled",quantile=""} 2`,
		`domainry_agent_harness_sli{dimension="drain",metric="remaining_runs",quantile=""} 3`,
		`domainry_agent_harness_sli{dimension="drain",metric="unsettled_effects",quantile=""} 2`,
		`domainry_agent_harness_sli{dimension="drain",metric="active_execution",quantile=""} 2`,
		`domainry_agent_harness_sli{dimension="drain",metric="timeouts",quantile=""} 1`,
		`domainry_agent_harness_sli{dimension="drain",metric="harness_commit_failures_total",quantile=""} 0`,
		`domainry_agent_harness_sli{dimension="drain",metric="draining",quantile=""} 1`,
	} {
		if !strings.Contains(text, fragment) {
			t.Fatalf("metrics missing %q:\n%s", fragment, text)
		}
	}
	for _, forbidden := range []string{"tenant-secret", "user-secret", "prompt", "tool_arguments"} {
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
			CapacityConfigured: true, TenantQueueLimit: 10, TenantRunningLimit: 2,
			ModelBudgetConfigured: true, ModelBudgetKnown: false,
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

func TestAgentProviderRejectsHighCardinalityAndInvalidEffectLabels(t *testing.T) {
	now := time.Now().UTC()
	base := monitoringmodel.PersistenceSnapshot{ObservedAt: now, Window: monitoringmodel.CompletionWindow, WaitingByReason: map[string]int{}}
	providers := make([]monitoringmodel.ProviderSLI, monitoringmodel.EffectHandlerCardinalityLimit+1)
	for index := range providers {
		providers[index] = monitoringmodel.ProviderSLI{Kind: "tool", Key: fmt.Sprintf("tool-%03d", index)}
	}
	for _, fixture := range []struct {
		name      string
		providers []monitoringmodel.ProviderSLI
		code      string
	}{
		{name: "cardinality", providers: providers, code: "cardinality exceeds export bound"},
		{name: "invalid kind", providers: []monitoringmodel.ProviderSLI{{Kind: "tenant-secret", Key: "tool"}}, code: "Effect kind"},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			snapshot := base
			snapshot.Provider = fixture.providers
			provider, err := NewProvider(Sources{Persistence: persistenceStub{snapshot: snapshot}}, "module")
			if err != nil {
				t.Fatal(err)
			}
			provider.now = func() time.Time { return now }
			var output bytes.Buffer
			if err = provider.WritePrometheus(t.Context(), &output); err == nil || !strings.Contains(err.Error(), fixture.code) {
				t.Fatalf("unsafe Effect label set was accepted: %v", err)
			}
			if strings.Contains(output.String(), "tenant-secret") {
				t.Fatalf("unsafe Effect label leaked before validation: %s", output.String())
			}
		})
	}
}

func TestAgentProviderFaultSignalsTriggerAndRecover(t *testing.T) {
	now := time.Now().UTC()
	baseline := monitoringmodel.PersistenceSnapshot{
		ObservedAt: now, Window: monitoringmodel.CompletionWindow, WaitingByReason: map[string]int{},
		CapacityConfigured: true, TenantQueueLimit: 10, TenantRunningLimit: 4,
		ModelBudgetConfigured: true, ModelBudgetKnown: true, ModelBudgetCurrent: .1, ModelBudgetLimit: 1,
		ToolBudgetConfigured: true, ToolBudgetKnown: true, ToolBudgetCurrent: .1, ToolBudgetLimit: 1,
		CompletionTotal: 100, CompletionGood: 100,
	}
	baselineRuntime := monitoringmodel.RuntimeSnapshot{
		WorkerSlots: 4, WorkerRunning: true, ModelConfigured: true, ModelReady: true, ToolsConfigured: true, ToolsReady: true,
	}
	persistence := &persistenceStub{snapshot: baseline}
	runtime := &runtimeStub{snapshot: baselineRuntime}
	provider, err := NewProvider(Sources{Persistence: persistence, Task: runtime}, "module")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = func() time.Time { return now }
	fixtures := []struct {
		name     string
		expected monitoringcontract.OwnerStatus
		inject   func(*monitoringmodel.PersistenceSnapshot, *monitoringmodel.RuntimeSnapshot)
	}{
		{name: "model dependency", expected: monitoringcontract.OwnerStatusUnavailable, inject: func(_ *monitoringmodel.PersistenceSnapshot, runtime *monitoringmodel.RuntimeSnapshot) {
			runtime.ModelReady = false
		}},
		{name: "queue convergence", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.QueueDepth, snapshot.OldestQueuedAge, snapshot.ArrivalRate, snapshot.CompletionRate = 1, 6*time.Minute, .2, .1
		}},
		{name: "model budget", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.ModelBudgetCurrent = .8
		}},
		{name: "tool budget", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.ToolBudgetCurrent = .95
		}},
		{name: "stale lease", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.StaleLeases = 1
		}},
		{name: "uncertain Effect", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.Effect.UncertainBacklog = 1
		}},
		{name: "duplicate write", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.Effect.DuplicateWrites = 1
		}},
		{name: "drain timeout", expected: monitoringcontract.OwnerStatusDegraded, inject: func(_ *monitoringmodel.PersistenceSnapshot, runtime *monitoringmodel.RuntimeSnapshot) {
			runtime.DrainTimeouts = 1
		}},
		{name: "model errors", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.Model = monitoringmodel.EffectKindSLI{Total: 100, Good: 98, Bad: 2}
		}},
		{name: "tool errors", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.Tool = monitoringmodel.EffectKindSLI{Total: 100, Good: 98, Bad: 2}
		}},
		{name: "completion SLO", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.CompletionGood, snapshot.CompletionBad = 98, 2
		}},
		{name: "release quality unknown", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.Release = monitoringmodel.ReleaseQualitySLI{Active: true}
		}},
		{name: "release compaction quality failed", expected: monitoringcontract.OwnerStatusDegraded, inject: func(snapshot *monitoringmodel.PersistenceSnapshot, _ *monitoringmodel.RuntimeSnapshot) {
			snapshot.Release = monitoringmodel.ReleaseQualitySLI{Active: true, Known: true, ModelFamilies: 2, ProviderCachePassed: true, MemoryPassed: true, OverallPassed: false}
		}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			persistence.snapshot, runtime.snapshot = baseline, baselineRuntime
			fixture.inject(&persistence.snapshot, &runtime.snapshot)
			observation, observeErr := provider.Observe(t.Context())
			if observeErr != nil || observation.Status != fixture.expected {
				t.Fatalf("fault status=%s want=%s err=%v", observation.Status, fixture.expected, observeErr)
			}
			persistence.snapshot, runtime.snapshot = baseline, baselineRuntime
			recovered, recoverErr := provider.Observe(t.Context())
			if recoverErr != nil || recovered.Status != monitoringcontract.OwnerStatusHealthy {
				t.Fatalf("recovered status=%s err=%v", recovered.Status, recoverErr)
			}
		})
	}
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
	principal := monitoringcontract.TraceDetailPrincipal{TenantID: "tenant", SubjectID: "operator", RequestID: strings.Repeat("a", 32)}
	detail, err := provider.ResolveTraceDetail(t.Context(), request, principal)
	if err != nil || detail.Title != "Agent task" || source.request != request || source.principal != principal {
		t.Fatalf("detail=%+v source=%+v err=%v", detail, source, err)
	}
}

func TestAgentProviderVerifiesCurrentTaskAndQueueMembership(t *testing.T) {
	now := time.Date(2026, time.November, 30, 13, 0, 0, 0, time.UTC)
	state := &controlStateStub{found: true, run: agentmodel.AgentTaskRun{ID: "task-1", TenantID: "tenant", Status: agentmodel.AgentTaskRunRetryScheduled, Revision: 4}}
	provider, err := NewProvider(Sources{Persistence: persistenceStub{}, Control: state}, "module")
	if err != nil {
		t.Fatal(err)
	}
	provider.now = func() time.Time { return now }
	principal := monitoringcontract.ControlPrincipal{TenantID: "tenant", SubjectID: "operator", AuthorizationRevision: "revision-1", RequestID: "request-1"}
	ctx := identitysdk.WithRequestIdentity(t.Context(), identitysdk.RequestIdentity{Principal: identitysdk.Principal{Known: true, TenantID: principal.TenantID, UserID: principal.SubjectID, AuthorizationRevision: principal.AuthorizationRevision}})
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
