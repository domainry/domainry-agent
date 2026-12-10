package application

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	workerplatform "github.com/domainry/domainry-foundation/worker"
)

const (
	conversationRunExecutionSource  = "conversation"
	taskRunExecutionSource          = "task"
	interactiveRunExecutionSource   = "interactive"
	childSupervisionExecutionSource = "supervision"
)

type ChildControlProcessor interface {
	ProcessNextChildControls(context.Context) (bool, error)
}

type childSupervisionRunExecutionSource struct {
	supervisor *agentexecution.ChildSupervisor
	controls   ChildControlProcessor
}

func NewChildSupervisionRunExecutionSource(supervisor *agentexecution.ChildSupervisor, controls ChildControlProcessor) RunExecutionSource {
	return &childSupervisionRunExecutionSource{supervisor: supervisor, controls: controls}
}

func (*childSupervisionRunExecutionSource) Name() string { return childSupervisionExecutionSource }

func (source *childSupervisionRunExecutionSource) Recover(ctx context.Context) (workerplatform.TickResult, error) {
	return source.process(ctx)
}

func (source *childSupervisionRunExecutionSource) Execute(ctx context.Context, _ RunExecutionLocator) (workerplatform.TickResult, error) {
	return source.process(ctx)
}

func (source *childSupervisionRunExecutionSource) process(ctx context.Context) (workerplatform.TickResult, error) {
	if source == nil || source.supervisor == nil || source.controls == nil {
		return workerplatform.TickResult{}, fmt.Errorf("durable child supervisor is unavailable")
	}
	controlled, err := source.controls.ProcessNextChildControls(ctx)
	if err != nil {
		return workerplatform.TickResult{}, err
	}
	if controlled {
		return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, nil
	}
	worked, err := source.supervisor.ProcessNext(ctx)
	if err != nil {
		return workerplatform.TickResult{}, err
	}
	if !worked {
		return workerplatform.TickResult{}, nil
	}
	return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, nil
}

type conversationRunExecutionSourceAdapter struct {
	service       *ConversationService
	validator     activeHarnessRuntimeValidator
	validationErr error
	claimGate     chan struct{}
}

func NewConversationRunExecutionSource(service *ConversationService) RunExecutionSource {
	source := &conversationRunExecutionSourceAdapter{service: service, claimGate: make(chan struct{}, 1)}
	if service == nil || service.repo == nil {
		source.validationErr = fmt.Errorf("Conversation repository is unavailable")
		return source
	}
	validator := service.repositoryCapabilities().core.runtimeValidator
	if validator == nil {
		source.validationErr = fmt.Errorf("Conversation repository does not validate active Harness Runtime snapshots")
		return source
	}
	source.validator = validator
	return source
}

func (*conversationRunExecutionSourceAdapter) Name() string { return conversationRunExecutionSource }

func (source *conversationRunExecutionSourceAdapter) BindRunExecutionWake(wake func(RunExecutionLocator)) error {
	if source == nil || source.service == nil || wake == nil {
		return fmt.Errorf("Conversation Run execution wake binding is incomplete")
	}
	return source.service.bindRunExecutionWake(wake)
}

func (source *conversationRunExecutionSourceAdapter) ValidateActiveRuns(ctx context.Context) error {
	if source == nil || source.service == nil {
		return fmt.Errorf("Conversation Run execution source is unavailable")
	}
	if source.validationErr != nil {
		return source.validationErr
	}
	if source.validator == nil {
		return fmt.Errorf("Conversation Run Runtime validator is unavailable")
	}
	digest, err := source.service.harnessHandlerDigest()
	if err != nil {
		return err
	}
	return source.validator.ValidateActiveHarnessRuntime(ctx, conversationRunExecutionSource, agentharness.CurrentKernelDigest(), digest)
}

func (source *conversationRunExecutionSourceAdapter) Recover(ctx context.Context) (workerplatform.TickResult, error) {
	return source.executeNext(ctx)
}

func (source *conversationRunExecutionSourceAdapter) Execute(ctx context.Context, _ RunExecutionLocator) (workerplatform.TickResult, error) {
	return source.executeNext(ctx)
}

func (source *conversationRunExecutionSourceAdapter) executeNext(ctx context.Context) (workerplatform.TickResult, error) {
	if source == nil || source.service == nil || source.service.model == nil {
		return workerplatform.TickResult{}, nil
	}
	service := source.service
	result := workerplatform.TickResult{}
	// Execution remains as concurrent as the Runtime Worker pool, but one
	// process does not need dozens of simultaneous claim transactions racing on
	// the same database capacity guard. This is deliberately a nonblocking gate:
	// a redundant local wakeup must not occupy a General Worker while another
	// Worker claims. The durable queue recovers the dropped hint. The gate is
	// released immediately after Claim; durable Lease/Fence and the database
	// guard remain the cross-process correctness boundary.
	select {
	case source.claimGate <- struct{}{}:
	case <-ctx.Done():
		return result, context.Cause(ctx)
	default:
		return result, nil
	}
	claim, found, err := service.repo.Claim(ctx, service.runtimeID, service.owner, service.options.Lease)
	<-source.claimGate
	if err != nil {
		// Shutdown cancellation still propagates to the Worker, but it is not a
		// claim failure and must not create a false production error signal.
		if ctx.Err() == nil || !errors.Is(err, ctx.Err()) {
			slog.ErrorContext(ctx, "conversation_run_claim_failed", "error", err)
		}
		return result, err
	}
	if !found {
		// Ordinary execution delivers its own Memory candidates. Only probe the
		// durable recovery projection after the ready Run queue is idle; probing
		// before every successful Claim adds one empty database read per wakeup
		// and races the normal delivery path.
		recoveredMemory, recoveryErr := service.recoverConversationMemoryCandidates(ctx)
		if recoveryErr != nil {
			return result, recoveryErr
		}
		if recoveredMemory {
			result.Worked = true
			result.ProcessedCount++
		}
		return result, nil
	}
	slog.InfoContext(ctx, "conversation_run_claimed", "run_id", claim.Run.ID, "run_attempt", claim.Run.Attempt, "fence", claim.Fence)
	_, _, _, runTimeout := service.conversationRunLimits(claim)
	guard, err := agentexecution.NewRunLeaseGuard(ctx, agentexecution.RunLeaseGuardSpec{
		LeaseTTL: service.options.Lease, RenewalTimeout: agentexecution.LeaseRenewalTimeout(service.options.Lease),
		RunTimeout: runTimeout, LostCause: errConversationRunLeaseLost,
	}, func(heartbeatCtx context.Context) (bool, error) {
		return service.repo.Heartbeat(heartbeatCtx, claim, service.options.Lease)
	})
	if err != nil {
		return result, fmt.Errorf("guard Conversation Run %q lease: %w", claim.Run.ID, err)
	}
	if service.runOrchestrator == nil {
		return result, fmt.Errorf("Conversation Run orchestrator is unavailable")
	}
	err = service.runOrchestrator.Execute(guard.Context(), claim, guard.Cancel)
	closeErr := guard.Close()
	var deferred *conversationRunRetryDeferred
	if errors.As(err, &deferred) {
		if closeErr != nil {
			err = errors.Join(err, fmt.Errorf("stop Conversation Run %q heartbeat before retry deferral: %w", claim.Run.ID, closeErr))
		} else {
			deferCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			deferErr := service.runRepository.DeferConversationRunRetry(deferCtx, claim, deferred.ReadyAt)
			cancel()
			if deferErr != nil {
				slog.ErrorContext(ctx, "conversation_model_retry_deferral_failed", "run_id", claim.Run.ID, "error", deferErr)
				err = fmt.Errorf("defer Conversation Run %q retry lease: %w", claim.Run.ID, deferErr)
			} else {
				slog.InfoContext(ctx, "conversation_model_retry_deferred", "run_id", claim.Run.ID, "ready_at", deferred.ReadyAt)
				err = nil
			}
		}
	} else {
		err = errors.Join(err, closeErr)
	}
	if err != nil {
		slog.ErrorContext(ctx, "conversation_run_execution_failed", "run_id", claim.Run.ID, "run_attempt", claim.Run.Attempt, "fence", claim.Fence, "error", err)
	}
	result.Worked, result.ProcessedCount, result.Attempt = true, result.ProcessedCount+1, claim.Run.Attempt
	return result, err
}

type taskRunExecutionSourceAdapter struct {
	state         agentpersistence.AgentTaskStateService
	provider      agentsdk.TaskRunner
	workerID      string
	pollInterval  time.Duration
	leaseTTL      time.Duration
	attachments   *taskAttachmentCoordinator
	memory        *taskMemoryCoordinator
	effects       *taskProviderEffectCoordinator
	outcomes      *taskClaimOutcomeCoordinator
	wakeBinder    *TaskExecutionService
	validator     activeHarnessRuntimeValidator
	validationErr error

	mu   sync.RWMutex
	host modulehost.TaskHost
}

type taskRecoveryProjectionState interface {
	loadPendingTaskWorkflowCompletion(context.Context) (agentmodel.AgentTaskRun, bool, error)
	loadPendingTaskMemoryCandidateDelivery(context.Context) (agentmodel.AgentTaskRun, bool, error)
}

type taskClaimSessionState interface {
	claimTaskWithSession(context.Context, string, string, string, time.Duration) (agentpersistence.AgentTaskClaim, *agentexecution.RunSession, bool, error)
}

func NewTaskRunExecutionSource(service *TaskExecutionService) RunExecutionSource {
	if service == nil || service.runSource == nil {
		return &taskRunExecutionSourceAdapter{}
	}
	return service.runSource
}

func (*taskRunExecutionSourceAdapter) Name() string { return taskRunExecutionSource }

func (source *taskRunExecutionSourceAdapter) BindRunExecutionWake(wake func(RunExecutionLocator)) error {
	if source == nil || source.wakeBinder == nil || wake == nil {
		return fmt.Errorf("Task Run execution wake binding is incomplete")
	}
	return source.wakeBinder.bindRunExecutionWake(wake)
}

func (source *taskRunExecutionSourceAdapter) ValidateActiveRuns(ctx context.Context) error {
	if source == nil || source.state == nil {
		return fmt.Errorf("Task Run execution source is unavailable")
	}
	if source.validationErr != nil {
		return source.validationErr
	}
	if source.validator == nil {
		return fmt.Errorf("Task Run Runtime validator is unavailable")
	}
	digest := agentharness.Digest("")
	if source.wakeBinder != nil {
		digest = source.wakeBinder.HarnessHandlerDigest()
	}
	return source.validator.ValidateActiveHarnessRuntime(ctx, taskRunExecutionSource, agentharness.CurrentKernelDigest(), digest)
}

func (source *taskRunExecutionSourceAdapter) Recover(ctx context.Context) (workerplatform.TickResult, error) {
	if source == nil {
		return workerplatform.TickResult{}, nil
	}
	if source.taskHost() == nil {
		return workerplatform.TickResult{}, nil
	}
	result := workerplatform.TickResult{}
	scope := agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "agent_task_execution_recovery"}
	claim, found, err := source.state.ClaimNextForWorker(ctx, scope, source.workerID, source.leaseTTL)
	if err != nil {
		return result, err
	}
	if found {
		if err = source.executeClaim(ctx, claim, nil); err != nil {
			return result, err
		}
		result.Worked, result.ProcessedCount, result.Attempt = true, 1, claim.Run.Attempt
		// The ordinary execution path has already delivered workflow and Memory
		// outcomes from the exact committed projection. Recovery scans are for a
		// crash gap, so running both after every successful claim adds two empty
		// database probes per Task and races the normal callback path. The Runtime
		// drains durable claims until idle, then this source probes crash recovery.
		return result, nil
	}
	recovery, ok := source.state.(taskRecoveryProjectionState)
	if !ok {
		return result, unavailable("agent.task.recovery_projection_unavailable")
	}
	terminal, terminalFound, err := recovery.loadPendingTaskWorkflowCompletion(ctx)
	if err != nil {
		return result, err
	}
	if terminalFound {
		if source.outcomes == nil {
			return result, unavailable("agent.task.outcome_coordinator_unavailable")
		}
		if err = source.outcomes.NotifyWorkflow(ctx, terminal); err != nil {
			return result, err
		}
		result.Worked = true
		result.ProcessedCount++
	}
	pendingMemory, memoryFound, err := recovery.loadPendingTaskMemoryCandidateDelivery(ctx)
	if err != nil {
		return result, err
	}
	if memoryFound {
		if source.outcomes == nil {
			return result, unavailable("agent.task.outcome_coordinator_unavailable")
		}
		if err = source.outcomes.DeliverMemoryCandidates(ctx, pendingMemory); err != nil {
			return result, err
		}
		result.Worked = true
		result.ProcessedCount++
	}
	return result, nil
}

func (source *taskRunExecutionSourceAdapter) Execute(ctx context.Context, locator RunExecutionLocator) (workerplatform.TickResult, error) {
	if source == nil {
		return workerplatform.TickResult{}, nil
	}
	if source.taskHost() == nil {
		return workerplatform.TickResult{}, nil
	}
	var session *agentexecution.RunSession
	var claim agentpersistence.AgentTaskClaim
	var found bool
	var err error
	if state, ok := source.state.(taskClaimSessionState); ok {
		claim, session, found, err = state.claimTaskWithSession(ctx, strings.TrimSpace(locator.TenantID), strings.TrimSpace(locator.RunID), source.workerID, source.leaseTTL)
	} else {
		claim, found, err = source.state.ClaimTask(ctx, strings.TrimSpace(locator.TenantID), strings.TrimSpace(locator.RunID), source.workerID, source.leaseTTL)
	}
	if err != nil || !found {
		return workerplatform.TickResult{}, err
	}
	err = source.executeClaim(ctx, claim, session)
	return workerplatform.TickResult{Worked: true, ProcessedCount: 1, Attempt: claim.Run.Attempt}, err
}

func (source *taskRunExecutionSourceAdapter) executeClaim(ctx context.Context, claim agentpersistence.AgentTaskClaim, session *agentexecution.RunSession) (returnErr error) {
	runTimeout := time.Duration(0)
	if claim.Run.TimeoutSeconds > 0 {
		runTimeout = time.Duration(claim.Run.TimeoutSeconds) * time.Second
	}
	guard, err := agentexecution.NewRunLeaseGuard(ctx, agentexecution.RunLeaseGuardSpec{
		LeaseTTL: source.leaseTTL, RenewalTimeout: agentexecution.LeaseRenewalTimeout(source.leaseTTL), RunTimeout: runTimeout,
	}, func(heartbeatCtx context.Context) (bool, error) {
		result, renewErr := source.state.Heartbeat(heartbeatCtx, claim.Run.TenantID, claim.Run.ID, claim.Lease.Owner, claim.Lease.FencingToken, source.leaseTTL)
		return !result.Lost, renewErr
	})
	if err != nil {
		return fmt.Errorf("guard Task Run %q lease: %w", claim.Run.ID, err)
	}
	defer func() { returnErr = errors.Join(returnErr, guard.Close()) }()
	return source.executeClaimedRun(withClaimedTaskKernelSession(guard.Context(), session), claim)
}
