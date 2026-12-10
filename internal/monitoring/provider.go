package monitoring

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	identitysdk "github.com/domainry/domainry-identity-sdk"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
	monitoringopenmetrics "github.com/domainry/domainry-monitoring-sdk/openmetrics"
)

const (
	ownerAgent = "agent"

	capacityModelBudget   = "agent.model_budget"
	capacityToolBudget    = "agent.tool_budget"
	capacityWorkerSlots   = "agent.worker_slots"
	capacityTenantQueue   = "agent.tenant_queue"
	capacityTenantRunning = "agent.tenant_running"

	queueTask = "agent.task"

	dependencyModel = "agent.model"
	dependencyTools = "agent.tools"

	sloTaskCompletion = "agent.task_completion"
)

type PersistenceSource interface {
	AgentMonitoringSnapshot(context.Context, time.Time) (monitoringmodel.PersistenceSnapshot, error)
}

type RuntimeSource interface {
	AgentRuntimeMonitoringSnapshot() monitoringmodel.RuntimeSnapshot
}

type TraceDetailSource interface {
	AgentTraceDetail(context.Context, monitoringcontract.TraceDetailRequest, monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error)
}

type ControlStateSource interface {
	Get(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error)
}

type Sources struct {
	Persistence  PersistenceSource
	Conversation func() RuntimeSource
	Task         RuntimeSource
	Run          RuntimeSource
	Control      ControlStateSource
	Static       monitoringmodel.RuntimeSnapshot
}

func (sources Sources) runtimeSnapshot() monitoringmodel.RuntimeSnapshot {
	values := []monitoringmodel.RuntimeSnapshot{sources.Static}
	if sources.Conversation != nil {
		if source := sources.Conversation(); source != nil {
			values = append(values, source.AgentRuntimeMonitoringSnapshot())
		}
	}
	if sources.Task != nil {
		values = append(values, sources.Task.AgentRuntimeMonitoringSnapshot())
	}
	if sources.Run != nil {
		values = append(values, sources.Run.AgentRuntimeMonitoringSnapshot())
	}
	return monitoringmodel.MergeRuntime(values...)
}

type Provider struct {
	sources    Sources
	descriptor monitoringcontract.OwnerDescriptor
	now        func() time.Time
}

func NewProvider(sources Sources, topology string) (*Provider, error) {
	if sources.Persistence == nil {
		return nil, errors.New("Agent monitoring persistence source is required")
	}
	topology = strings.TrimSpace(topology)
	controlKeys := []string{}
	if sources.Control != nil {
		controlKeys = []string{"agent.retry"}
	}
	provider := &Provider{
		sources: sources,
		descriptor: monitoringcontract.SealOwnerDescriptor(monitoringcontract.OwnerDescriptor{
			Owner: ownerAgent, Module: "agent", Service: "domainry-agent", Topology: topology, FreshnessSeconds: 60,
			CapacityKeys:   []string{capacityModelBudget, capacityToolBudget, capacityWorkerSlots, capacityTenantQueue, capacityTenantRunning},
			QueueKeys:      []string{queueTask},
			DependencyKeys: []string{dependencyModel, dependencyTools},
			SLOKeys:        []string{sloTaskCompletion},
			ControlKeys:    controlKeys,
		}),
		now: func() time.Time { return time.Now().UTC() },
	}
	if err := provider.descriptor.Validate(); err != nil {
		return nil, err
	}
	return provider, nil
}

func (provider *Provider) Descriptor() monitoringcontract.OwnerDescriptor {
	if provider == nil {
		return monitoringcontract.OwnerDescriptor{}
	}
	return provider.descriptor
}

func (provider *Provider) Observe(ctx context.Context) (monitoringcontract.OwnerObservation, error) {
	observation, _, err := provider.observe(ctx)
	return observation, err
}

func (provider *Provider) ResolveTraceDetail(ctx context.Context, request monitoringcontract.TraceDetailRequest, principal monitoringcontract.TraceDetailPrincipal) (monitoringcontract.TraceDetail, error) {
	if provider == nil || provider.sources.Persistence == nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, nil)
	}
	if err := request.Validate(); err != nil || request.Owner != ownerAgent || !strings.HasPrefix(request.OperationKey, "agent.") {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorInvalid, err)
	}
	if err := principal.Validate(); err != nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorDenied, err)
	}
	source, ok := provider.sources.Persistence.(TraceDetailSource)
	if !ok || source == nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, nil)
	}
	detail, err := source.AgentTraceDetail(ctx, request, principal)
	if err != nil {
		return monitoringcontract.TraceDetail{}, err
	}
	if err := detail.ValidateFor(request); err != nil {
		return monitoringcontract.TraceDetail{}, monitoringcontract.NewTraceDetailError(monitoringcontract.TraceDetailErrorUnavailable, err)
	}
	return detail, nil
}

// VerifyControl reads the current Agent task state without repeating the
// retry mutation. A retry is pending while queued or executing, verified only
// after succeeded, and failed for every other terminal state.
func (provider *Provider) VerifyControl(ctx context.Context, request monitoringcontract.ControlRequest, principal monitoringcontract.ControlPrincipal, idempotencyKey string, receipt monitoringcontract.ControlReceipt) (monitoringcontract.ControlVerification, error) {
	if provider == nil || provider.sources.Control == nil || provider.now == nil {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, nil)
	}
	if err := request.Validate(); err != nil || request.Owner != ownerAgent || request.Control != "agent.retry" || request.ResourceType != "agent_task" || request.ExpectedRevision != nil {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorInvalid, err)
	}
	if err := principal.Validate(); err != nil {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorDenied, err)
	}
	if err := monitoringcontract.ValidateControlIdempotencyKey(idempotencyKey); err != nil {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorInvalid, err)
	}
	if err := receipt.ValidateExecutionFor(request); err != nil {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, err)
	}
	identity, ok := identitysdk.RequestIdentityFromContext(ctx)
	if !ok || !identity.Principal.Known || strings.TrimSpace(identity.Principal.TenantID) != principal.TenantID || strings.TrimSpace(identity.Principal.UserID) != principal.SubjectID ||
		(principal.AuthorizationRevision != "" && strings.TrimSpace(identity.Principal.AuthorizationRevision) != principal.AuthorizationRevision) {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorDenied, nil)
	}
	run, found, err := provider.sources.Control.Get(ctx, principal.TenantID, request.ResourceID)
	if err != nil {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, err)
	}
	if !found || run.TenantID != principal.TenantID || run.ID != request.ResourceID {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorNotFound, nil)
	}
	status, queueState := monitoringcontract.ControlVerificationPending, monitoringcontract.ControlQueueConverged
	switch run.Status {
	case agentmodel.AgentTaskRunPending, agentmodel.AgentTaskRunRetryScheduled:
		queueState = monitoringcontract.ControlQueuePending
	case agentmodel.AgentTaskRunSucceeded:
		status = monitoringcontract.ControlVerificationVerified
	default:
		if run.Status.Terminal() {
			status = monitoringcontract.ControlVerificationFailed
		}
	}
	revision := run.Revision
	verification := monitoringcontract.ControlVerification{
		Status: status, ResourceState: string(run.Status), Revision: &revision,
		QueueKey: queueTask, QueueState: queueState, ObservedAt: provider.now().UTC(),
	}
	if err := verification.Validate(); err != nil {
		return monitoringcontract.ControlVerification{}, monitoringcontract.NewControlError(monitoringcontract.ControlErrorUnavailable, err)
	}
	return verification, nil
}

var _ monitoringmodulehost.ControlVerifier = (*Provider)(nil)

func (provider *Provider) observe(ctx context.Context) (monitoringcontract.OwnerObservation, monitoringmodel.PersistenceSnapshot, error) {
	if provider == nil || provider.sources.Persistence == nil || provider.now == nil {
		return monitoringcontract.OwnerObservation{}, monitoringmodel.PersistenceSnapshot{}, errors.New("Agent monitoring provider is unavailable")
	}
	observedAt := provider.now().UTC()
	persistence, err := provider.sources.Persistence.AgentMonitoringSnapshot(ctx, observedAt)
	if err != nil {
		return monitoringcontract.OwnerObservation{}, monitoringmodel.PersistenceSnapshot{}, err
	}
	runtime := provider.sources.runtimeSnapshot()
	capacities := []monitoringcontract.CapacityObservation{
		modelBudgetCapacity(observedAt, persistence, runtime),
		toolBudgetCapacity(observedAt, persistence),
		workerCapacity(observedAt, persistence, runtime),
		tenantCapacity(capacityTenantQueue, "queue", "agent.tenant_queue", observedAt, persistence.PeakTenantQueue, persistence.TenantQueueLimit, persistence.CapacityConfigured),
		tenantCapacity(capacityTenantRunning, "concurrency", "agent.tenant_running", observedAt, persistence.PeakTenantRunning, persistence.TenantRunningLimit, persistence.CapacityConfigured),
	}
	queue := taskQueue(observedAt, persistence)
	dependencies := []monitoringcontract.DependencyObservation{
		runtimeDependency(dependencyModel, "model", true, observedAt, "agent_execution_model", runtime.ModelConfigured, runtime.ModelReady),
		runtimeDependency(dependencyTools, "tools", false, observedAt, "agent_tool_host", runtime.ToolsConfigured, runtime.ToolsReady),
	}
	slo := monitoringcontract.SLOInput{
		Key: sloTaskCompletion, Owner: ownerAgent,
		Meta:      monitoringcontract.AvailableMeta(observedAt, "agent_run_store", "runs", int64(persistence.Window.Seconds())),
		Objective: monitoringcontract.Number(.99), Total: monitoringcontract.Number(float64(persistence.CompletionTotal)),
		Good: monitoringcontract.Number(float64(persistence.CompletionGood)), Bad: monitoringcontract.Number(float64(persistence.CompletionBad)),
	}
	controls := []monitoringcontract.ControlDescriptor{}
	if provider.sources.Control != nil {
		controls = append(controls, monitoringcontract.ControlDescriptor{Key: "agent.retry", Label: "Retry Agent task", Effect: "write", Risk: "high", Permission: "agent.tasks.retry"})
	}
	observation := monitoringcontract.OwnerObservation{
		Descriptor: provider.descriptor, ObservedAt: observedAt,
		Status:     agentStatus(capacities, queue, dependencies, slo, persistence, runtime),
		Capacities: capacities, Queues: []monitoringcontract.QueueObservation{queue}, Dependencies: dependencies,
		SLOInputs: []monitoringcontract.SLOInput{slo}, Controls: controls,
	}
	return observation.Normalize(), persistence, nil
}

func modelBudgetCapacity(observedAt time.Time, persistence monitoringmodel.PersistenceSnapshot, runtime monitoringmodel.RuntimeSnapshot) monitoringcontract.CapacityObservation {
	if !runtime.ModelConfigured {
		return notConfiguredCapacity(capacityModelBudget, "budget", "ratio", "agent.model_budget")
	}
	if !persistence.ModelBudgetConfigured {
		return notConfiguredCapacity(capacityModelBudget, "budget", "ratio", "agent.model_budget")
	}
	if !persistence.ModelBudgetKnown || persistence.ModelBudgetLimit <= 0 {
		return unknownCapacity(capacityModelBudget, "budget", "ratio", "agent.model_budget", "agent_model_budget_snapshot_incomplete")
	}
	return boundedCapacity(capacityModelBudget, "budget", "agent_work_budget", "ratio", "agent.model_budget", observedAt, persistence.ModelBudgetCurrent, persistence.ModelBudgetLimit, .75, .90)
}

func toolBudgetCapacity(observedAt time.Time, persistence monitoringmodel.PersistenceSnapshot) monitoringcontract.CapacityObservation {
	if !persistence.ToolBudgetConfigured {
		return notConfiguredCapacity(capacityToolBudget, "budget", "ratio", "agent.tool_budget")
	}
	if !persistence.ToolBudgetKnown || persistence.ToolBudgetLimit <= 0 {
		return unknownCapacity(capacityToolBudget, "budget", "ratio", "agent.tool_budget", "agent_tool_budget_snapshot_incomplete")
	}
	return boundedCapacity(capacityToolBudget, "budget", "agent_harness_budget", "ratio", "agent.tool_budget", observedAt, persistence.ToolBudgetCurrent, persistence.ToolBudgetLimit, .75, .90)
}

func workerCapacity(observedAt time.Time, persistence monitoringmodel.PersistenceSnapshot, runtime monitoringmodel.RuntimeSnapshot) monitoringcontract.CapacityObservation {
	if !runtime.ModelConfigured {
		return notConfiguredCapacity(capacityWorkerSlots, "concurrency", "workers", "agent.worker_slots")
	}
	if !runtime.WorkerRunning || runtime.WorkerSlots < 1 {
		return unknownCapacity(capacityWorkerSlots, "concurrency", "workers", "agent.worker_slots", "agent_worker_not_ready")
	}
	return boundedCapacity(capacityWorkerSlots, "concurrency", "agent_workers", "workers", "agent.worker_slots", observedAt, float64(persistence.LiveRunning), float64(runtime.WorkerSlots), .70, .90)
}

func tenantCapacity(key, kind, profile string, observedAt time.Time, current, limit int, configured bool) monitoringcontract.CapacityObservation {
	if !configured {
		return notConfiguredCapacity(key, kind, "runs", profile)
	}
	if current < 0 || limit < 1 {
		return unknownCapacity(key, kind, "runs", profile, "agent_tenant_capacity_invalid")
	}
	return boundedCapacity(key, kind, "agent_capacity_admission", "runs", profile, observedAt, float64(current), float64(limit), .70, .90)
}

func taskQueue(observedAt time.Time, snapshot monitoringmodel.PersistenceSnapshot) monitoringcontract.QueueObservation {
	state := monitoringcontract.QueueStateStable
	if snapshot.QueueDepth > 0 {
		state = monitoringcontract.QueueStateConverging
	}
	if snapshot.ArrivalRate > snapshot.CompletionRate {
		state = monitoringcontract.QueueStateGrowing
	}
	if snapshot.QueueDepth > 0 && snapshot.OldestQueuedAge >= snapshot.Window && snapshot.CompletionRate <= snapshot.ArrivalRate {
		state = monitoringcontract.QueueStateNotConverging
	}
	queue := monitoringcontract.QueueObservation{
		Key: queueTask, Owner: ownerAgent,
		Meta:  monitoringcontract.AvailableMeta(observedAt, "agent_run_store", "runs", int64(snapshot.Window.Seconds())),
		Depth: monitoringcontract.Number(float64(snapshot.QueueDepth)), OldestAgeSeconds: monitoringcontract.Number(snapshot.OldestQueuedAge.Seconds()),
		ArrivalRate: monitoringcontract.Number(snapshot.ArrivalRate), CompletionRate: monitoringcontract.Number(snapshot.CompletionRate),
		CapacityKey: capacityWorkerSlots, State: state,
	}
	if snapshot.QueueDepth > 0 && snapshot.CompletionRate > snapshot.ArrivalRate {
		queue.DrainETASeconds = monitoringcontract.Number(float64(snapshot.QueueDepth) / (snapshot.CompletionRate - snapshot.ArrivalRate))
	}
	return queue
}

func runtimeDependency(key, kind string, required bool, observedAt time.Time, source string, configured, ready bool) monitoringcontract.DependencyObservation {
	if !configured {
		return monitoringcontract.DependencyObservation{
			Key: key, Owner: ownerAgent, Kind: kind, Required: required,
			Meta: monitoringcontract.NotConfiguredMeta(source, "status"), State: monitoringcontract.DependencyNotConfigured,
		}
	}
	state := monitoringcontract.DependencyAvailable
	if !ready {
		state = monitoringcontract.DependencyUnavailable
	}
	return monitoringcontract.DependencyObservation{
		Key: key, Owner: ownerAgent, Kind: kind, Required: required,
		Meta: monitoringcontract.AvailableMeta(observedAt, source, "status", 0), State: state,
	}
}

func boundedCapacity(key, kind, source, unit, profile string, observedAt time.Time, current, limit, warningRatio, criticalRatio float64) monitoringcontract.CapacityObservation {
	if current < 0 || limit <= 0 {
		return unknownCapacity(key, kind, unit, profile, "agent_capacity_contract_invalid")
	}
	state := monitoringcontract.CapacityStateNormal
	ratio := current / limit
	switch {
	case current >= limit:
		state = monitoringcontract.CapacityStateExhausted
	case ratio >= criticalRatio:
		state = monitoringcontract.CapacityStateCritical
	case ratio >= warningRatio:
		state = monitoringcontract.CapacityStateWarning
	}
	return monitoringcontract.CapacityObservation{
		Key: key, Owner: ownerAgent, ResourceKind: kind,
		Meta:    monitoringcontract.AvailableMeta(observedAt, source, unit, 0),
		Current: monitoringcontract.Number(current), ConfiguredLimit: monitoringcontract.Number(limit),
		State: state, ThresholdProfile: profile,
	}.Normalize()
}

func unknownCapacity(key, kind, unit, profile, code string) monitoringcontract.CapacityObservation {
	return monitoringcontract.CapacityObservation{
		Key: key, Owner: ownerAgent, ResourceKind: kind,
		Meta:  monitoringcontract.UnknownMeta("agent_snapshot", unit, code),
		State: monitoringcontract.CapacityStateUnknown, ThresholdProfile: profile,
	}
}

func notConfiguredCapacity(key, kind, unit, profile string) monitoringcontract.CapacityObservation {
	return monitoringcontract.CapacityObservation{
		Key: key, Owner: ownerAgent, ResourceKind: kind,
		Meta:  monitoringcontract.NotConfiguredMeta("agent_snapshot", unit),
		State: monitoringcontract.CapacityStateUnknown, ThresholdProfile: profile,
	}
}

func agentStatus(capacities []monitoringcontract.CapacityObservation, queue monitoringcontract.QueueObservation, dependencies []monitoringcontract.DependencyObservation, slo monitoringcontract.SLOInput, persistence monitoringmodel.PersistenceSnapshot, runtime monitoringmodel.RuntimeSnapshot) monitoringcontract.OwnerStatus {
	status := monitoringcontract.OwnerStatusHealthy
	for _, dependency := range dependencies {
		if dependency.Required && dependency.State == monitoringcontract.DependencyUnavailable {
			return monitoringcontract.OwnerStatusUnavailable
		}
		if dependency.Required && dependency.State != monitoringcontract.DependencyAvailable {
			status = monitoringcontract.OwnerStatusDegraded
		}
	}
	for _, capacity := range capacities {
		if capacity.Meta.Availability == monitoringcontract.AvailabilityUnknown || capacity.State == monitoringcontract.CapacityStateWarning || capacity.State == monitoringcontract.CapacityStateCritical || capacity.State == monitoringcontract.CapacityStateExhausted {
			status = monitoringcontract.OwnerStatusDegraded
		}
	}
	if queue.State == monitoringcontract.QueueStateGrowing || queue.State == monitoringcontract.QueueStateNotConverging {
		status = monitoringcontract.OwnerStatusDegraded
	}
	if slo.Total != nil && slo.Bad != nil && *slo.Total > 0 && *slo.Bad / *slo.Total > .01 {
		status = monitoringcontract.OwnerStatusDegraded
	}
	if persistence.StaleLeases > 0 || persistence.Effect.UncertainBacklog > 0 || persistence.Effect.DuplicateWrites > 0 || runtime.DrainTimeouts > 0 ||
		errorRate(persistence.Model.Bad, persistence.Model.Good+persistence.Model.Bad) > .01 ||
		errorRate(persistence.Tool.Bad, persistence.Tool.Good+persistence.Tool.Bad) > .01 {
		status = monitoringcontract.OwnerStatusDegraded
	}
	if persistence.Release.Active && (!persistence.Release.Known || !persistence.Release.OverallPassed ||
		!persistence.Release.ProviderCachePassed || !persistence.Release.MemoryPassed || !persistence.Release.CompactionPassed) {
		status = monitoringcontract.OwnerStatusDegraded
	}
	return status
}

type providerMetricsHost struct {
	provider monitoringmodulehost.Provider
}

func (host providerMetricsHost) Identity() monitoringcontract.Identity {
	return monitoringcontract.Identity{ServiceName: "domainry-agent", ServiceVersion: "metrics"}
}

func (host providerMetricsHost) Providers() []monitoringmodulehost.Provider {
	return []monitoringmodulehost.Provider{host.provider}
}

// WritePrometheus exports the shared owner contract and then appends the one
// Agent-specific bounded breakdown that is not part of the generic contract.
func (provider *Provider) WritePrometheus(ctx context.Context, writer io.Writer) error {
	if err := monitoringopenmetrics.WriteHost(ctx, writer, "domainry-agent", providerMetricsHost{provider: provider}); err != nil {
		return err
	}
	_, persistence, err := provider.observe(ctx)
	if err != nil {
		return err
	}
	runtime := provider.sources.runtimeSnapshot()
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_task_waiting Current Agent work by bounded waiting reason.\n# TYPE domainry_agent_task_waiting gauge"); err != nil {
		return err
	}
	for _, reason := range []string{"queued", "retry_scheduled", "waiting_approval", "waiting_confirmation", "waiting_user", "needs_reconciliation"} {
		if _, err = fmt.Fprintf(writer, "domainry_agent_task_waiting{reason=%q} %d\n", reason, persistence.WaitingByReason[reason]); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_worker_lane Bounded process-local Worker lane capacity, activity, queue, and saturation.\n# TYPE domainry_agent_worker_lane gauge"); err != nil {
		return err
	}
	for _, lane := range []struct {
		name     string
		snapshot monitoringmodel.WorkerLaneSnapshot
	}{
		{name: "general", snapshot: runtime.GeneralLane},
		{name: "interactive", snapshot: runtime.InteractiveLane},
	} {
		for _, metric := range []struct {
			name  string
			value float64
		}{
			{name: "capacity", value: float64(lane.snapshot.Capacity)},
			{name: "active", value: float64(lane.snapshot.Active)},
			{name: "queued", value: float64(lane.snapshot.Queued)},
			{name: "saturation", value: workerLaneSaturation(lane.snapshot)},
		} {
			if _, err = fmt.Fprintf(writer, "domainry_agent_worker_lane{lane=%q,metric=%q} %g\n", lane.name, metric.name, metric.value); err != nil {
				return err
			}
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_database Identity-free database lock and process-local connection pool pressure.\n# TYPE domainry_agent_database gauge"); err != nil {
		return err
	}
	for _, metric := range []struct {
		name  string
		value float64
	}{
		{name: "pool_known", value: boolMetric(persistence.Database.PoolKnown)},
		{name: "pool_max_open", value: float64(persistence.Database.PoolMaxOpen)},
		{name: "pool_open", value: float64(persistence.Database.PoolOpen)},
		{name: "pool_in_use", value: float64(persistence.Database.PoolInUse)},
		{name: "pool_idle", value: float64(persistence.Database.PoolIdle)},
		{name: "pool_wait_total", value: float64(persistence.Database.PoolWaitCount)},
		{name: "pool_wait_ms_total", value: float64(persistence.Database.PoolWaitDuration) / float64(time.Millisecond)},
		{name: "lock_known", value: boolMetric(persistence.Database.LockKnown)},
		{name: "lock_waiters", value: float64(persistence.Database.LockWaiters)},
		{name: "longest_lock_wait_ms", value: float64(persistence.Database.LongestLockWait) / float64(time.Millisecond)},
	} {
		if _, err = fmt.Fprintf(writer, "domainry_agent_database{metric=%q} %g\n", metric.name, metric.value); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_ready_queue_claim Process-local bounded observations of complete Ready Queue Claim calls.\n# TYPE domainry_agent_ready_queue_claim gauge"); err != nil {
		return err
	}
	for _, claim := range []struct {
		kind string
		sli  monitoringmodel.LatencySLI
	}{
		{kind: "all", sli: persistence.ReadyQueueClaim.Aggregate},
		{kind: "task", sli: persistence.ReadyQueueClaim.Task},
		{kind: "conversation", sli: persistence.ReadyQueueClaim.Conversation},
		{kind: "interactive", sli: persistence.ReadyQueueClaim.Interactive},
	} {
		if _, err = fmt.Fprintf(writer, "domainry_agent_ready_queue_claim{kind=%q,metric=%q,quantile=%q} %g\n", claim.kind, "samples", "", float64(claim.sli.Samples)); err != nil {
			return err
		}
		for _, quantile := range []struct {
			label string
			value float64
		}{
			{label: "0.5", value: claim.sli.P50Milliseconds},
			{label: "0.95", value: claim.sli.P95Milliseconds},
			{label: "0.99", value: claim.sli.P99Milliseconds},
		} {
			if _, err = fmt.Fprintf(writer, "domainry_agent_ready_queue_claim{kind=%q,metric=%q,quantile=%q} %g\n", claim.kind, "call_latency_ms", quantile.label, quantile.value); err != nil {
				return err
			}
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_lease Process-lifetime heartbeat outcomes and takeovers with bounded recovery latency samples.\n# TYPE domainry_agent_lease gauge"); err != nil {
		return err
	}
	for _, lease := range []struct {
		kind string
		sli  monitoringmodel.LeaseModeSLI
	}{
		{kind: "all", sli: persistence.LeaseRecovery.Aggregate},
		{kind: "task", sli: persistence.LeaseRecovery.Task},
		{kind: "conversation", sli: persistence.LeaseRecovery.Conversation},
		{kind: "interactive", sli: persistence.LeaseRecovery.Interactive},
	} {
		for _, value := range []struct {
			metric, quantile string
			value            float64
		}{
			{metric: "heartbeat_total", value: float64(lease.sli.Heartbeats)},
			{metric: "heartbeat_error_total", value: float64(lease.sli.HeartbeatErrors)},
			{metric: "lost_total", value: float64(lease.sli.LeaseLost)},
			{metric: "lost_rate", value: uintRatioMetric(lease.sli.LeaseLost, lease.sli.Heartbeats)},
			{metric: "takeover_total", value: float64(lease.sli.Takeovers)},
			{metric: "recovery_samples", value: float64(lease.sli.Recovery.Samples)},
			{metric: "recovery_latency_ms", quantile: "0.5", value: lease.sli.Recovery.P50Milliseconds},
			{metric: "recovery_latency_ms", quantile: "0.95", value: lease.sli.Recovery.P95Milliseconds},
			{metric: "recovery_latency_ms", quantile: "0.99", value: lease.sli.Recovery.P99Milliseconds},
		} {
			if _, err = fmt.Fprintf(writer, "domainry_agent_lease{kind=%q,metric=%q,quantile=%q} %g\n", lease.kind, value.metric, value.quantile, value.value); err != nil {
				return err
			}
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_projection_drift Current Run and Kernel hot-projection invariant violations.\n# TYPE domainry_agent_projection_drift gauge"); err != nil {
		return err
	}
	for _, drift := range []struct {
		kind  string
		value int
	}{
		{kind: "run", value: persistence.ProjectionDrift.Runs},
		{kind: "identity", value: persistence.ProjectionDrift.Identity},
		{kind: "lease", value: persistence.ProjectionDrift.Lease},
		{kind: "kernel_state", value: persistence.ProjectionDrift.KernelState},
	} {
		if _, err = fmt.Fprintf(writer, "domainry_agent_projection_drift{kind=%q} %d\n", drift.kind, drift.value); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_reconciliation_backlog Current durable reconciliation work by fixed physical queue.\n# TYPE domainry_agent_reconciliation_backlog gauge"); err != nil {
		return err
	}
	for _, backlog := range []struct {
		kind  string
		value int
	}{
		{kind: "kernel_run", value: persistence.ReconciliationBacklog.KernelRuns},
		{kind: "task_delivery", value: persistence.ReconciliationBacklog.TaskDeliveries},
		{kind: "effect", value: persistence.ReconciliationBacklog.Effects},
	} {
		if _, err = fmt.Fprintf(writer, "domainry_agent_reconciliation_backlog{kind=%q} %d\n", backlog.kind, backlog.value); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_harness_sli Agent Harness SLI values from physical lifecycle and usage columns.\n# TYPE domainry_agent_harness_sli gauge"); err != nil {
		return err
	}
	values := []struct {
		dimension, metric, quantile string
		value                       float64
	}{
		{"run", "total", "", float64(persistence.CompletionTotal)},
		{"run", "good", "", float64(persistence.CompletionGood)},
		{"run", "bad", "", float64(persistence.CompletionBad)},
		{"run", "success_rate", "", successRate(persistence.CompletionGood, persistence.CompletionTotal)},
		{"run", "invalid_accepted", "", 0},
		{"run", "latency_ms", "0.5", persistence.RunLatency.P50Milliseconds},
		{"run", "latency_ms", "0.95", persistence.RunLatency.P95Milliseconds},
		{"run", "latency_ms", "0.99", persistence.RunLatency.P99Milliseconds},
		{"effect", "total", "", float64(persistence.Effect.Total)},
		{"effect", "good", "", float64(persistence.Effect.Good)},
		{"effect", "bad", "", float64(persistence.Effect.Bad)},
		{"effect", "success_rate", "", successRate(persistence.Effect.Good, persistence.Effect.Good+persistence.Effect.Bad)},
		{"effect", "uncertain_backlog", "", float64(persistence.Effect.UncertainBacklog)},
		{"effect", "duplicate_writes", "", float64(persistence.Effect.DuplicateWrites)},
		{"effect", "retries", "", float64(persistence.Effect.Retries)},
		{"effect", "queue_wait_ms", "0.5", persistence.Effect.QueueWait.P50Milliseconds},
		{"effect", "queue_wait_ms", "0.95", persistence.Effect.QueueWait.P95Milliseconds},
		{"effect", "queue_wait_ms", "0.99", persistence.Effect.QueueWait.P99Milliseconds},
		{"effect", "execution_ms", "0.5", persistence.Effect.Execution.P50Milliseconds},
		{"effect", "execution_ms", "0.95", persistence.Effect.Execution.P95Milliseconds},
		{"effect", "execution_ms", "0.99", persistence.Effect.Execution.P99Milliseconds},
		{"effect", "reconciliation_ms", "0.5", persistence.Effect.Reconciliation.P50Milliseconds},
		{"effect", "reconciliation_ms", "0.95", persistence.Effect.Reconciliation.P95Milliseconds},
		{"effect", "reconciliation_ms", "0.99", persistence.Effect.Reconciliation.P99Milliseconds},
		{"effect", "settlement_ms", "0.5", persistence.Effect.Settlement.P50Milliseconds},
		{"effect", "settlement_ms", "0.95", persistence.Effect.Settlement.P95Milliseconds},
		{"effect", "settlement_ms", "0.99", persistence.Effect.Settlement.P99Milliseconds},
		{"effect", "input_tokens", "", float64(persistence.Effect.InputTokens)},
		{"effect", "output_tokens", "", float64(persistence.Effect.OutputTokens)},
		{"effect", "cost_micros", "", float64(persistence.Effect.CostMicros)},
		{"effect", "cost_units", "", float64(persistence.Effect.CostUnits)},
		{"model", "total", "", float64(persistence.Model.Total)},
		{"model", "good", "", float64(persistence.Model.Good)},
		{"model", "bad", "", float64(persistence.Model.Bad)},
		{"model", "error_rate", "", errorRate(persistence.Model.Bad, persistence.Model.Good+persistence.Model.Bad)},
		{"model", "execution_ms", "0.5", persistence.Model.Execution.P50Milliseconds},
		{"model", "execution_ms", "0.95", persistence.Model.Execution.P95Milliseconds},
		{"model", "execution_ms", "0.99", persistence.Model.Execution.P99Milliseconds},
		{"model", "input_tokens", "", float64(persistence.Model.InputTokens)},
		{"model", "output_tokens", "", float64(persistence.Model.OutputTokens)},
		{"model", "cost_micros", "", float64(persistence.Model.CostMicros)},
		{"model", "cost_units", "", float64(persistence.Model.CostUnits)},
		{"tool", "total", "", float64(persistence.Tool.Total)},
		{"tool", "good", "", float64(persistence.Tool.Good)},
		{"tool", "bad", "", float64(persistence.Tool.Bad)},
		{"tool", "error_rate", "", errorRate(persistence.Tool.Bad, persistence.Tool.Good+persistence.Tool.Bad)},
		{"tool", "execution_ms", "0.5", persistence.Tool.Execution.P50Milliseconds},
		{"tool", "execution_ms", "0.95", persistence.Tool.Execution.P95Milliseconds},
		{"tool", "execution_ms", "0.99", persistence.Tool.Execution.P99Milliseconds},
		{"tool", "input_tokens", "", float64(persistence.Tool.InputTokens)},
		{"tool", "output_tokens", "", float64(persistence.Tool.OutputTokens)},
		{"tool", "cost_micros", "", float64(persistence.Tool.CostMicros)},
		{"tool", "cost_units", "", float64(persistence.Tool.CostUnits)},
		{"provider_cache", "eligible_requests", "", float64(persistence.Cache.EligibleRequests)},
		{"provider_cache", "hit_requests", "", float64(persistence.Cache.HitRequests)},
		{"provider_cache", "miss_requests", "", float64(max(0, persistence.Cache.EligibleRequests-persistence.Cache.HitRequests))},
		{"provider_cache", "request_hit_rate", "", successRate(persistence.Cache.HitRequests, persistence.Cache.EligibleRequests)},
		{"provider_cache", "input_tokens", "", float64(persistence.Cache.InputTokens)},
		{"provider_cache", "cache_read_tokens", "", float64(persistence.Cache.ReadTokens)},
		{"provider_cache", "cache_write_tokens", "", float64(persistence.Cache.WriteTokens)},
		{"provider_cache", "cached_input_token_ratio", "", ratioMetric(persistence.Cache.ReadTokens, persistence.Cache.InputTokens)},
		{"provider_cache", "cost_micros", "", float64(persistence.Cache.CostMicros)},
		{"provider_cache", "priced_requests", "", float64(persistence.Cache.PricedRequests)},
		{"provider_cache", "savings_known", "", boolMetric(persistence.Cache.SavingsKnown)},
		{"provider_cache", "uncached_input_cost_micros", "", float64(persistence.Cache.UncachedInputCostMicros)},
		{"provider_cache", "actual_input_cost_micros", "", float64(persistence.Cache.ActualInputCostMicros)},
		{"provider_cache", "cache_write_cost_micros", "", float64(persistence.Cache.CacheWriteCostMicros)},
		{"provider_cache", "net_savings_micros", "", float64(persistence.Cache.NetSavingsMicros)},
		{"provider_cache", "net_savings_ratio", "", signedRatioMetric(persistence.Cache.NetSavingsMicros, persistence.Cache.UncachedInputCostMicros)},
		{"provider_cache", "release_quality_known", "", boolMetric(persistence.Release.Active && persistence.Release.Known)},
		{"provider_cache", "release_gate_passed", "", boolMetric(persistence.Release.Active && persistence.Release.Known && persistence.Release.ProviderCachePassed)},
		{"memory", "queries", "", float64(persistence.Memory.Queries)},
		{"memory", "non_empty", "", float64(persistence.Memory.NonEmpty)},
		{"memory", "non_empty_rate", "", successRate(persistence.Memory.NonEmpty, persistence.Memory.Queries)},
		{"memory", "degraded", "", float64(persistence.Memory.Degraded)},
		{"memory", "degraded_rate", "", successRate(persistence.Memory.Degraded, persistence.Memory.Queries)},
		{"memory", "candidate_count", "", float64(persistence.Memory.CandidateCount)},
		{"memory", "average_candidate_count", "", averageMetric(persistence.Memory.CandidateCount, persistence.Memory.Queries)},
		{"memory", "selected_count", "", float64(persistence.Memory.SelectedCount)},
		{"memory", "average_selected_count", "", averageMetric(persistence.Memory.SelectedCount, persistence.Memory.Queries)},
		{"memory", "selected_bytes", "", float64(persistence.Memory.SelectedBytes)},
		{"memory", "average_selected_bytes", "", averageMetric(persistence.Memory.SelectedBytes, persistence.Memory.Queries)},
		{"memory", "selected_token_eligible", "", float64(persistence.Memory.SelectedTokenEligible)},
		{"memory", "selected_token_known", "", float64(persistence.Memory.SelectedTokenKnown)},
		{"memory", "selected_token_coverage", "", successRate(persistence.Memory.SelectedTokenKnown, persistence.Memory.SelectedTokenEligible)},
		{"memory", "selected_tokens", "", float64(persistence.Memory.SelectedTokens)},
		{"memory", "average_selected_tokens", "", averageMetric(persistence.Memory.SelectedTokens, persistence.Memory.SelectedTokenKnown)},
		{"memory", "adoption_eligible", "", float64(persistence.Memory.AdoptionEligible)},
		{"memory", "adoption_known", "", float64(persistence.Memory.AdoptionKnown)},
		{"memory", "adoption_coverage", "", successRate(persistence.Memory.AdoptionKnown, persistence.Memory.AdoptionEligible)},
		{"memory", "adopted_queries", "", float64(persistence.Memory.AdoptedQueries)},
		{"memory", "query_adoption_rate", "", successRate(persistence.Memory.AdoptedQueries, persistence.Memory.AdoptionKnown)},
		{"memory", "adoption_selected_items", "", float64(persistence.Memory.AdoptionSelectedItems)},
		{"memory", "adopted_items", "", float64(persistence.Memory.AdoptedItems)},
		{"memory", "selected_item_adoption_rate", "", ratioMetric(persistence.Memory.AdoptedItems, persistence.Memory.AdoptionSelectedItems)},
		{"memory", "retrieval_ms", "0.5", persistence.Memory.Retrieval.P50Milliseconds},
		{"memory", "retrieval_ms", "0.95", persistence.Memory.Retrieval.P95Milliseconds},
		{"memory", "retrieval_ms", "0.99", persistence.Memory.Retrieval.P99Milliseconds},
		{"memory", "release_quality_known", "", boolMetric(persistence.Release.Active && persistence.Release.Known)},
		{"memory", "release_gate_passed", "", boolMetric(persistence.Release.Active && persistence.Release.Known && persistence.Release.MemoryPassed)},
		{"compaction", "events", "", float64(persistence.Compaction.Total)},
		{"compaction", "history_summaries", "", float64(persistence.Compaction.HistorySummaries)},
		{"compaction", "history_rebuilds", "", float64(persistence.Compaction.HistoryRebuilds)},
		{"compaction", "execution_contexts", "", float64(persistence.Compaction.ExecutionContexts)},
		{"compaction", "tool_result_events", "", float64(persistence.Compaction.ToolResultEvents)},
		{"compaction", "interval_events", "", float64(persistence.Compaction.IntervalEvents)},
		{"compaction", "before_bytes", "", float64(persistence.Compaction.BeforeBytes)},
		{"compaction", "after_bytes", "", float64(persistence.Compaction.AfterBytes)},
		{"compaction", "saved_bytes", "", float64(persistence.Compaction.BeforeBytes - persistence.Compaction.AfterBytes)},
		{"compaction", "byte_compression_factor", "", positiveRatioMetric(persistence.Compaction.BeforeBytes, persistence.Compaction.AfterBytes)},
		{"compaction", "byte_saved_ratio", "", ratioMetric(persistence.Compaction.BeforeBytes-persistence.Compaction.AfterBytes, persistence.Compaction.BeforeBytes)},
		{"compaction", "release_quality_known", "", boolMetric(persistence.Release.Active && persistence.Release.Known)},
		{"compaction", "release_gate_passed", "", boolMetric(persistence.Release.Active && persistence.Release.Known && persistence.Release.CompactionPassed)},
		{"release_quality", "active", "", boolMetric(persistence.Release.Active)},
		{"release_quality", "known", "", boolMetric(persistence.Release.Known)},
		{"release_quality", "model_families", "", float64(persistence.Release.ModelFamilies)},
		{"release_quality", "overall_passed", "", boolMetric(persistence.Release.Active && persistence.Release.Known && persistence.Release.OverallPassed)},
		{"scheduler", "active_runs", "", float64(persistence.ActiveHarnessRuns)},
		{"scheduler", "ready_runs", "", float64(persistence.ReadyRuns)},
		{"scheduler", "stale_leases", "", float64(persistence.StaleLeases)},
		{"scheduler", "retry_scheduled", "", float64(persistence.RetryScheduledRuns)},
		{"drain", "remaining_runs", "", float64(persistence.ActiveHarnessRuns)},
		{"drain", "unsettled_effects", "", float64(persistence.UnsettledEffects)},
		{"tenant", "observed", "", float64(persistence.Tenant.Observed)},
		{"tenant", "peak_queue", "", float64(persistence.Tenant.PeakQueue)},
		{"tenant", "peak_running", "", float64(persistence.Tenant.PeakRunning)},
		{"tenant", "success_rate", "", successRate(persistence.CompletionGood, persistence.CompletionTotal)},
	}
	for _, value := range []struct {
		metric string
		value  float64
	}{
		{"active_execution", float64(runtime.ActiveExecution)},
		{"timeouts", float64(runtime.DrainTimeouts)},
		{"harness_commit_failures_total", float64(runtime.HarnessCommitFailures)},
		{"draining", boolMetric(runtime.Draining)},
	} {
		if _, err = fmt.Fprintf(writer, "domainry_agent_harness_sli{dimension=%q,metric=%q,quantile=%q} %g\n", "drain", value.metric, "", value.value); err != nil {
			return err
		}
	}
	for _, value := range values {
		if _, err = fmt.Fprintf(writer, "domainry_agent_harness_sli{dimension=%q,metric=%q,quantile=%q} %g\n", value.dimension, value.metric, value.quantile, value.value); err != nil {
			return err
		}
	}
	if persistence.Cache.Currency != "" {
		if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_provider_cache_price_info Frozen Provider Cache price currency in the observation window.\n# TYPE domainry_agent_provider_cache_price_info gauge"); err != nil {
			return err
		}
		if _, err = fmt.Fprintf(writer, "domainry_agent_provider_cache_price_info{currency=%q} 1\n", persistence.Cache.Currency); err != nil {
			return err
		}
	}
	if len(persistence.Provider) > monitoringmodel.EffectHandlerCardinalityLimit {
		return fmt.Errorf("Agent monitoring provider handler cardinality exceeds export bound")
	}
	for _, providerSLI := range persistence.Provider {
		if !harness.EffectKind(providerSLI.Kind).Valid() {
			return fmt.Errorf("Agent monitoring provider Effect kind %q is invalid", providerSLI.Kind)
		}
		handlerReference := monitoringmodel.ContentReference("handler", providerSLI.Key)
		if handlerReference == "" {
			return fmt.Errorf("Agent monitoring provider handler reference is invalid")
		}
		for _, value := range []struct {
			metric, quantile string
			value            float64
		}{
			{"total", "", float64(providerSLI.Total)}, {"good", "", float64(providerSLI.Good)}, {"bad", "", float64(providerSLI.Bad)},
			{"success_rate", "", successRate(providerSLI.Good, providerSLI.Good+providerSLI.Bad)},
			{"execution_ms", "0.5", providerSLI.Execution.P50Milliseconds},
			{"execution_ms", "0.95", providerSLI.Execution.P95Milliseconds}, {"execution_ms", "0.99", providerSLI.Execution.P99Milliseconds},
			{"input_tokens", "", float64(providerSLI.InputTokens)}, {"output_tokens", "", float64(providerSLI.OutputTokens)},
			{"cost_micros", "", float64(providerSLI.CostMicros)}, {"cost_units", "", float64(providerSLI.CostUnits)},
		} {
			if _, err = fmt.Fprintf(writer, "domainry_agent_harness_sli{dimension=%q,kind=%q,provider=%q,metric=%q,quantile=%q} %g\n", "provider", providerSLI.Kind, handlerReference, value.metric, value.quantile, value.value); err != nil {
				return err
			}
		}
	}
	return nil
}

func workerLaneSaturation(lane monitoringmodel.WorkerLaneSnapshot) float64 {
	if lane.Capacity <= 0 || lane.Active <= 0 {
		return 0
	}
	value := float64(lane.Active) / float64(lane.Capacity)
	if value > 1 {
		return 1
	}
	return value
}

func boolMetric(value bool) float64 {
	if value {
		return 1
	}
	return 0
}

func successRate(good, total int) float64 {
	if total <= 0 || good < 0 || good > total {
		return 0
	}
	return float64(good) / float64(total)
}

func errorRate(bad, terminal int) float64 {
	if terminal <= 0 || bad < 0 || bad > terminal {
		return 0
	}
	return float64(bad) / float64(terminal)
}

func ratioMetric(numerator, denominator int64) float64 {
	if denominator <= 0 || numerator < 0 || numerator > denominator {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func uintRatioMetric(numerator, denominator uint64) float64 {
	if denominator == 0 || numerator > denominator {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func signedRatioMetric(numerator, denominator int64) float64 {
	if denominator <= 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func positiveRatioMetric(numerator, denominator int64) float64 {
	if numerator < 0 || denominator <= 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func averageMetric(total int64, count int) float64 {
	if total < 0 || count <= 0 {
		return 0
	}
	return float64(total) / float64(count)
}

var _ monitoringmodulehost.Provider = (*Provider)(nil)
var _ monitoringmodulehost.TraceDetailResolver = (*Provider)(nil)
