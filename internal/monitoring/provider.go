package monitoring

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
)

const (
	ownerAgent = "agent"

	capacityModelBudget      = "agent.model_budget"
	capacityWorkerSlots      = "agent.worker_slots"
	capacityWorkspaceQueue   = "agent.workspace_queue"
	capacityWorkspaceRunning = "agent.workspace_running"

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

type Sources struct {
	Persistence  PersistenceSource
	Conversation func() RuntimeSource
	Task         RuntimeSource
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
	provider := &Provider{
		sources: sources,
		descriptor: monitoringcontract.SealOwnerDescriptor(monitoringcontract.OwnerDescriptor{
			Owner: ownerAgent, Module: "agent", Service: "domainry-agent", Topology: topology, FreshnessSeconds: 60,
			CapacityKeys:   []string{capacityModelBudget, capacityWorkerSlots, capacityWorkspaceQueue, capacityWorkspaceRunning},
			QueueKeys:      []string{queueTask},
			DependencyKeys: []string{dependencyModel, dependencyTools},
			SLOKeys:        []string{sloTaskCompletion},
			ControlKeys:    []string{"agent.pause", "agent.resume", "agent.retry"},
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
		workerCapacity(observedAt, persistence, runtime),
		workspaceCapacity(capacityWorkspaceQueue, "queue", "agent.workspace_queue", observedAt, persistence.PeakWorkspaceQueue, persistence.WorkspaceQueueLimit, persistence.CapacityConfigured),
		workspaceCapacity(capacityWorkspaceRunning, "concurrency", "agent.workspace_running", observedAt, persistence.PeakWorkspaceRunning, persistence.WorkspaceRunningLimit, persistence.CapacityConfigured),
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
	controls := []monitoringcontract.ControlDescriptor{
		{Key: "agent.pause", Label: "Pause Agent execution", Effect: "write", Risk: "medium", Permission: "agent.operations.pause"},
		{Key: "agent.resume", Label: "Resume Agent execution", Effect: "write", Risk: "medium", Permission: "agent.operations.resume"},
		{Key: "agent.retry", Label: "Retry Agent task", Effect: "write", Risk: "high", Permission: "agent.operations.retry"},
	}
	observation := monitoringcontract.OwnerObservation{
		Descriptor: provider.descriptor, ObservedAt: observedAt,
		Status:     agentStatus(capacities, queue, dependencies, slo),
		Capacities: capacities, Queues: []monitoringcontract.QueueObservation{queue}, Dependencies: dependencies,
		SLOInputs: []monitoringcontract.SLOInput{slo}, Controls: controls,
	}
	return observation.Normalize(), persistence, nil
}

func modelBudgetCapacity(observedAt time.Time, persistence monitoringmodel.PersistenceSnapshot, runtime monitoringmodel.RuntimeSnapshot) monitoringcontract.CapacityObservation {
	if !runtime.ModelConfigured {
		return notConfiguredCapacity(capacityModelBudget, "budget", "ratio", "agent.model_budget")
	}
	if !persistence.ModelBudgetKnown || persistence.ModelBudgetLimit <= 0 {
		return unknownCapacity(capacityModelBudget, "budget", "ratio", "agent.model_budget", "agent_model_budget_snapshot_incomplete")
	}
	return boundedCapacity(capacityModelBudget, "budget", "agent_work_budget", "ratio", "agent.model_budget", observedAt, persistence.ModelBudgetCurrent, persistence.ModelBudgetLimit, .75, .90)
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

func workspaceCapacity(key, kind, profile string, observedAt time.Time, current, limit int, configured bool) monitoringcontract.CapacityObservation {
	if !configured {
		return notConfiguredCapacity(key, kind, "runs", profile)
	}
	if current < 0 || limit < 1 {
		return unknownCapacity(key, kind, "runs", profile, "agent_workspace_capacity_invalid")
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

func agentStatus(capacities []monitoringcontract.CapacityObservation, queue monitoringcontract.QueueObservation, dependencies []monitoringcontract.DependencyObservation, slo monitoringcontract.SLOInput) monitoringcontract.OwnerStatus {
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
	return status
}

// WritePrometheus is registered exactly once behind a standalone processhost
// ops route. Embedded Agent observations are exported by Runtime's aggregate.
func (provider *Provider) WritePrometheus(ctx context.Context, writer io.Writer) error {
	observation, persistence, err := provider.observe(ctx)
	if err != nil {
		return err
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_owner_status Domainry owner status (healthy=0, degraded=1, unavailable=2, unknown=3).\n# TYPE domainry_owner_status gauge"); err != nil {
		return err
	}
	statusValue := map[monitoringcontract.OwnerStatus]int{
		monitoringcontract.OwnerStatusHealthy: 0, monitoringcontract.OwnerStatusDegraded: 1,
		monitoringcontract.OwnerStatusUnavailable: 2, monitoringcontract.OwnerStatusUnknown: 3,
	}[observation.Status]
	if _, err = fmt.Fprintf(writer, "domainry_owner_status{owner=%q,module=%q,topology=%q} %d\n", ownerAgent, "agent", provider.descriptor.Topology, statusValue); err != nil {
		return err
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_owner_capacity_current Current source-owned capacity usage.\n# TYPE domainry_owner_capacity_current gauge\n# HELP domainry_owner_capacity_limit Source-owned configured capacity limit.\n# TYPE domainry_owner_capacity_limit gauge\n# HELP domainry_owner_capacity_headroom Source-owned capacity headroom.\n# TYPE domainry_owner_capacity_headroom gauge\n# HELP domainry_owner_capacity_utilization_ratio Source-owned capacity utilization ratio.\n# TYPE domainry_owner_capacity_utilization_ratio gauge"); err != nil {
		return err
	}
	for _, capacity := range observation.Capacities {
		key := strings.TrimPrefix(capacity.Key, "agent.")
		if capacity.Current != nil {
			if _, err = fmt.Fprintf(writer, "domainry_owner_capacity_current{owner=%q,key=%q,unit=%q} %g\n", ownerAgent, key, capacity.Meta.Unit, *capacity.Current); err != nil {
				return err
			}
		}
		if capacity.ConfiguredLimit != nil {
			if _, err = fmt.Fprintf(writer, "domainry_owner_capacity_limit{owner=%q,key=%q,unit=%q} %g\n", ownerAgent, key, capacity.Meta.Unit, *capacity.ConfiguredLimit); err != nil {
				return err
			}
		}
		if capacity.Headroom != nil {
			if _, err = fmt.Fprintf(writer, "domainry_owner_capacity_headroom{owner=%q,key=%q,unit=%q} %g\n", ownerAgent, key, capacity.Meta.Unit, *capacity.Headroom); err != nil {
				return err
			}
		}
		if capacity.UtilizationRatio != nil {
			if _, err = fmt.Fprintf(writer, "domainry_owner_capacity_utilization_ratio{owner=%q,key=%q} %g\n", ownerAgent, key, *capacity.UtilizationRatio); err != nil {
				return err
			}
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_owner_queue_depth Current source-owned queue depth.\n# TYPE domainry_owner_queue_depth gauge\n# HELP domainry_owner_queue_oldest_age_seconds Oldest queued work age.\n# TYPE domainry_owner_queue_oldest_age_seconds gauge\n# HELP domainry_owner_queue_arrival_rate Source-owned queue arrivals per second.\n# TYPE domainry_owner_queue_arrival_rate gauge\n# HELP domainry_owner_queue_completion_rate Source-owned queue completions per second.\n# TYPE domainry_owner_queue_completion_rate gauge"); err != nil {
		return err
	}
	queue := observation.Queues[0]
	if _, err = fmt.Fprintf(writer, "domainry_owner_queue_depth{owner=%q,key=%q} %g\ndomainry_owner_queue_oldest_age_seconds{owner=%q,key=%q} %g\ndomainry_owner_queue_arrival_rate{owner=%q,key=%q} %g\ndomainry_owner_queue_completion_rate{owner=%q,key=%q} %g\n", ownerAgent, "task", *queue.Depth, ownerAgent, "task", *queue.OldestAgeSeconds, ownerAgent, "task", *queue.ArrivalRate, ownerAgent, "task", *queue.CompletionRate); err != nil {
		return err
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_agent_task_waiting Current Agent work by bounded waiting reason.\n# TYPE domainry_agent_task_waiting gauge"); err != nil {
		return err
	}
	for _, reason := range []string{"queued", "retry_scheduled", "waiting_approval", "waiting_confirmation", "waiting_user", "needs_reconciliation"} {
		if _, err = fmt.Fprintf(writer, "domainry_agent_task_waiting{reason=%q} %d\n", reason, persistence.WaitingByReason[reason]); err != nil {
			return err
		}
	}
	if _, err = fmt.Fprintln(writer, "# HELP domainry_owner_slo_total Total source-owned SLO events in the current window.\n# TYPE domainry_owner_slo_total gauge\n# HELP domainry_owner_slo_good Good source-owned SLO events in the current window.\n# TYPE domainry_owner_slo_good gauge\n# HELP domainry_owner_slo_bad Bad source-owned SLO events in the current window.\n# TYPE domainry_owner_slo_bad gauge"); err != nil {
		return err
	}
	if _, err = fmt.Fprintf(writer, "domainry_owner_slo_total{owner=%q,key=%q} %g\ndomainry_owner_slo_good{owner=%q,key=%q} %g\ndomainry_owner_slo_bad{owner=%q,key=%q} %g\n", ownerAgent, "task_completion", *observation.SLOInputs[0].Total, ownerAgent, "task_completion", *observation.SLOInputs[0].Good, ownerAgent, "task_completion", *observation.SLOInputs[0].Bad); err != nil {
		return err
	}
	return nil
}

var _ monitoringmodulehost.Provider = (*Provider)(nil)
var _ monitoringmodulehost.TraceDetailResolver = (*Provider)(nil)
