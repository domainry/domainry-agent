package application

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type InteractiveStateService struct {
	repository agentpersistence.AgentInteractiveRunRepository
	ports      interactiveStatePorts
	runRuntime *execution.RunRuntime
	runtimeErr error
	now        func() time.Time
	metricsMu  sync.Mutex
	metrics    interactiveStateMetrics
}

type interactiveStatePorts struct {
	commits           harnessports.CommitDecisionStore
	preparedEffects   harnessports.PreparedEffectStore
	admission         enterpriseinteractive.AdmissionRepository
	execution         enterpriseinteractive.ExecutionRepository
	runtimeValidation activeHarnessRuntimeValidator
	descriptor        executionCapabilityDescriptor
}

func compileInteractiveStatePorts(repository agentpersistence.AgentInteractiveRunRepository) interactiveStatePorts {
	ports := interactiveStatePorts{}
	ports.commits, _ = repository.(harnessports.CommitDecisionStore)
	ports.preparedEffects, _ = repository.(harnessports.PreparedEffectStore)
	ports.admission, _ = repository.(enterpriseinteractive.AdmissionRepository)
	ports.execution, _ = repository.(enterpriseinteractive.ExecutionRepository)
	ports.runtimeValidation, _ = repository.(activeHarnessRuntimeValidator)
	ports.descriptor = newExecutionCapabilityDescriptor([]executionCapabilityValue{
		{"interactive-state-admission:v1", ports.admission},
		{"interactive-state-commit:v1", ports.commits},
		{"interactive-state-execution:v1", ports.execution},
		{"interactive-state-prepared-effect:v1", ports.preparedEffects},
		{"interactive-state-runtime-validation:v1", ports.runtimeValidation},
	})
	return ports
}

type interactiveStateMetrics struct {
	Created, Completed, HandedOff, PermissionDenied, ToolCalls uint64
	LatencyMilliseconds                                        uint64
}

func NewInteractiveStateService(repository agentpersistence.AgentInteractiveRunRepository) *InteractiveStateService {
	service := &InteractiveStateService{repository: repository, ports: compileInteractiveStatePorts(repository), now: time.Now}
	if service.ports.commits != nil && service.ports.preparedEffects != nil {
		var stores harnessports.RunStores
		stores, service.runtimeErr = harnessports.NewRunStores(service.ports.commits, service.ports.preparedEffects)
		if service.runtimeErr == nil {
			service.runRuntime, service.runtimeErr = execution.NewRunRuntime(harness.NewStateMachineKernel(), stores, interactiveStateClock{now: func() time.Time { return service.now().UTC() }})
		}
	} else {
		service.runtimeErr = fmt.Errorf("Interactive Run repository does not implement required Harness Run Stores")
	}
	return service
}

func NewInteractiveStateServiceWithClock(repository agentpersistence.AgentInteractiveRunRepository, now func() time.Time) *InteractiveStateService {
	service := NewInteractiveStateService(repository)
	if now != nil {
		service.now = now
	}
	return service
}

func (s *InteractiveStateService) ValidateHarnessCapabilities() error {
	if s == nil || s.repository == nil {
		return fmt.Errorf("Interactive Run repository is unavailable")
	}
	if s.runtimeErr != nil {
		return fmt.Errorf("initialize Interactive Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil || s.runRuntime.CapabilityDigest() == "" {
		return fmt.Errorf("Interactive Run Runtime has no compiled Harness capability digest")
	}
	return nil
}

func (s *InteractiveStateService) HarnessCapabilityDigest() harness.Digest {
	if s == nil || s.runRuntime == nil {
		return ""
	}
	return s.runRuntime.CapabilityDigest()
}

func (s *InteractiveStateService) StateCapabilityDigest() harness.Digest {
	if s == nil {
		return ""
	}
	return s.ports.descriptor.Digest()
}

func (s *InteractiveStateService) ValidateActiveHarnessRuntime(ctx context.Context, runKind string, kernelDigest, handlerDigest harness.Digest) error {
	if s.ports.runtimeValidation == nil {
		return nil
	}
	return s.ports.runtimeValidation.ValidateActiveHarnessRuntime(ctx, runKind, kernelDigest, handlerDigest)
}

func (s *InteractiveStateService) Create(ctx context.Context, run agentmodel.AgentInteractiveRun, authority agentpersistence.AgentInteractiveAuthority) (agentmodel.AgentInteractiveRun, bool, error) {
	if err := ctx.Err(); err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	return agentmodel.AgentInteractiveRun{}, false, unavailable("agent.interactive.run_envelope_required")
}

func (s *InteractiveStateService) CreateInteractiveRun(ctx context.Context, run agentmodel.AgentInteractiveRun, authority agentpersistence.AgentInteractiveAuthority, envelope harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error) {
	if err := ctx.Err(); err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	if s == nil || s.repository == nil {
		return agentmodel.AgentInteractiveRun{}, false, unavailable("agent.interactive.repository_unavailable")
	}
	if s.ports.admission == nil {
		return agentmodel.AgentInteractiveRun{}, false, unavailable("agent.interactive.run_admission_unavailable")
	}
	prepared, err := s.prepareCreate(run, authority)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	if envelope.Validate() != nil || envelope.ID() != harness.RunID(prepared.ID) || envelope.Mode() != harness.RunModeInteractive {
		return agentmodel.AgentInteractiveRun{}, false, badRequest("agent.interactive.run_envelope_invalid")
	}
	created, replayed, err := s.ports.admission.CreateInteractiveHarnessRun(ctx, prepared, envelope)
	if err == nil {
		s.addMetric(func(metrics *interactiveStateMetrics) { metrics.Created++ })
	}
	return created, replayed, err
}

func (s *InteractiveStateService) prepareCreate(run agentmodel.AgentInteractiveRun, authority agentpersistence.AgentInteractiveAuthority) (agentmodel.AgentInteractiveRun, error) {
	tenantID := strings.TrimSpace(authority.TenantID)
	if !authority.Known || !validTenant(tenantID) || run.Context.Principal.TenantID != tenantID || run.Context.Principal.UserID != strings.TrimSpace(authority.UserID) || run.Context.Principal.RoleKey != strings.TrimSpace(authority.RoleKey) {
		return agentmodel.AgentInteractiveRun{}, forbidden("agent.interactive.context_denied")
	}
	now := s.now().UTC()
	run.ID = strings.TrimSpace(run.ID)
	run.SessionID, run.TenantID = strings.TrimSpace(run.SessionID), tenantID
	run.UserID, run.RoleKey = strings.TrimSpace(authority.UserID), strings.TrimSpace(authority.RoleKey)
	run.RouteKey, run.AgentKey = strings.TrimSpace(run.Context.RouteKey), strings.TrimSpace(run.Context.AgentKey)
	run.EntrypointKey, run.ContextRevision = strings.TrimSpace(run.Context.EntrypointKey), strings.TrimSpace(run.Context.ContextRevision)
	run.Authorization = agentmodel.AgentAuthorizationEvidence{Decision: "allow", Code: "agent.authorization.interactive_allowed", ContextRevision: run.ContextRevision, AuthorizationRevision: strings.TrimSpace(authority.AuthorizationRevision)}
	run.Status, run.IdempotencyKey = agentmodel.AgentInteractiveRunRunning, strings.TrimSpace(run.IdempotencyKey)
	run.CreatedAt, run.UpdatedAt, run.Revision = now, now, 1
	if !run.ValidForCreate() {
		return agentmodel.AgentInteractiveRun{}, badRequest("agent.interactive.contract_invalid")
	}
	return run, nil
}

func (s *InteractiveStateService) Get(ctx context.Context, runID string, authority agentpersistence.AgentInteractiveAuthority) (agentmodel.AgentInteractiveRun, bool, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentInteractiveRun{}, false, unavailable("agent.interactive.repository_unavailable")
	}
	tenantID := strings.TrimSpace(authority.TenantID)
	if !authority.Known || !validTenant(tenantID) {
		s.ObservePermissionDenied(ctx)
		return agentmodel.AgentInteractiveRun{}, false, forbidden("agent.interactive.principal_denied")
	}
	run, found, err := s.repository.GetInteractiveRun(ctx, tenantID, strings.TrimSpace(runID))
	if err != nil || !found {
		return run, found, err
	}
	if run.UserID != strings.TrimSpace(authority.UserID) || run.RoleKey != strings.TrimSpace(authority.RoleKey) || interactiveAuthorizationStale(run, authority) {
		s.ObservePermissionDenied(ctx)
		return agentmodel.AgentInteractiveRun{}, false, forbidden("agent.interactive.principal_denied")
	}
	return run, true, nil
}

func (s *InteractiveStateService) List(ctx context.Context, authority agentpersistence.AgentInteractiveAuthority, filter agentpersistence.AgentInteractiveRunFilter) ([]agentmodel.AgentInteractiveRun, error) {
	if s == nil || s.repository == nil || !authority.Known || !validTenant(authority.TenantID) {
		return nil, forbidden("agent.interactive.principal_denied")
	}
	runs, err := s.repository.ListInteractiveRuns(ctx, strings.TrimSpace(authority.TenantID), strings.TrimSpace(authority.UserID), strings.TrimSpace(authority.RoleKey), filter)
	if err != nil {
		return nil, err
	}
	visible := make([]agentmodel.AgentInteractiveRun, 0, len(runs))
	for _, run := range runs {
		if !interactiveAuthorizationStale(run, authority) {
			visible = append(visible, run)
		}
	}
	return visible, nil
}

func (s *InteractiveStateService) Complete(ctx context.Context, run agentmodel.AgentInteractiveRun, status agentmodel.AgentInteractiveRunStatus, result map[string]any, errorCode string) (agentmodel.AgentInteractiveRun, error) {
	if status == agentmodel.AgentInteractiveRunFailed {
		return agentmodel.AgentInteractiveRun{}, badRequest("agent.interactive.failure_class_required")
	}
	var failure *harness.EffectFailure
	if status == agentmodel.AgentInteractiveRunCancelled {
		value, err := harness.NewEffectFailure(harness.FailureClassCanceled, interactiveFailureCode(errorCode, "agent.interactive.cancelled"))
		if err != nil {
			return agentmodel.AgentInteractiveRun{}, fmt.Errorf("compile Interactive cancellation: %w", err)
		}
		failure = &value
	}
	return s.completeTerminal(ctx, run, status, result, failure)
}

func (s *InteractiveStateService) CompleteFailure(ctx context.Context, run agentmodel.AgentInteractiveRun, result map[string]any, failure harness.EffectFailure) (agentmodel.AgentInteractiveRun, error) {
	if !failure.Valid() || failure.Class() == harness.FailureClassCanceled || failure.Class() == harness.FailureClassUncertain {
		return agentmodel.AgentInteractiveRun{}, badRequest("agent.interactive.failure_class_invalid")
	}
	return s.completeTerminal(ctx, run, agentmodel.AgentInteractiveRunFailed, result, &failure)
}

func (s *InteractiveStateService) completeTerminal(ctx context.Context, run agentmodel.AgentInteractiveRun, status agentmodel.AgentInteractiveRunStatus, result map[string]any, failure *harness.EffectFailure) (agentmodel.AgentInteractiveRun, error) {
	if s == nil || s.repository == nil || run.Status != agentmodel.AgentInteractiveRunRunning || !status.Terminal() || status == agentmodel.AgentInteractiveRunHandedOff {
		return agentmodel.AgentInteractiveRun{}, conflict("agent.interactive.transition_invalid")
	}
	expected, now := run.Revision, s.now().UTC()
	run.Status, run.StructuredResult, run.ErrorCode = status, cloneTaskMap(result), ""
	if failure != nil {
		run.ErrorCode = failure.Code()
	}
	run.UpdatedAt, run.CompletedAt, run.Revision = now, &now, run.Revision+1
	if s.runtimeErr != nil {
		return agentmodel.AgentInteractiveRun{}, fmt.Errorf("initialize Interactive Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentInteractiveRun{}, unavailable("agent.interactive.run_runtime_unavailable")
	}
	if err := s.commitInteractiveTerminal(ctx, run, expected, failure); err != nil {
		return agentmodel.AgentInteractiveRun{}, err
	}
	s.addMetric(func(metrics *interactiveStateMetrics) {
		metrics.Completed++
		if elapsed := now.Sub(run.CreatedAt).Milliseconds(); elapsed > 0 {
			metrics.LatencyMilliseconds += uint64(elapsed)
		}
	})
	return run, nil
}

func (s *InteractiveStateService) HandoffTask(ctx context.Context, run agentmodel.AgentInteractiveRun, route agentpersistence.AgentInteractiveRoute, task agentmodel.AgentTaskRun) (agentmodel.AgentInteractiveRun, bool, error) {
	if s == nil || s.repository == nil || run.Status != agentmodel.AgentInteractiveRunRunning || route.RouteType != "agent_task" || strings.TrimSpace(route.TargetKey) != task.TaskKey || strings.TrimSpace(route.TargetVersion) != task.TaskVersion || strings.TrimSpace(route.IdempotencyKey) == "" {
		return agentmodel.AgentInteractiveRun{}, false, conflict("agent.interactive.handoff_invalid")
	}
	return agentmodel.AgentInteractiveRun{}, false, unavailable("agent.interactive.task_run_envelope_required")
}

func (s *InteractiveStateService) HandoffTaskRun(ctx context.Context, run agentmodel.AgentInteractiveRun, route agentpersistence.AgentInteractiveRoute, task agentmodel.AgentTaskRun, envelope harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error) {
	if s == nil || s.repository == nil || run.Status != agentmodel.AgentInteractiveRunRunning || route.RouteType != "agent_task" || strings.TrimSpace(route.TargetKey) != task.TaskKey || strings.TrimSpace(route.TargetVersion) != task.TaskVersion || strings.TrimSpace(route.IdempotencyKey) == "" {
		return agentmodel.AgentInteractiveRun{}, false, conflict("agent.interactive.handoff_invalid")
	}
	task.InteractiveRunID = run.ID
	if envelope.Validate() != nil || envelope.ID() != harness.RunID(task.ID) || envelope.Mode() != harness.RunModeTask {
		return agentmodel.AgentInteractiveRun{}, false, badRequest("agent.interactive.task_run_envelope_invalid")
	}
	run.RouteType, run.RoutedTargetKey, run.RoutedTargetVersion = route.RouteType, route.TargetKey, route.TargetVersion
	if s.runtimeErr != nil {
		return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("initialize Interactive Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentInteractiveRun{}, false, unavailable("agent.interactive.run_runtime_unavailable")
	}
	expected, now := run.Revision, s.now().UTC()
	run.Status, run.ProcessID, run.TaskRunID = agentmodel.AgentInteractiveRunHandedOff, task.ProcessID, task.ID
	run.UpdatedAt, run.CompletedAt, run.Revision = now, &now, run.Revision+1
	if err := s.commitInteractiveTaskHandoff(ctx, run, expected, task, envelope); err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	s.addMetric(func(metrics *interactiveStateMetrics) { metrics.HandedOff++ })
	return run, false, nil
}

func (s *InteractiveStateService) HandoffWorkflow(ctx context.Context, run agentmodel.AgentInteractiveRun, route agentpersistence.AgentInteractiveRoute, processID string) (agentmodel.AgentInteractiveRun, bool, error) {
	if s == nil || s.repository == nil || run.Status != agentmodel.AgentInteractiveRunRunning || route.RouteType != "workflow" || strings.TrimSpace(route.TargetKey) == "" || strings.TrimSpace(route.IdempotencyKey) == "" || strings.TrimSpace(processID) == "" {
		return agentmodel.AgentInteractiveRun{}, false, conflict("agent.interactive.handoff_invalid")
	}
	expected, now := run.Revision, s.now().UTC()
	run.Status, run.RouteType, run.RoutedTargetKey, run.RoutedTargetVersion = agentmodel.AgentInteractiveRunHandedOff, route.RouteType, route.TargetKey, route.TargetVersion
	run.ProcessID, run.UpdatedAt, run.CompletedAt, run.Revision = strings.TrimSpace(processID), now, &now, run.Revision+1
	if s.runtimeErr != nil {
		return agentmodel.AgentInteractiveRun{}, false, fmt.Errorf("initialize Interactive Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentInteractiveRun{}, false, unavailable("agent.interactive.run_runtime_unavailable")
	}
	if err := s.commitInteractiveTerminal(ctx, run, expected, nil); err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	s.addMetric(func(metrics *interactiveStateMetrics) { metrics.HandedOff++ })
	return run, false, nil
}

func (s *InteractiveStateService) RecordToolInvocation(ctx context.Context, run agentmodel.AgentInteractiveRun, evidence agentmodel.AgentTaskToolInvocationEvidence) (agentmodel.AgentInteractiveRun, error) {
	if s == nil || s.repository == nil || run.Status != agentmodel.AgentInteractiveRunRunning || strings.TrimSpace(evidence.Ref) == "" || strings.TrimSpace(evidence.Tool) == "" {
		return agentmodel.AgentInteractiveRun{}, conflict("agent.interactive.tool_evidence_invalid")
	}
	expected := run.Revision
	run.ToolCallCount++
	run.ToolInvocations = append(run.ToolInvocations, evidence)
	run.UpdatedAt, run.Revision = s.now().UTC(), run.Revision+1
	claim, err := interactiveRunClaimFromContext(ctx, run)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, err
	}
	if s.ports.execution == nil {
		return agentmodel.AgentInteractiveRun{}, unavailable("agent.interactive.execution_repository_unavailable")
	}
	updated, err := s.ports.execution.SaveClaimedInteractiveRun(ctx, run, expected, claim.Owner, claim.Fence)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, err
	}
	if !updated {
		return agentmodel.AgentInteractiveRun{}, conflict("agent.interactive.revision_conflict")
	}
	s.addMetric(func(metrics *interactiveStateMetrics) { metrics.ToolCalls++ })
	return run, nil
}

func (s *InteractiveStateService) ClaimInteractiveRun(ctx context.Context, tenantID, runID, owner string, leaseTTL time.Duration) (enterpriseinteractive.RunClaim, bool, error) {
	repository, ok := s.executionRepository()
	if !ok {
		return enterpriseinteractive.RunClaim{}, false, unavailable("agent.interactive.execution_repository_unavailable")
	}
	return repository.ClaimInteractiveRun(ctx, tenantID, runID, owner, s.now().UTC(), leaseTTL)
}

func (s *InteractiveStateService) ClaimNextInteractiveRun(ctx context.Context, owner string, leaseTTL time.Duration) (enterpriseinteractive.RunClaim, bool, error) {
	repository, ok := s.executionRepository()
	if !ok {
		return enterpriseinteractive.RunClaim{}, false, unavailable("agent.interactive.execution_repository_unavailable")
	}
	return repository.ClaimNextInteractiveRun(ctx, owner, s.now().UTC(), leaseTTL)
}

func (s *InteractiveStateService) HeartbeatInteractiveRun(ctx context.Context, claim enterpriseinteractive.RunClaim, leaseTTL time.Duration) (bool, error) {
	repository, ok := s.executionRepository()
	if !ok {
		return false, unavailable("agent.interactive.execution_repository_unavailable")
	}
	return repository.HeartbeatInteractiveRun(ctx, claim.Lease(), s.now().UTC(), leaseTTL)
}

func (s *InteractiveStateService) executionRepository() (enterpriseinteractive.ExecutionRepository, bool) {
	if s == nil || s.ports.execution == nil {
		return nil, false
	}
	return s.ports.execution, true
}

func (s *InteractiveStateService) ObservePermissionDenied(context.Context) {
	if s != nil {
		s.addMetric(func(metrics *interactiveStateMetrics) { metrics.PermissionDenied++ })
	}
}

func (s *InteractiveStateService) OpenMetrics(context.Context) string {
	metrics := s.metricsSnapshot()
	return fmt.Sprintf("# HELP domainry_agent_interactive_events Interactive Agent events by outcome.\n# TYPE domainry_agent_interactive_events counter\ndomainry_agent_interactive_events{event=\"created\"} %d\ndomainry_agent_interactive_events{event=\"completed\"} %d\ndomainry_agent_interactive_events{event=\"handoff\"} %d\ndomainry_agent_interactive_events{event=\"permission_denied\"} %d\ndomainry_agent_interactive_tool_calls_total %d\ndomainry_agent_interactive_latency_milliseconds_total %d\n", metrics.Created, metrics.Completed, metrics.HandedOff, metrics.PermissionDenied, metrics.ToolCalls, metrics.LatencyMilliseconds)
}

func (s *InteractiveStateService) addMetric(update func(*interactiveStateMetrics)) {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	update(&s.metrics)
}

func (s *InteractiveStateService) metricsSnapshot() interactiveStateMetrics {
	if s == nil {
		return interactiveStateMetrics{}
	}
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	return s.metrics
}

func interactiveAuthorizationStale(run agentmodel.AgentInteractiveRun, authority agentpersistence.AgentInteractiveAuthority) bool {
	stored, current := strings.TrimSpace(run.Authorization.AuthorizationRevision), strings.TrimSpace(authority.AuthorizationRevision)
	return stored != "" && current != "" && stored != current
}

var _ agentpersistence.AgentInteractiveStateService = (*InteractiveStateService)(nil)
