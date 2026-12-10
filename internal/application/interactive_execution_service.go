package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodulehost "github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/definition"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-foundation/entityid"
	"github.com/domainry/domainry-foundation/logging"
)

type InteractiveExecutionDependencies struct {
	State                agentpersistence.AgentInteractiveStateService
	Runner               agentsdk.InteractiveRunner
	Host                 agentmodulehost.InteractiveHost
	Audit                agentmodulehost.AuditHost
	Proposals            *ProposalService
	Now                  func() time.Time
	NewID                func() (string, error)
	WakeTask             func(context.Context, string, string)
	TaskModel            enterprisetask.ModelSnapshotProvider
	TaskHandlers         interface{ HarnessHandlerDigest() agentharness.Digest }
	ReleaseDigest        agentharness.Digest
	WorkerID             string
	LeaseTTL             time.Duration
	EffectResourceLimits execution.EffectResourceLimits
}

// InteractiveExecutionService owns the conversation execution use case.
// Runtime contributes authorization, tool and workflow capabilities only via
// InteractiveHost; it does not own this orchestration or its HTTP endpoint.
type InteractiveExecutionService struct {
	state         agentpersistence.AgentInteractiveStateService
	ports         interactiveExecutionPorts
	runner        agentsdk.InteractiveRunner
	host          agentmodulehost.InteractiveHost
	audit         agentmodulehost.AuditHost
	proposals     *ProposalService
	now           func() time.Time
	newID         func() (string, error)
	wakeTask      func(context.Context, string, string)
	runCompiler   *enterpriseinteractive.RunCompiler
	taskModel     enterprisetask.ModelSnapshotProvider
	taskHandlers  interface{ HarnessHandlerDigest() agentharness.Digest }
	taskCompiler  *enterprisetask.RunCompiler
	modelEffects  interactiveModelEffectExecutor
	effectLimits  execution.EffectResourceLimits
	handlerDigest agentharness.Digest
	releaseDigest agentharness.Digest
	modelErr      error
	runSource     *interactiveRunExecutionSourceAdapter
	sourceErr     error
}

type interactiveModelEffectExecutor interface {
	Run(context.Context, agentmodel.AgentInteractiveRun, enterpriseinteractive.ModelEffectRequest) (agentsdk.InteractiveResult, error)
}

type interactiveModelEffectCoordinator struct {
	state    agentpersistence.AgentInteractiveStateService
	sessions interactiveModelEffectSessionState
	runtime  *execution.EffectRuntime
}

type interactiveModelEffectSessionState interface {
	openInteractiveModelEffectSession(context.Context, agentmodel.AgentInteractiveRun) (*execution.RunSession, error)
}

type interactiveFailureState interface {
	CompleteFailure(context.Context, agentmodel.AgentInteractiveRun, map[string]any, agentharness.EffectFailure) (agentmodel.AgentInteractiveRun, error)
}

func NewInteractiveExecutionService(dependencies InteractiveExecutionDependencies) *InteractiveExecutionService {
	now := dependencies.Now
	if now == nil {
		now = time.Now
	}
	newID := dependencies.NewID
	if newID == nil {
		newID = newAgentExecutionID
	}
	ports := compileInteractiveExecutionPorts(dependencies.State)
	effectLimits := dependencies.EffectResourceLimits
	if !effectLimits.Valid() {
		effectLimits = execution.DefaultEffectResourceLimits()
	}
	service := &InteractiveExecutionService{
		state: dependencies.State, runner: dependencies.Runner, host: dependencies.Host, audit: dependencies.Audit, proposals: dependencies.Proposals,
		ports: ports,
		now:   now, newID: newID, wakeTask: dependencies.WakeTask, runCompiler: enterpriseinteractive.NewRunCompiler(), effectLimits: effectLimits,
		taskModel: dependencies.TaskModel, taskHandlers: dependencies.TaskHandlers, taskCompiler: enterprisetask.NewRunCompiler(),
	}
	service.releaseDigest = dependencies.ReleaseDigest
	if !service.releaseDigest.Valid() {
		if provider, ok := dependencies.TaskHandlers.(interface{ HarnessReleaseDigest() agentharness.Digest }); ok {
			service.releaseDigest = provider.HarnessReleaseDigest()
		}
	}
	if !service.releaseDigest.Valid() {
		service.releaseDigest = agentharness.DevelopmentReleaseDigest()
	}
	if service.taskHandlers == nil {
		service.taskHandlers, _ = dependencies.TaskModel.(interface{ HarnessHandlerDigest() agentharness.Digest })
	}
	if dependencies.Runner != nil && dependencies.Host != nil && dependencies.State != nil {
		var handler harnessports.EffectHandler
		handler, service.modelErr = enterpriseinteractive.NewModelEffectHandler(dependencies.Runner, interactiveModelEffectHost{service: service})
		if service.modelErr == nil {
			var registry *harnessports.EffectRegistry
			registry, service.modelErr = harnessports.NewEffectRegistry(handler)
			if service.modelErr == nil {
				var dispatcher *execution.EffectDispatcher
				dispatcher, service.modelErr = execution.NewEffectDispatcherWithResourceLimits(registry, effectLimits)
				if service.modelErr == nil {
					var runtime *execution.EffectRuntime
					runtime, service.modelErr = execution.NewEffectRuntime(dispatcher, 5*time.Second)
					if service.modelErr == nil {
						service.modelEffects = &interactiveModelEffectCoordinator{state: dependencies.State, sessions: ports.modelSessions, runtime: runtime}
						service.handlerDigest = runtime.SpecDigest()
					}
				}
			}
		}
	}
	leaseTTL := dependencies.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = 30 * time.Second
	}
	workerID := strings.TrimSpace(dependencies.WorkerID)
	if workerID == "" {
		workerID, service.sourceErr = entityid.New("iwrk")
	}
	if service.sourceErr == nil {
		state := ports.execution
		if state == nil {
			service.sourceErr = fmt.Errorf("Interactive state does not implement durable claim execution")
		} else {
			source := &interactiveRunExecutionSourceAdapter{service: service, state: state, workerID: workerID, leaseTTL: leaseTTL, waiters: map[string]map[chan struct{}]struct{}{}}
			source.validationErr = ports.validateRequired()
			source.validator = ports.runtimeValidation
			service.runSource = source
		}
	}
	return service
}

func (s *InteractiveExecutionService) ExecutionCapabilityDigest() agentharness.Digest {
	if s == nil {
		return ""
	}
	return s.ports.descriptor.Digest()
}

func (s *InteractiveExecutionService) ValidateExecutionCapabilities() error {
	if s == nil {
		return fmt.Errorf("Interactive execution service is unavailable")
	}
	return s.ports.validateRequired()
}

func (s *InteractiveExecutionService) ResolveContext(ctx context.Context, request agentmodulehost.InteractiveContextRequest) (agentsdk.GlobalContext, error) {
	if s == nil || s.host == nil {
		return agentsdk.GlobalContext{}, unavailable("agent.interactive.context_unavailable")
	}
	return s.host.ResolveInteractiveContext(ctx, request)
}

type InteractiveExecutionRequest struct {
	SessionID      string
	IdempotencyKey string
	Message        string
	Context        agentsdk.GlobalContext
	Principal      agentmodulehost.Principal
}

type InteractiveExecutionResult struct {
	Run    agentmodel.AgentInteractiveRun `json:"run"`
	Result agentsdk.InteractiveResult     `json:"result"`
}

type interactiveToolInvocationResult struct {
	agentmodulehost.InteractiveToolInvocationResult
	CallRef   string
	CostUnits int
}

func (s *InteractiveExecutionService) Execute(ctx context.Context, request InteractiveExecutionRequest) (InteractiveExecutionResult, error) {
	if s == nil || s.state == nil || s.runner == nil || s.host == nil {
		return InteractiveExecutionResult{}, unavailable("agent.interactive.runner_unavailable")
	}
	if s.modelErr != nil {
		return InteractiveExecutionResult{}, fmt.Errorf("initialize Interactive Model Effect Runtime: %w", s.modelErr)
	}
	if s.modelEffects == nil {
		return InteractiveExecutionResult{}, unavailable("agent.interactive.model_effect_runtime_unavailable")
	}
	if s.sourceErr != nil {
		return InteractiveExecutionResult{}, fmt.Errorf("initialize Interactive Run execution source: %w", s.sourceErr)
	}
	if s.runSource == nil {
		return InteractiveExecutionResult{}, unavailable("agent.interactive.execution_source_unavailable")
	}
	request.Message, request.IdempotencyKey = strings.TrimSpace(request.Message), strings.TrimSpace(request.IdempotencyKey)
	if request.Message == "" || request.IdempotencyKey == "" || !request.Principal.Known {
		return InteractiveExecutionResult{}, badRequest("agent.interactive.request_invalid")
	}
	authorized, err := s.host.AuthorizeInteractive(ctx, agentmodulehost.InteractiveAuthorizationRequest{Context: request.Context, Principal: request.Principal})
	if err != nil {
		s.state.ObservePermissionDenied(ctx)
		if errorClass(err, "") == "forbidden" {
			s.appendPermissionDeniedAudit(ctx, request.Principal, "", request.Context, "authorization", interactiveExecutionErrorCode(err, "agent.authorization.denied"))
		}
		return InteractiveExecutionResult{}, err
	}
	authority := interactiveAuthority(authorized.Principal)
	runID, err := interactiveHarnessRunID(authority, request.SessionID, request.IdempotencyKey)
	if err != nil {
		return InteractiveExecutionResult{}, err
	}
	envelope, err := s.compileInteractiveRunEnvelope(ctx, runID, request, authorized)
	if err != nil {
		return InteractiveExecutionResult{}, err
	}
	admission, ok := s.state.(interactiveRunAdmissionState)
	if !ok {
		return InteractiveExecutionResult{}, unavailable("agent.interactive.run_admission_unavailable")
	}
	waiter, unregister := s.runSource.registerWaiter(string(runID))
	defer unregister()
	run, replayed, err := admission.CreateInteractiveRun(ctx, agentmodel.AgentInteractiveRun{
		ID:        string(runID),
		SessionID: request.SessionID, EntrypointKey: authorized.Context.EntrypointKey,
		AgentKey: authorized.Context.AgentKey, Context: authorized.Context,
		IdempotencyKey: request.IdempotencyKey,
	}, authority, envelope)
	if err != nil {
		return InteractiveExecutionResult{}, err
	}
	if replayed && run.Status.Terminal() {
		return restoredInteractiveExecution(run), nil
	}
	result, claimed, err := s.runSource.executeExact(ctx, RunExecutionLocator{Source: interactiveRunExecutionSource, TenantID: run.TenantID, RunID: run.ID})
	if claimed || err != nil {
		return result, err
	}
	select {
	case <-ctx.Done():
		return InteractiveExecutionResult{}, ctx.Err()
	case <-waiter:
	}
	current, found, err := s.state.Get(ctx, run.ID, authority)
	if err != nil {
		return InteractiveExecutionResult{}, fmt.Errorf("reload concurrently executed Interactive Run %q: %w", run.ID, err)
	}
	if !found {
		return InteractiveExecutionResult{}, notFound("agent.interactive.run_not_found")
	}
	if !current.Status.Terminal() {
		return InteractiveExecutionResult{}, unavailable("agent.interactive.execution_incomplete")
	}
	return restoredInteractiveExecution(current), nil
}

func (s *InteractiveExecutionService) executeClaimedInteractive(ctx context.Context, claim enterpriseinteractive.RunClaim, spec enterpriseinteractive.RunExecutionSpec) (InteractiveExecutionResult, error) {
	run, envelope := claim.Run, claim.Envelope
	principal := agentmodulehost.Principal{
		Known: true, TenantID: run.TenantID, UserID: run.UserID, RoleKey: run.RoleKey,
		AuthorizationRevision: spec.AuthorizationRevision, AuthorizedActionKey: spec.AuthorizedActionKey,
	}
	authorized, err := s.host.AuthorizeInteractive(ctx, agentmodulehost.InteractiveAuthorizationRequest{Context: spec.Context, Principal: principal})
	if err != nil {
		return s.fail(ctx, run, agentsdk.InteractiveResult{RunID: run.ID}, err)
	}
	currentEnvelope, err := s.runCompiler.Compile(enterpriseinteractive.RunCompileRequest{
		RunID: envelope.ID(), SessionID: spec.SessionID, IdempotencyKey: spec.IdempotencyKey, Message: spec.Message,
		Authorization: authorized, Model: spec.Model, HandlerDigest: s.HarnessHandlerDigest(), ReleaseDigest: s.HarnessReleaseDigest(),
	})
	if err != nil {
		return s.fail(ctx, run, agentsdk.InteractiveResult{RunID: run.ID}, fmt.Errorf("recompile claimed Interactive Run authorization: %w", err))
	}
	if !envelope.Equal(currentEnvelope) {
		return s.fail(ctx, run, agentsdk.InteractiveResult{RunID: run.ID}, conflict("agent.interactive.authorization_changed"))
	}
	authority := interactiveAuthority(authorized.Principal)
	limits := spec.ExecutionLimits
	timeout := time.Duration(limits.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	workCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	modelRequest := agentsdk.InteractiveRequest{
		RunID: run.ID, SessionID: spec.SessionID, Context: spec.Context,
		Message: spec.Message, Candidates: append([]agentsdk.RouteCandidate(nil), spec.Candidates...),
		ReadableFields: append([]string(nil), spec.ReadableFields...),
		OutputSchema:   cloneTaskMap(spec.OutputSchema),
		IdempotencyKey: spec.IdempotencyKey, MaxSteps: limits.MaxSteps,
		MaxToolCalls: limits.MaxToolCalls, Deadline: run.CreatedAt.UTC().Add(timeout),
	}
	result, runErr := s.modelEffects.Run(workCtx, run, enterpriseinteractive.ModelEffectRequest{
		RunID: run.ID,
		Authority: enterpriseinteractive.ModelEffectAuthority{
			TenantID: authority.TenantID, UserID: authority.UserID, RoleKey: authority.RoleKey,
			AuthorizationRevision: authority.AuthorizationRevision, ActionKey: strings.TrimSpace(authorized.Principal.AuthorizedActionKey),
		},
		Model: envelope.Spec().Model(), TimeoutSeconds: int(timeout / time.Second), Request: modelRequest,
	})
	if runErr != nil {
		if errors.Is(runErr, context.DeadlineExceeded) || errors.Is(workCtx.Err(), context.DeadlineExceeded) {
			runErr = errors.Join(context.DeadlineExceeded, unavailable("agent.interactive.timeout"))
		}
		return s.fail(ctx, run, result, runErr)
	}
	result.RunID = run.ID
	run.ExternalRunID, run.Model, run.Usage = strings.TrimSpace(result.ExternalRunID), strings.TrimSpace(result.Model), cloneTaskMap(result.Usage)
	if result.Route != nil {
		route, routeErr := ValidateInteractiveRoute(*result.Route, authorized.Candidates)
		if routeErr != nil {
			return s.fail(ctx, run, result, routeErr)
		}
		result.Route = &route
		switch route.RouteType {
		case agentsdk.AgentRouteTask:
			return s.handoffTask(ctx, run, result, route, authorized)
		case agentsdk.AgentRouteWorkflow:
			return s.handoffWorkflow(ctx, run, result, route, authorized.Principal)
		case agentsdk.AgentRouteInteractiveQuery, agentsdk.AgentRouteProposal:
			updated, invocation, toolErr := s.invokeTool(ctx, run, route, authorized)
			if toolErr != nil {
				return s.fail(ctx, run, result, toolErr)
			}
			run = updated
			result.Structured = map[string]any{
				"tool": invocation.Tool, "status": invocation.Status, "output": invocation.Output,
				"proposal": invocation.Proposal, "call_ref": invocation.CallRef,
			}
		}
	}
	completed, err := s.state.Complete(ctx, run, agentmodel.AgentInteractiveRunCompleted, result.Structured, "")
	if err == nil && interactiveStructuredAccessDenied(result.Structured) {
		s.state.ObservePermissionDenied(ctx)
		s.appendPermissionDeniedAudit(ctx, authorized.Principal, completed.ID, completed.Context, "agent_response", "agent.interactive.access_denied")
	}
	return InteractiveExecutionResult{Run: completed, Result: result}, err
}

type interactiveModelEffectHost struct{ service *InteractiveExecutionService }

func (host interactiveModelEffectHost) AuthorizeInteractiveModelEffect(ctx context.Context, request enterpriseinteractive.ModelEffectRequest) error {
	service := host.service
	if service == nil || service.state == nil || service.host == nil {
		return unavailable("agent.interactive.model_effect_authorization_unavailable")
	}
	authority := agentpersistence.AgentInteractiveAuthority{
		Known: true, TenantID: request.Authority.TenantID, UserID: request.Authority.UserID,
		RoleKey: request.Authority.RoleKey, AuthorizationRevision: request.Authority.AuthorizationRevision,
	}
	run, found, err := service.state.Get(ctx, request.RunID, authority)
	if err != nil {
		return fmt.Errorf("load Interactive Model Effect run: %w", err)
	}
	if !found || run.Status != agentmodel.AgentInteractiveRunRunning {
		return conflict("agent.interactive.model_effect_run_changed")
	}
	principal := agentmodulehost.Principal{
		Known: true, TenantID: request.Authority.TenantID, UserID: request.Authority.UserID,
		RoleKey: request.Authority.RoleKey, AuthorizationRevision: request.Authority.AuthorizationRevision,
		AuthorizedActionKey: request.Authority.ActionKey,
	}
	authorized, err := service.host.AuthorizeInteractive(ctx, agentmodulehost.InteractiveAuthorizationRequest{Context: request.Request.Context, Principal: principal})
	if err != nil {
		return err
	}
	if strings.TrimSpace(authorized.Principal.AuthorizedActionKey) != request.Authority.ActionKey ||
		interactiveTimeoutSeconds(authorized.Agent.ExecutionLimits.TimeoutSeconds) != request.TimeoutSeconds {
		return conflict("agent.interactive.model_effect_authorization_changed")
	}
	current := agentsdk.InteractiveRequest{
		RunID: run.ID, SessionID: run.SessionID, Context: authorized.Context, Message: request.Request.Message,
		Candidates:     append([]agentsdk.RouteCandidate(nil), authorized.Candidates...),
		ReadableFields: append([]string(nil), authorized.ReadableFields...), OutputSchema: cloneTaskMap(authorized.Agent.InteractiveOutputSchema),
		IdempotencyKey: run.IdempotencyKey, MaxSteps: authorized.Agent.ExecutionLimits.MaxSteps,
		MaxToolCalls: authorized.Agent.ExecutionLimits.MaxToolCalls, Deadline: request.Request.Deadline,
	}
	want, err := stableHash(request.Request)
	if err != nil {
		return fmt.Errorf("hash frozen Interactive Model request: %w", err)
	}
	got, err := stableHash(current)
	if err != nil {
		return fmt.Errorf("hash current Interactive Model authorization: %w", err)
	}
	if got != want {
		return conflict("agent.interactive.model_effect_authorization_changed")
	}
	return nil
}

func (coordinator *interactiveModelEffectCoordinator) Run(ctx context.Context, run agentmodel.AgentInteractiveRun, request enterpriseinteractive.ModelEffectRequest) (agentsdk.InteractiveResult, error) {
	if coordinator == nil || coordinator.state == nil || coordinator.runtime == nil {
		return agentsdk.InteractiveResult{}, unavailable("agent.interactive.model_effect_runtime_unavailable")
	}
	sessions := coordinator.sessions
	if sessions == nil {
		return agentsdk.InteractiveResult{}, unavailable("agent.interactive.model_effect_session_unavailable")
	}
	session, err := sessions.openInteractiveModelEffectSession(ctx, run)
	if err != nil {
		return agentsdk.InteractiveResult{}, err
	}
	kernelAttempt := session.State().AttemptNumber()
	if kernelAttempt == 0 {
		return agentsdk.InteractiveResult{}, fmt.Errorf("Interactive Model Effect Kernel attempt is unavailable")
	}
	request.RunAttempt, request.ModelAttempt = int(kernelAttempt), 1
	effect, err := enterpriseinteractive.NewModelEffectRequest(
		agentharness.EffectID(fmt.Sprintf("interactive-model:%d", kernelAttempt)), run.IdempotencyKey+fmt.Sprintf(":model:%d", kernelAttempt), request,
	)
	if err != nil {
		return agentsdk.InteractiveResult{}, fmt.Errorf("compile Interactive Model Effect: %w", err)
	}
	batch, err := coordinator.runtime.RunBatch(ctx, session, []agentharness.EffectRequest{effect}, execution.EffectDecisionParticipants{})
	if errors.Is(err, execution.ErrEffectAlreadySettled) {
		return decodeSettledInteractiveModelEffect(session.State(), effect.ID)
	}
	if err != nil {
		return agentsdk.InteractiveResult{}, err
	}
	outcomes := batch.ExecutionOutcomes()
	if len(outcomes) != 1 || outcomes[0].Index != 0 || outcomes[0].EffectID != effect.ID {
		return agentsdk.InteractiveResult{}, fmt.Errorf("Interactive Model Effect outcome mapping is invalid")
	}
	if outcomes[0].Err != nil {
		return agentsdk.InteractiveResult{}, outcomes[0].Err
	}
	return enterpriseinteractive.DecodeModelEffectResult(outcomes[0].Result)
}

func decodeSettledInteractiveModelEffect(state agentharness.State, effectID agentharness.EffectID) (agentsdk.InteractiveResult, error) {
	for _, effect := range state.Effects() {
		if effect.ID() != effectID {
			continue
		}
		if effect.State() != agentharness.EffectStateSucceeded || effect.Receipt() == nil {
			if failure := effect.Failure(); failure != nil {
				outcome := agentharness.EffectOutcomeFailed
				switch effect.State() {
				case agentharness.EffectStateCancelled:
					outcome = agentharness.EffectOutcomeCancelled
				case agentharness.EffectStateUncertain:
					outcome = agentharness.EffectOutcomeUncertain
				}
				cause := fmt.Errorf("Interactive Model Effect %q settled as %s", effectID, effect.State())
				classified, err := harnessports.NewClassifiedEffectError(outcome, *failure, cause)
				if err != nil {
					return agentsdk.InteractiveResult{}, errors.Join(cause, err)
				}
				return agentsdk.InteractiveResult{}, classified
			}
			return agentsdk.InteractiveResult{}, fmt.Errorf("Interactive Model Effect %q settled as %s", effectID, effect.State())
		}
		result, err := harnessports.NewEffectResultFromReceipt(*effect.Receipt())
		if err != nil {
			return agentsdk.InteractiveResult{}, fmt.Errorf("restore Interactive Model Effect %q result: %w", effectID, err)
		}
		return enterpriseinteractive.DecodeModelEffectResult(result)
	}
	return agentsdk.InteractiveResult{}, fmt.Errorf("settled Interactive Model Effect %q is missing", effectID)
}

func interactiveTimeoutSeconds(value int) int {
	if value <= 0 {
		return 60
	}
	return value
}

func interactiveStructuredAccessDenied(structured map[string]any) bool {
	decision, ok := structured["access_decision"].(string)
	return ok && strings.TrimSpace(decision) == "denied"
}

func (s *InteractiveExecutionService) appendPermissionDeniedAudit(ctx context.Context, principal agentmodulehost.Principal, runID string, global agentsdk.GlobalContext, source, code string) {
	if s == nil || s.audit == nil || !principal.Known {
		return
	}
	objectKey, recordID := "agent_interactive_run", strings.TrimSpace(runID)
	if recordID == "" {
		objectKey, recordID = "agent_entrypoint", strings.TrimSpace(global.EntrypointKey)
	}
	metadata := map[string]any{
		"decision": "denied", "source": strings.TrimSpace(source), "error_code": strings.TrimSpace(code),
		"entrypoint_key": strings.TrimSpace(global.EntrypointKey), "route_key": strings.TrimSpace(global.RouteKey),
	}
	if value := strings.TrimSpace(global.ObjectKey); value != "" {
		metadata["context_object_key"] = value
	}
	if value := strings.TrimSpace(global.ContextRevision); value != "" {
		metadata["context_revision"] = value
	}
	if err := s.audit.AppendAgentAudit(ctx, agentmodulehost.AuditRequest{
		Event: "agent.permission_denied", ObjectKey: objectKey, RecordID: recordID,
		Summary: "Agent denied an interactive access request", Principal: principal, Metadata: metadata,
	}); err != nil {
		logging.RecordFailure(ctx, "agent_audit_append_failed", err, logging.Failure{Stage: "interactive_permission_audit_append", Dependency: "audit"})
	}
}

func (s *InteractiveExecutionService) handoffTask(ctx context.Context, run agentmodel.AgentInteractiveRun, result agentsdk.InteractiveResult, route agentsdk.RouteResult, authorized agentmodulehost.InteractiveAuthorization) (InteractiveExecutionResult, error) {
	authorization, err := s.host.AuthorizeInteractiveTask(ctx, agentmodulehost.InteractiveTaskAuthorizationRequest{
		Principal: authorized.Principal, TaskKey: route.TargetKey, TaskVersion: route.TargetVersion,
	})
	if err != nil {
		return s.fail(ctx, run, result, err)
	}
	now := s.now().UTC()
	taskID, err := s.newID()
	if err != nil {
		return s.fail(ctx, run, result, fmt.Errorf("generate Agent task run ID: %w", err))
	}
	maxAttempts := 1
	task := agentmodel.AgentTaskRun{
		ID: taskID, TenantID: run.TenantID, InteractiveRunID: run.ID,
		TaskKey: authorization.Task.Key, TaskVersion: authorization.Task.Version,
		Status: agentmodel.AgentTaskRunPending, Identity: authorization.Identity, Input: cloneTaskMap(route.Input),
		MaxAttempts: maxAttempts, TimeoutSeconds: authorization.Task.ExecutionLimits.TimeoutSeconds,
		MaxToolCalls: agentTaskMaxToolCalls(authorization.Task.ExecutionLimits.MaxToolCalls), MaxCostUnits: execution.TaskCostBudgetUnits(authorization.Task.ExecutionLimits.CostBudget),
		IdempotencyKey: run.ID + ":" + route.IdempotencyKey,
		Evidence: agentmodel.AgentTaskExecutionEvidence{
			TaskVersion: authorization.Task.Version, AgentKey: authorization.Task.AgentKey,
			Authorization: []agentmodel.AgentAuthorizationEvidence{authorization.Evidence},
		},
		CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	if !task.ValidForCreate() {
		return s.fail(ctx, run, result, badRequest("agent.task.dispatch_invalid"))
	}
	if s.taskModel == nil || s.taskCompiler == nil {
		return s.fail(ctx, run, result, unavailable("agent.task.model_snapshot_unavailable"))
	}
	model, err := s.taskModel.TaskModelSnapshot(ctx)
	if err != nil {
		return s.fail(ctx, run, result, fmt.Errorf("describe Interactive Task Model snapshot: %w", err))
	}
	supervision, err := agentharness.NewSupervisionPolicy(agentharness.JoinPolicyFailFast, 2, 1, 1, int64(task.MaxCostUnits))
	if err != nil {
		return s.fail(ctx, run, result, fmt.Errorf("compile Interactive Task supervision policy: %w", err))
	}
	if s.taskHandlers == nil || !s.taskHandlers.HarnessHandlerDigest().Valid() {
		return s.fail(ctx, run, result, unavailable("agent.task.harness_handler_registry_unavailable"))
	}
	taskEnvelope, err := s.taskCompiler.Compile(enterprisetask.RunCompileRequest{Task: agentsdk.TaskRequest{
		TaskRunID: task.ID, TenantID: task.TenantID, Task: authorization.Task, Identity: authorization.Identity, Input: cloneTaskMap(route.Input),
		AllowedObjects: append([]string(nil), authorization.Evidence.AllowedObjects...), AllowedActions: append([]string(nil), authorization.Evidence.AllowedActions...),
		AllowedOutcomes: append([]string(nil), authorization.Evidence.AllowedOutcomes...), AllowedTools: append([]string(nil), authorization.Evidence.AllowedTools...),
		IdempotencyKey: task.IdempotencyKey, MaxAttempts: task.MaxAttempts,
	}, Model: model, HandlerDigest: s.taskHandlers.HarnessHandlerDigest(), ReleaseDigest: s.taskReleaseDigest(), Parent: &agentharness.RunReference{
		Kind:               agentharness.RunRelationSupervised,
		Namespace:          enterpriseinteractive.RunNamespace,
		ScopeKey:           enterpriseinteractive.RunScopeKey(run.TenantID),
		RunID:              agentharness.RunID(run.ID),
		EffectID:           agentharness.EffectID("interactive-task-handoff:" + route.IdempotencyKey),
		DelegatedCostUnits: int64(task.MaxCostUnits),
		Supervision:        &supervision,
	}})
	if err != nil {
		return s.fail(ctx, run, result, fmt.Errorf("compile Interactive Task Run: %w", err))
	}
	admission, ok := s.state.(interactiveTaskRunAdmissionState)
	if !ok {
		return s.fail(ctx, run, result, unavailable("agent.interactive.task_run_admission_unavailable"))
	}
	handedOff, _, err := admission.HandoffTaskRun(ctx, run, interactiveRoute(route), task, taskEnvelope)
	if err != nil {
		return InteractiveExecutionResult{}, err
	}
	if s.wakeTask != nil {
		s.wakeTask(ctx, task.TenantID, task.ID)
	}
	result.Status = "handed_off"
	result.Handoff = &agentsdk.InteractiveAgentHandoff{
		ContractVersion: agentsdk.InteractiveHandoffContractVersion, RouteType: route.RouteType,
		TargetKey: route.TargetKey, Input: cloneTaskMap(route.Input), IdempotencyKey: route.IdempotencyKey,
		TaskRunID: handedOff.TaskRunID,
	}
	return InteractiveExecutionResult{Run: handedOff, Result: result}, nil
}

func (s *InteractiveExecutionService) handoffWorkflow(ctx context.Context, run agentmodel.AgentInteractiveRun, result agentsdk.InteractiveResult, route agentsdk.RouteResult, principal agentmodulehost.Principal) (InteractiveExecutionResult, error) {
	processID, err := s.host.StartInteractiveWorkflow(ctx, agentmodulehost.InteractiveWorkflowHandoffRequest{
		WorkflowKey: route.TargetKey, Input: cloneTaskMap(route.Input), InteractiveID: run.ID,
		IdempotencyKey: route.IdempotencyKey, Principal: principal,
	})
	if err != nil {
		return s.fail(ctx, run, result, err)
	}
	handedOff, _, err := s.state.HandoffWorkflow(ctx, run, interactiveRoute(route), processID)
	if err != nil {
		return InteractiveExecutionResult{}, err
	}
	result.Status = "handed_off"
	result.Handoff = &agentsdk.InteractiveAgentHandoff{
		ContractVersion: agentsdk.InteractiveHandoffContractVersion, RouteType: route.RouteType,
		TargetKey: route.TargetKey, Input: cloneTaskMap(route.Input), IdempotencyKey: route.IdempotencyKey,
		ProcessID: processID,
	}
	return InteractiveExecutionResult{Run: handedOff, Result: result}, nil
}

func (s *InteractiveExecutionService) invokeTool(ctx context.Context, run agentmodel.AgentInteractiveRun, route agentsdk.RouteResult, authorized agentmodulehost.InteractiveAuthorization) (agentmodel.AgentInteractiveRun, interactiveToolInvocationResult, error) {
	tool := strings.TrimSpace(fmt.Sprint(route.Input["tool"]))
	if route.RouteType == agentsdk.AgentRouteProposal {
		tool = agentsdk.AgentToolInvokeAction
	}
	costUnits := definition.TaskToolCostUnits(tool)
	usedCost := int64(0)
	for _, invocation := range run.ToolInvocations {
		var err error
		usedCost, err = agentharness.AddBudgetValue(usedCost, int64(invocation.CostUnits), agentharness.BudgetDimensionCostUnits)
		if err != nil {
			return agentmodel.AgentInteractiveRun{}, interactiveToolInvocationResult{}, sdkError("conflict", "agent.task.cost_budget_exceeded")
		}
	}
	policy, err := agentharness.NewToolBudgetPolicy(int64(agentTaskMaxToolCalls(authorized.Agent.ExecutionLimits.MaxToolCalls)), int64(execution.TaskCostBudgetUnits(authorized.Agent.ExecutionLimits.CostBudget)))
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveToolInvocationResult{}, fmt.Errorf("compile Interactive tool budget: %w", err)
	}
	used, err := agentharness.NewToolBudgetUsage(int64(run.ToolCallCount), usedCost)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveToolInvocationResult{}, fmt.Errorf("compile Interactive tool usage: %w", err)
	}
	charge, err := agentharness.NewToolBudgetUsage(1, int64(costUnits))
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveToolInvocationResult{}, fmt.Errorf("compile Interactive tool charge: %w", err)
	}
	_, err = policy.Reserve(used, charge)
	var exceeded *agentharness.BudgetExceededError
	if errors.As(err, &exceeded) && exceeded.Dimension == agentharness.BudgetDimensionToolCalls {
		return agentmodel.AgentInteractiveRun{}, interactiveToolInvocationResult{}, sdkError("conflict", "agent.task.tool_call_limit")
	}
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveToolInvocationResult{}, sdkError("conflict", "agent.task.cost_budget_exceeded")
	}
	started := s.now().UTC()
	hostResult, err := s.host.InvokeInteractiveTool(ctx, agentmodulehost.InteractiveToolInvocationRequest{
		Context: run.Context, Principal: authorized.Principal, RunID: run.ID, SessionID: run.SessionID,
		EntrypointKey: run.EntrypointKey, RouteKey: run.RouteKey,
		Route: route, IdempotencyKey: route.IdempotencyKey,
	})
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, interactiveToolInvocationResult{InteractiveToolInvocationResult: hostResult}, err
	}
	invocation := interactiveToolInvocationResult{InteractiveToolInvocationResult: hostResult, CallRef: fmt.Sprintf("agent_interactive_tool_%s_%d", run.ID, run.ToolCallCount+1), CostUnits: costUnits}
	invocation.Tool = tool
	if invocation.Status == "proposal_required" {
		if s.proposals == nil {
			return agentmodel.AgentInteractiveRun{}, invocation, unavailable("agent.tool.proposal_unavailable")
		}
		proposal, proposalErr := s.proposals.CreateHostDraft(ctx, invocation.Proposal, authorized.Principal)
		if proposalErr != nil {
			return agentmodel.AgentInteractiveRun{}, invocation, proposalErr
		}
		invocation.Proposal = proposal
	}
	finished := s.now().UTC()
	inputHash, err := stableHash(route.Input)
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, invocation, fmt.Errorf("hash Interactive Tool input: %w", err)
	}
	outputHash, err := stableHash(map[string]any{"output": invocation.Output, "proposal": invocation.Proposal})
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, invocation, fmt.Errorf("hash Interactive Tool output: %w", err)
	}
	evidence := agentmodel.AgentTaskToolInvocationEvidence{
		Ref: invocation.CallRef, Tool: invocation.Tool, Status: invocation.Status,
		InputHash: inputHash, OutputHash: outputHash,
		Authorization: invocation.Authorization, StartedAt: started, FinishedAt: &finished,
		DurationMilliseconds: finished.Sub(started).Milliseconds(), CostUnits: invocation.CostUnits,
	}
	updated, err := s.state.RecordToolInvocation(ctx, run, evidence)
	return updated, invocation, err
}

func (s *InteractiveExecutionService) fail(ctx context.Context, run agentmodel.AgentInteractiveRun, result agentsdk.InteractiveResult, cause error) (InteractiveExecutionResult, error) {
	state := s.ports.failures
	if state == nil {
		return InteractiveExecutionResult{}, errors.Join(cause, unavailable("agent.interactive.failure_state_unavailable"))
	}
	failure, failureErr := agentharness.NewEffectFailure(
		failureClassFromCause(cause, agentharness.FailureClassTerminal),
		interactiveExecutionErrorCode(cause, "agent.interactive.failed"),
	)
	if failureErr != nil {
		return InteractiveExecutionResult{}, errors.Join(cause, fmt.Errorf("compile Interactive failure: %w", failureErr))
	}
	failed, err := state.CompleteFailure(ctx, run, nil, failure)
	if err != nil {
		return InteractiveExecutionResult{}, errors.Join(cause, err)
	}
	return InteractiveExecutionResult{Run: failed, Result: result}, cause
}

func restoredInteractiveExecution(run agentmodel.AgentInteractiveRun) InteractiveExecutionResult {
	result := agentsdk.InteractiveResult{RunID: run.ID, Status: string(run.Status), Structured: cloneTaskMap(run.StructuredResult)}
	if run.Status == agentmodel.AgentInteractiveRunHandedOff {
		result.Handoff = &agentsdk.InteractiveAgentHandoff{
			ContractVersion: agentsdk.InteractiveHandoffContractVersion, RouteType: run.RouteType,
			TargetKey: run.RoutedTargetKey, IdempotencyKey: run.IdempotencyKey,
			ProcessID: run.ProcessID, TaskRunID: run.TaskRunID,
		}
	}
	return InteractiveExecutionResult{Run: run, Result: result}
}

func interactiveAuthority(principal agentmodulehost.Principal) agentpersistence.AgentInteractiveAuthority {
	return agentpersistence.AgentInteractiveAuthority{
		Known: principal.Known, TenantID: strings.TrimSpace(principal.TenantID),
		UserID: strings.TrimSpace(principal.UserID), RoleKey: strings.TrimSpace(principal.RoleKey),
		AuthorizationRevision: strings.TrimSpace(principal.AuthorizationRevision),
	}
}

func interactiveRoute(route agentsdk.RouteResult) agentpersistence.AgentInteractiveRoute {
	return agentpersistence.AgentInteractiveRoute{
		RouteType: strings.TrimSpace(route.RouteType), TargetKey: strings.TrimSpace(route.TargetKey),
		TargetVersion: strings.TrimSpace(route.TargetVersion), IdempotencyKey: strings.TrimSpace(route.IdempotencyKey),
	}
}

func interactiveExecutionErrorCode(err error, fallback string) string {
	if err == nil {
		return strings.TrimSpace(fallback)
	}
	if coded, ok := err.(interface{ ErrorCode() string }); ok {
		if code := strings.TrimSpace(coded.ErrorCode()); code != "" {
			return code
		}
	}
	var sdkErr *agentsdk.Error
	if errors.As(err, &sdkErr) && strings.TrimSpace(sdkErr.Code) != "" {
		return strings.TrimSpace(sdkErr.Code)
	}
	return strings.TrimSpace(fallback)
}

func newAgentExecutionID() (string, error) {
	return entityid.New("trun")
}
