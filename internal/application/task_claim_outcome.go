package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-foundation/logging"
)

type taskClaimSettlement struct {
	TraceOutcome string
	TraceCode    string
}

type taskMemoryCandidateEffects interface {
	ExecuteMemoryCandidates(context.Context, agentmodel.AgentTaskRun, agentmodel.AgentTaskLease, []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error)
	RestoreMemoryCandidateReceipts(context.Context, agentmodel.AgentTaskRun) ([]agentsdk.AgentMemoryCandidateReceipt, error)
}

// taskClaimOutcomeCoordinator owns the post-Provider Task protocol: reload the
// authoritative fenced projection, classify failures, submit Memory candidates,
// commit the terminal projection and deliver the exact committed workflow result.
// The shared Task Run source only supervises Provider Effects and delegates the outcome.
type taskClaimOutcomeCoordinator struct {
	state       agentpersistence.AgentTaskStateService
	memoryState agentpersistence.AgentTaskMemoryStateService
	memory      *taskMemoryCoordinator
	results     *taskResultProjector
	effects     taskMemoryCandidateEffects

	mu       sync.RWMutex
	workflow *taskWorkflowNotifier
}

func (coordinator *taskClaimOutcomeCoordinator) BindEffects(effects taskMemoryCandidateEffects) error {
	if coordinator == nil || effects == nil {
		return fmt.Errorf("Task outcome Effect binding is incomplete")
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.effects != nil {
		return fmt.Errorf("Task outcome Effects are already bound")
	}
	coordinator.effects = effects
	return nil
}

func newTaskClaimOutcomeCoordinator(state agentpersistence.AgentTaskStateService, memory *taskMemoryCoordinator) *taskClaimOutcomeCoordinator {
	return newTaskClaimOutcomeCoordinatorWithPorts(state, compileTaskExecutionPorts(state, nil), memory)
}

func newTaskClaimOutcomeCoordinatorWithPorts(state agentpersistence.AgentTaskStateService, ports taskExecutionPorts, memory *taskMemoryCoordinator) *taskClaimOutcomeCoordinator {
	return &taskClaimOutcomeCoordinator{
		state: state, memoryState: ports.memoryState, memory: memory, results: newTaskResultProjector(),
	}
}

func (coordinator *taskClaimOutcomeCoordinator) BindWorkflow(workflow *taskWorkflowNotifier) error {
	if coordinator == nil || workflow == nil {
		return fmt.Errorf("Task outcome workflow binding is incomplete")
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.workflow != nil {
		return fmt.Errorf("Task outcome workflow is already bound")
	}
	coordinator.workflow = workflow
	return nil
}

func (coordinator *taskClaimOutcomeCoordinator) NotifyWorkflow(ctx context.Context, run agentmodel.AgentTaskRun) error {
	if coordinator == nil {
		return unavailable("agent.task.outcome_coordinator_unavailable")
	}
	coordinator.mu.RLock()
	workflow := coordinator.workflow
	coordinator.mu.RUnlock()
	return notifyTaskWorkflow(ctx, workflow, run)
}

func (coordinator *taskClaimOutcomeCoordinator) Settle(
	ctx context.Context,
	claim agentpersistence.AgentTaskClaim,
	executed taskProviderExecution,
) (taskClaimSettlement, error) {
	if coordinator == nil || coordinator.state == nil || coordinator.results == nil {
		return taskClaimSettlement{}, unavailable("agent.task.outcome_coordinator_unavailable")
	}
	if executed.Completed != nil {
		completed := *executed.Completed
		if completed.ID != claim.Run.ID || completed.TenantID != claim.Run.TenantID || !completed.Status.Terminal() {
			return taskClaimSettlement{}, errors.Join(executed.Err, fmt.Errorf("committed Task terminal projection is invalid"))
		}
		var notifyErr error
		if completed.ProcessID != "" {
			notifyErr = coordinator.NotifyWorkflow(ctx, completed)
		}
		return taskClaimSettlement{}, errors.Join(executed.Err, notifyErr)
	}
	result, authorization := executed.Result, executed.Authorization
	rawEvidenceRef, failureClass := executed.RawEvidenceRef, executed.FailureClass
	providerUncertain, executeErr := executed.ProviderUncertain, executed.Err
	run, refreshErr := coordinator.reloadClaimedTask(ctx, claim.Run, claim.Lease)
	if refreshErr != nil {
		return taskClaimSettlement{}, errors.Join(executeErr, refreshErr)
	}
	externalRunID := strings.TrimSpace(result.ExternalRunID)
	// Provider usage is billable evidence even when the business output or a
	// later Memory candidate contract is rejected.
	if result.Model != "" {
		run.Evidence.Model = result.Model
	}
	if len(result.Usage) != 0 {
		run.Evidence.Usage = cloneTaskMap(result.Usage)
	}
	if providerUncertain {
		if executeErr == nil {
			executeErr = enterprisetask.ErrProviderEffectUncertain
		}
		logging.RecordFailure(ctx, "agent_task_provider_reconciliation_required", executeErr, logging.Failure{Stage: "task_provider", Dependency: "task_runner"})
		// The durable Effect receipt is uncertain. Keep the Task running so lease
		// takeover reconciles the same provider operation instead of duplicating it.
		return taskClaimSettlement{}, executeErr
	}
	if executeErr != nil {
		logging.RecordFailure(ctx, "agent_task_provider_failed", executeErr, logging.Failure{Stage: "task_provider", Dependency: "task_runner"})
		setLatestTaskAttemptExternalRunID(&run, externalRunID)
		retryable := coordinator.results.ProviderRetryable(result)
		fallback := failureClass
		if !fallback.Valid() {
			fallback = harness.FailureClassTerminal
			if retryable {
				fallback = harness.FailureClassRetryable
			}
		}
		failureErr := coordinator.failClaim(ctx, run, claim.Lease, failureClassFromCause(executeErr, fallback), valueOrDefault(result.ErrorCode, errorCode(executeErr, "agent.task.execution_failed")), retryable)
		return taskClaimSettlement{}, errors.Join(executeErr, failureErr)
	}
	if result.Status == agentsdk.ProviderRunFailed {
		providerErr := coordinator.results.ProviderFailure(result)
		logging.RecordFailure(ctx, "agent_task_provider_rejected", providerErr, logging.Failure{Stage: "task_provider", Dependency: "task_runner"})
		setLatestTaskAttemptExternalRunID(&run, externalRunID)
		retryable := coordinator.results.ProviderRetryable(result)
		if !failureClass.Valid() || retryable != (failureClass == harness.FailureClassRetryable) {
			return taskClaimSettlement{}, errors.Join(providerErr, fmt.Errorf("Task provider failure classification is invalid"))
		}
		failureErr := coordinator.failClaim(ctx, run, claim.Lease, failureClass, errorCode(providerErr, "agent.task.provider_failed"), retryable)
		return taskClaimSettlement{}, errors.Join(providerErr, failureErr)
	}
	if result.Status == agentsdk.ProviderRunWaitingApproval {
		return coordinator.waitForApproval(ctx, claim.Lease, run, result, authorization, rawEvidenceRef, externalRunID)
	}
	if len(result.MemoryCandidates) != 0 && !validateTaskMemoryCandidates(result.MemoryCandidates, run, authorization.Task.Memory) {
		candidateErr := fmt.Errorf("Task provider returned invalid Memory candidates")
		logging.RecordFailure(ctx, "agent_task_memory_candidates_invalid", candidateErr, logging.Failure{Stage: "memory_candidate_validation", Dependency: "task_runner"})
		result.MemoryCandidates = nil
		if result.Usage == nil {
			result.Usage = map[string]any{}
		}
		result.Usage["memory_candidate_extraction_failed"] = 1
	}
	if len(result.MemoryCandidates) != 0 {
		if run.Evidence.Memory == nil {
			run.Evidence.Memory = &agentsdk.AgentMemoryEvidence{}
		}
		run.Evidence.Memory.Candidates = append([]agentsdk.AgentMemoryCandidate(nil), result.MemoryCandidates...)
	}
	var candidateReceipts []agentsdk.AgentMemoryCandidateReceipt
	var candidateEffectErr error
	if run.Evidence.Memory != nil && len(run.Evidence.Memory.Candidates) != 0 {
		coordinator.mu.RLock()
		effects := coordinator.effects
		coordinator.mu.RUnlock()
		if effects == nil {
			return taskClaimSettlement{}, unavailable("agent.task.memory_candidate_effect_unavailable")
		}
		candidateReceipts, candidateEffectErr = effects.ExecuteMemoryCandidates(ctx, run, claim.Lease, run.Evidence.Memory.Candidates)
		if len(candidateReceipts) == 0 {
			return taskClaimSettlement{}, fmt.Errorf("execute Task Memory Candidate Effect before terminal answer: %w", candidateEffectErr)
		}
		if candidateEffectErr != nil {
			logging.RecordFailure(ctx, "agent_task_memory_candidate_effect_rejected", candidateEffectErr, logging.Failure{Stage: "memory_candidate_delivery", Dependency: "memory_candidate_sink"})
		}
	}
	completion, completionErr := coordinator.results.Project(authorization, result, externalRunID, rawEvidenceRef, run.Evidence)
	if completionErr != nil {
		return taskClaimSettlement{}, errors.Join(completionErr, coordinator.failClaim(ctx, run, claim.Lease, harness.FailureClassInvalidContract, errorCode(completionErr, "agent.task.output_invalid"), false))
	}
	if run.ProcessID != "" {
		completion.Reconciliation = taskWorkflowReconciliation()
	}
	completed, err := coordinator.state.Complete(ctx, run, claim.Lease.Owner, claim.Lease.FencingToken, completion)
	if err != nil {
		return taskClaimSettlement{}, fmt.Errorf("complete Task outcome: %w", err)
	}
	if len(candidateReceipts) != 0 {
		memoryState := coordinator.memoryState
		if memoryState == nil {
			return taskClaimSettlement{}, unavailable("agent.task.memory_state_unavailable")
		}
		completed, err = memoryState.RecordMemoryCandidateReceipts(ctx, completed, candidateReceipts)
		if err != nil {
			return taskClaimSettlement{}, fmt.Errorf("record Task Memory Candidate Effect receipts: %w", err)
		}
	}
	if completed.ProcessID != "" {
		if err := coordinator.NotifyWorkflow(ctx, completed); err != nil {
			return taskClaimSettlement{}, err
		}
	}
	return taskClaimSettlement{}, nil
}

// DeliverMemoryCandidates projects an already settled Candidate Effect receipt
// after a crash between terminal answer commit and receipt projection. It never
// calls the Sink again and therefore cannot duplicate the external write.
func (coordinator *taskClaimOutcomeCoordinator) DeliverMemoryCandidates(ctx context.Context, run agentmodel.AgentTaskRun) error {
	if coordinator == nil {
		return unavailable("agent.task.outcome_coordinator_unavailable")
	}
	memoryState := coordinator.memoryState
	if memoryState == nil {
		return unavailable("agent.task.memory_state_unavailable")
	}
	if !run.Status.Terminal() || run.Evidence.Memory == nil || len(run.Evidence.Memory.Candidates) == 0 {
		return fmt.Errorf("Task Memory candidate delivery state is invalid")
	}
	current, found, err := coordinator.state.Get(ctx, run.TenantID, run.ID)
	if err != nil {
		return fmt.Errorf("reload Task before Memory candidate delivery: %w", err)
	}
	if !found || !current.Status.Terminal() || current.Evidence.Memory == nil || len(current.Evidence.Memory.Candidates) == 0 {
		return fmt.Errorf("Task Memory candidate delivery state is no longer valid")
	}
	run = current
	coordinator.mu.RLock()
	effects := coordinator.effects
	coordinator.mu.RUnlock()
	if effects == nil {
		return unavailable("agent.task.memory_candidate_effect_unavailable")
	}
	receipts, restoreErr := effects.RestoreMemoryCandidateReceipts(ctx, run)
	if len(receipts) == 0 {
		return fmt.Errorf("restore Task Memory Candidate Effect receipts: %w", restoreErr)
	}
	if restoreErr != nil {
		logging.RecordFailure(ctx, "agent_task_memory_candidate_effect_rejected", restoreErr, logging.Failure{Stage: "memory_candidate_delivery", Dependency: "memory_candidate_sink"})
	}
	if _, err = memoryState.RecordMemoryCandidateReceipts(ctx, run, receipts); err != nil {
		return fmt.Errorf("record Task Memory candidate receipt collection: %w", err)
	}
	return nil
}

func (coordinator *taskClaimOutcomeCoordinator) waitForApproval(
	ctx context.Context,
	lease agentmodel.AgentTaskLease,
	run agentmodel.AgentTaskRun,
	result agentsdk.TaskResult,
	authorization modulehost.TaskAuthorization,
	rawEvidenceRef string,
	externalRunID string,
) (taskClaimSettlement, error) {
	proposalID := strings.TrimSpace(result.ApprovalProposalID)
	if proposalID == "" || externalRunID == "" || len(result.MemoryCandidates) != 0 {
		contractErr := fmt.Errorf("Agent provider returned an invalid approval wait")
		return taskClaimSettlement{}, errors.Join(contractErr, coordinator.failClaim(ctx, run, lease, harness.FailureClassInvalidContract, "agent.task.approval_wait_invalid", false))
	}
	run.Evidence.TaskVersion = authorization.Task.Version
	run.Evidence.AgentKey = authorization.Task.AgentKey
	run.Evidence.Authorization = append(run.Evidence.Authorization, authorization.Evidence)
	run.RawEvidenceRef = strings.TrimSpace(rawEvidenceRef)
	setLatestTaskAttemptExternalRunID(&run, externalRunID)
	if _, err := coordinator.state.WaitForApproval(ctx, run, lease.Owner, lease.FencingToken, proposalID, run.Evidence); err != nil {
		return taskClaimSettlement{}, fmt.Errorf("wait for Task approval: %w", err)
	}
	return taskClaimSettlement{TraceOutcome: "waiting"}, nil
}

func (coordinator *taskClaimOutcomeCoordinator) CompleteCancellation(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease) error {
	if coordinator == nil || coordinator.state == nil {
		return unavailable("agent.task.outcome_coordinator_unavailable")
	}
	completion := agentpersistence.AgentTaskRunCompletion{
		Status: agentmodel.AgentTaskRunCancelled, Outcome: "cancelled", ErrorCode: "agent.task.cancelled", Evidence: run.Evidence,
	}
	if run.ProcessID != "" {
		completion.Reconciliation = taskWorkflowReconciliation()
	}
	completed, err := coordinator.state.Complete(ctx, run, lease.Owner, lease.FencingToken, completion)
	if err != nil {
		return fmt.Errorf("complete Task cancellation: %w", err)
	}
	if completed.ProcessID != "" {
		return coordinator.NotifyWorkflow(ctx, completed)
	}
	return nil
}

func (coordinator *taskClaimOutcomeCoordinator) reloadClaimedTask(ctx context.Context, previous agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease) (agentmodel.AgentTaskRun, error) {
	current, found, err := coordinator.state.Get(ctx, previous.TenantID, previous.ID)
	if err != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("reload claimed Task projection: %w", err)
	}
	if !found || current.Status != agentmodel.AgentTaskRunRunning || !current.Lease.Matches(lease.Owner, lease.FencingToken) {
		return agentmodel.AgentTaskRun{}, conflict("agent.task.execution_fence_rejected")
	}
	return current, nil
}

func (coordinator *taskClaimOutcomeCoordinator) failClaim(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease, class harness.FailureClass, code string, retryable bool) error {
	if coordinator == nil || coordinator.state == nil {
		return unavailable("agent.task.outcome_coordinator_unavailable")
	}
	if run.ProcessID != "" && (!retryable || run.Attempt >= run.MaxAttempts) && !run.Reconciliation.Required {
		run.Reconciliation = taskWorkflowReconciliation()
	}
	// Retry timing is decided from the immutable policy on the claimed Kernel
	// state. The SDK interface still carries a time argument, but Enterprise
	// callers deliberately provide no schedule and cannot override the policy.
	failed, err := coordinator.state.FailAttempt(ctx, run, lease.Owner, lease.FencingToken, string(class), code, retryable, time.Time{})
	if err != nil {
		return fmt.Errorf("fail Task attempt: %w", err)
	}
	if failed.Status == agentmodel.AgentTaskRunRetryScheduled {
		// ready_at is the durable scheduler; recovery claims it when due.
		return nil
	}
	if failed.ProcessID != "" {
		return coordinator.NotifyWorkflow(ctx, failed)
	}
	return nil
}

func setLatestTaskAttemptExternalRunID(run *agentmodel.AgentTaskRun, externalRunID string) {
	if run == nil || len(run.Attempts) == 0 {
		return
	}
	run.Attempts[len(run.Attempts)-1].ExternalRunID = strings.TrimSpace(externalRunID)
}

func taskWorkflowReconciliation() agentmodel.AgentTaskReconciliation {
	return agentmodel.AgentTaskReconciliation{
		Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged",
	}
}
