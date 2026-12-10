// Package monitoringmodel contains the low-cardinality operational facts
// shared by Agent's source owners and its Monitoring Provider. It deliberately
// contains no identifiers, payloads, prompts, tool arguments or error text.
package monitoringmodel

import "time"

const CompletionWindow = 5 * time.Minute
const EffectHandlerCardinalityLimit = 256

type PersistenceSnapshot struct {
	ObservedAt time.Time
	Window     time.Duration

	QueueDepth        int
	OldestQueuedAge   time.Duration
	ArrivalRate       float64
	CompletionRate    float64
	WaitingByReason   map[string]int
	LiveRunning       int
	PeakTenantQueue   int
	PeakTenantRunning int

	TenantQueueLimit   int
	TenantRunningLimit int
	CapacityConfigured bool

	ModelBudgetConfigured bool
	ModelBudgetKnown      bool
	ModelBudgetCurrent    float64
	ModelBudgetLimit      float64
	ToolBudgetConfigured  bool
	ToolBudgetKnown       bool
	ToolBudgetCurrent     float64
	ToolBudgetLimit       float64

	CompletionTotal       int
	CompletionGood        int
	CompletionBad         int
	RunLatency            LatencySLI
	ReadyQueueClaim       ReadyQueueClaimSLI
	LeaseRecovery         LeaseRecoverySLI
	ProjectionDrift       ProjectionDriftSLI
	ReconciliationBacklog ReconciliationBacklogSLI

	Effect     EffectSLI
	Model      EffectKindSLI
	Tool       EffectKindSLI
	Provider   []ProviderSLI
	Cache      ProviderCacheSLI
	Memory     MemorySLI
	Compaction CompactionSLI
	Release    ReleaseQualitySLI
	Tenant     TenantSLI

	ActiveHarnessRuns  int
	ReadyRuns          int
	StaleLeases        int
	RetryScheduledRuns int
	UnsettledEffects   int
	Database           DatabaseSLI
}

// ProjectionDriftSLI audits identity and hot Kernel/Run projections without
// reading payload_json or kernel_state_json. Runs is the unique union, so one
// row that violates several invariants is counted once there.
type ProjectionDriftSLI struct {
	Runs        int
	Identity    int
	Lease       int
	KernelState int
}

// ReconciliationBacklogSLI keeps intentionally separate physical work queues;
// a single incident can own both a waiting Run and an uncertain Effect.
type ReconciliationBacklogSLI struct {
	KernelRuns     int
	TaskDeliveries int
	Effects        int
}

// LeaseRecoverySLI exposes fixed Run-mode process-lifetime counters and a
// bounded recent window of time from an expired lease to a successful takeover.
type LeaseRecoverySLI struct {
	Aggregate    LeaseModeSLI
	Task         LeaseModeSLI
	Conversation LeaseModeSLI
	Interactive  LeaseModeSLI
}

type LeaseModeSLI struct {
	Heartbeats      uint64
	HeartbeatErrors uint64
	LeaseLost       uint64
	Takeovers       uint64
	Recovery        LatencySLI
}

// ReadyQueueClaimSLI is a bounded, process-local window of complete production
// Claim calls. Aggregate and the three Run modes are fixed-cardinality views.
type ReadyQueueClaimSLI struct {
	Aggregate    LatencySLI
	Task         LatencySLI
	Conversation LatencySLI
	Interactive  LatencySLI
}

// DatabaseSLI exposes only database-wide aggregate resource pressure. Pool
// wait counters are cumulative for the lifetime of the process-local sql.DB.
type DatabaseSLI struct {
	PoolKnown        bool
	PoolMaxOpen      int
	PoolOpen         int
	PoolInUse        int
	PoolIdle         int
	PoolWaitCount    int64
	PoolWaitDuration time.Duration
	LockKnown        bool
	LockWaiters      int
	LongestLockWait  time.Duration
}

type LatencySLI struct {
	Samples         int
	P50Milliseconds float64
	P95Milliseconds float64
	P99Milliseconds float64
}

type EffectSLI struct {
	Total, Good, Bad                                 int
	UncertainBacklog, DuplicateWrites                int
	Retries                                          int
	InputTokens, OutputTokens, CostMicros, CostUnits int64
	QueueWait, Execution, Reconciliation, Settlement LatencySLI
}

// EffectKindSLI is the bounded production roll-up for one fixed Harness Effect
// kind. It contains operational facts only; model answer quality and tool
// business correctness require separate evaluators.
type EffectKindSLI struct {
	Total, Good, Bad                      int
	InputTokens, OutputTokens, CostMicros int64
	CostUnits                             int64
	Execution                             LatencySLI
}

type ProviderSLI struct {
	Kind             string
	Key              string
	Total, Good, Bad int
	InputTokens      int64
	OutputTokens     int64
	CostMicros       int64
	CostUnits        int64
	Execution        LatencySLI
}

// ProviderCacheSLI keeps request-level hits separate from token-level reuse.
// SavingsKnown is true only when every eligible request carries the exact
// frozen cache-aware tariff used to derive the physical cost projections.
type ProviderCacheSLI struct {
	EligibleRequests, HitRequests, PricedRequests int
	SavingsKnown                                  bool
	Currency                                      string
	InputTokens, ReadTokens, WriteTokens          int64
	CostMicros                                    int64
	UncachedInputCostMicros                       int64
	ActualInputCostMicros                         int64
	CacheWriteCostMicros                          int64
	NetSavingsMicros                              int64
}

// MemorySLI describes production retrieval/use facts only. NonEmpty is not a
// semantic-quality hit; Recall@K/MRR/NDCG remain release-evaluation metrics.
type MemorySLI struct {
	Queries, NonEmpty, Degraded   int
	CandidateCount, SelectedCount int64
	SelectedBytes                 int64
	SelectedTokenEligible         int
	SelectedTokenKnown            int
	SelectedTokens                int64
	AdoptionEligible              int
	AdoptionKnown                 int
	AdoptedQueries                int
	AdoptionSelectedItems         int64
	AdoptedItems                  int64
	Retrieval                     LatencySLI
}

// CompactionSLI contains only production execution facts. Semantic quality
// failures require a verifier/gold label and belong to release evidence, not a
// runtime metric inferred from compression size.
type CompactionSLI struct {
	Total, HistorySummaries, HistoryRebuilds, ExecutionContexts int
	ToolResultEvents, IntervalEvents                            int
	Messages, Results, Intervals                                int64
	BeforeBytes, AfterBytes                                     int64
}

// ReleaseQualitySLI is the low-cardinality projection of the active Release's
// immutable Continuous Gate attestation. Known and Passed are separate so a
// missing verifier cannot be reported as a numeric failure or a false zero.
type ReleaseQualitySLI struct {
	Active, Known                                       bool
	ModelFamilies                                       int
	ProviderCachePassed, MemoryPassed, CompactionPassed bool
	OverallPassed                                       bool
}

// TenantSLI deliberately contains no tenant identifier. It summarizes
// the tenant dimension without creating an unbounded or tenant-identifying
// metrics label.
type TenantSLI struct {
	Observed, PeakQueue, PeakRunning int
}

// WorkerLaneSnapshot contains only process-local bounded counters. Lane is a
// fixed topology dimension; it never carries a tenant, Run, user, or source
// identity into monitoring labels.
type WorkerLaneSnapshot struct {
	Capacity int
	Active   int
	Queued   int
}

type RuntimeSnapshot struct {
	WorkerSlots                          int
	WorkerRunning                        bool
	ModelConfigured                      bool
	ModelReady                           bool
	ToolsConfigured                      bool
	ToolsReady                           bool
	Draining                             bool
	ActiveExecution                      int
	GeneralLane, InteractiveLane         WorkerLaneSnapshot
	DrainTimeouts, HarnessCommitFailures uint64
}

func MergeRuntime(snapshots ...RuntimeSnapshot) RuntimeSnapshot {
	var out RuntimeSnapshot
	for _, snapshot := range snapshots {
		out.WorkerSlots += snapshot.WorkerSlots
		out.WorkerRunning = out.WorkerRunning || snapshot.WorkerRunning
		out.ModelConfigured = out.ModelConfigured || snapshot.ModelConfigured
		out.ModelReady = out.ModelReady || snapshot.ModelReady
		out.ToolsConfigured = out.ToolsConfigured || snapshot.ToolsConfigured
		out.ToolsReady = out.ToolsReady || snapshot.ToolsReady
		out.Draining = out.Draining || snapshot.Draining
		out.ActiveExecution += snapshot.ActiveExecution
		out.GeneralLane.Capacity += snapshot.GeneralLane.Capacity
		out.GeneralLane.Active += snapshot.GeneralLane.Active
		out.GeneralLane.Queued += snapshot.GeneralLane.Queued
		out.InteractiveLane.Capacity += snapshot.InteractiveLane.Capacity
		out.InteractiveLane.Active += snapshot.InteractiveLane.Active
		out.InteractiveLane.Queued += snapshot.InteractiveLane.Queued
		out.DrainTimeouts += snapshot.DrainTimeouts
		out.HarnessCommitFailures += snapshot.HarnessCommitFailures
	}
	return out
}
