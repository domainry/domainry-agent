package application

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type TaskStateService struct {
	repository        agentpersistence.AgentTaskRunRepository
	ports             taskStatePorts
	runRuntime        *execution.RunRuntime
	runtimeErr        error
	childControls     enterprisetask.ChildControlRepository
	childControlErr   error
	approvalPolicy    *enterprisetask.ApprovalPolicy
	approvalPolicyErr error
	now               func() time.Time
}

// taskStatePorts is compiled once when the service graph is assembled. Runtime
// methods consume these fixed ports instead of repeatedly discovering optional
// repository capabilities after work has already been admitted.
type taskStatePorts struct {
	commits               harnessports.CommitDecisionStore
	preparedEffects       harnessports.PreparedEffectStore
	batchCommits          harnessports.CommitDecisionBatchStore
	childJoin             harnessports.ChildJoinStore
	admission             enterprisetask.AdmissionRepository
	childControls         enterprisetask.ChildControlRepository
	approvalExpiry        enterprisetask.ApprovalExpiryRepository
	memory                agentpersistence.AgentTaskMemoryRepository
	directClaims          agentpersistence.AgentTaskRunDirectClaimRepository
	activatedDirectClaims taskActivatedDirectClaimRepository
	systemWorker          agentpersistence.AgentTaskRunSystemWorkerRepository
	runtimeValidation     activeHarnessRuntimeValidator
	executionProjection   taskExecutionProjectionRepository
	workflowCompletion    taskWorkflowCompletionRepository
	recoveryProjection    taskRecoveryProjectionRepository
	descriptor            executionCapabilityDescriptor
}

type taskExecutionProjectionRepository interface {
	LoadTaskExecutionProjection(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error)
}

type taskActivatedDirectClaimRepository interface {
	ClaimAgentTaskRunWithCommittedState(context.Context, string, string, string, time.Time, time.Duration) (agentpersistence.AgentTaskClaim, harness.CommittedState, bool, error)
}

type taskWorkflowCompletionRepository interface {
	ClaimTaskWorkflowCompletionDelivery(context.Context, agentmodel.AgentTaskRun, int64, time.Time) (bool, error)
	ReleaseTaskWorkflowCompletionDelivery(context.Context, agentmodel.AgentTaskRun, int64) (bool, error)
	UpdateTaskWorkflowCompletionDelivered(context.Context, agentmodel.AgentTaskRun, int64) (bool, error)
}

const taskWorkflowCompletionDeliveryClaimTTL = 2 * time.Minute

type taskRecoveryProjectionRepository interface {
	LoadPendingTaskWorkflowCompletion(context.Context, time.Time) (agentmodel.AgentTaskRun, bool, error)
	LoadPendingTaskMemoryCandidateDelivery(context.Context) (agentmodel.AgentTaskRun, bool, error)
}

func compileTaskStatePorts(repository agentpersistence.AgentTaskRunRepository) taskStatePorts {
	ports := taskStatePorts{}
	ports.commits, _ = repository.(harnessports.CommitDecisionStore)
	ports.preparedEffects, _ = repository.(harnessports.PreparedEffectStore)
	ports.batchCommits, _ = repository.(harnessports.CommitDecisionBatchStore)
	ports.childJoin, _ = repository.(harnessports.ChildJoinStore)
	ports.admission, _ = repository.(enterprisetask.AdmissionRepository)
	ports.childControls, _ = repository.(enterprisetask.ChildControlRepository)
	ports.approvalExpiry, _ = repository.(enterprisetask.ApprovalExpiryRepository)
	ports.memory, _ = repository.(agentpersistence.AgentTaskMemoryRepository)
	ports.directClaims, _ = repository.(agentpersistence.AgentTaskRunDirectClaimRepository)
	ports.activatedDirectClaims, _ = repository.(taskActivatedDirectClaimRepository)
	ports.systemWorker, _ = repository.(agentpersistence.AgentTaskRunSystemWorkerRepository)
	ports.runtimeValidation, _ = repository.(activeHarnessRuntimeValidator)
	ports.executionProjection, _ = repository.(taskExecutionProjectionRepository)
	ports.workflowCompletion, _ = repository.(taskWorkflowCompletionRepository)
	ports.recoveryProjection, _ = repository.(taskRecoveryProjectionRepository)
	ports.descriptor = newExecutionCapabilityDescriptor([]executionCapabilityValue{
		{"task-state-admission:v1", ports.admission},
		{"task-state-approval-expiry:v1", ports.approvalExpiry},
		{"task-state-batch-commit:v1", ports.batchCommits},
		{"task-state-child-control:v1", ports.childControls},
		{"task-state-child-join:v1", ports.childJoin},
		{"task-state-commit:v1", ports.commits},
		{"task-state-direct-claim:v1", ports.directClaims},
		{"task-state-memory:v1", ports.memory},
		{"task-state-prepared-effect:v1", ports.preparedEffects},
		{"task-state-runtime-validation:v1", ports.runtimeValidation},
		{"task-state-execution-projection:v1", ports.executionProjection},
		{"task-state-workflow-completion:v1", ports.workflowCompletion},
		{"task-state-recovery-projection:v1", ports.recoveryProjection},
		{"task-state-system-worker:v1", ports.systemWorker},
	})
	return ports
}

func (s *TaskStateService) loadTaskExecutionProjection(ctx context.Context, tenantID, runID string) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.ports.executionProjection == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.execution_projection_unavailable")
	}
	return s.ports.executionProjection.LoadTaskExecutionProjection(ctx, tenantID, runID)
}

func (s *TaskStateService) loadPendingTaskWorkflowCompletion(ctx context.Context) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.ports.recoveryProjection == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.recovery_projection_unavailable")
	}
	return s.ports.recoveryProjection.LoadPendingTaskWorkflowCompletion(ctx, s.now().UTC().Add(-taskWorkflowCompletionDeliveryClaimTTL))
}

func (s *TaskStateService) loadPendingTaskMemoryCandidateDelivery(ctx context.Context) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.ports.recoveryProjection == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.recovery_projection_unavailable")
	}
	return s.ports.recoveryProjection.LoadPendingTaskMemoryCandidateDelivery(ctx)
}

func (s *TaskStateService) FreezeMemoryContext(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64, snapshot agentsdk.MemoryContextSnapshot) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	owner = strings.TrimSpace(owner)
	if s.ports.memory == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.memory_state_unavailable")
	}
	if run.Status != agentmodel.AgentTaskRunRunning || !run.Lease.Matches(owner, token) || strings.TrimSpace(snapshot.ID) == "" || strings.TrimSpace(snapshot.ContentHash) == "" || snapshot.FrozenAt.IsZero() {
		return agentmodel.AgentTaskRun{}, conflict("agent.task.memory_fence_rejected")
	}
	return s.ports.memory.FreezeAgentTaskMemoryContext(ctx, run, owner, token, snapshot)
}

func (s *TaskStateService) RecordMemoryCandidateReceipts(ctx context.Context, run agentmodel.AgentTaskRun, receipts []agentsdk.AgentMemoryCandidateReceipt) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	if s.ports.memory == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.memory_state_unavailable")
	}
	if !run.Status.Terminal() || run.Evidence.Memory == nil || len(run.Evidence.Memory.Candidates) == 0 || len(receipts) == 0 {
		return agentmodel.AgentTaskRun{}, conflict("agent.task.memory_candidate_state_invalid")
	}
	return s.ports.memory.SaveAgentTaskMemoryCandidateReceipts(ctx, run, receipts)
}

func NewTaskStateService(repository agentpersistence.AgentTaskRunRepository) *TaskStateService {
	service := &TaskStateService{repository: repository, ports: compileTaskStatePorts(repository), now: time.Now}
	service.approvalPolicy, service.approvalPolicyErr = enterprisetask.NewApprovalPolicy(24 * time.Hour)
	if service.ports.commits != nil && service.ports.preparedEffects != nil {
		var stores harnessports.RunStores
		stores, service.runtimeErr = harnessports.NewRunStores(service.ports.commits, service.ports.preparedEffects)
		if service.runtimeErr == nil {
			service.runRuntime, service.runtimeErr = execution.NewRunRuntime(harness.NewStateMachineKernel(), stores, taskStateClock{now: func() time.Time { return service.now().UTC() }})
		}
	} else {
		service.runtimeErr = fmt.Errorf("Task Run repository does not implement required Harness Run Stores")
	}
	if service.ports.childControls != nil {
		service.childControls = service.ports.childControls
	} else {
		service.childControlErr = fmt.Errorf("Task Run repository does not implement ChildControlRepository")
	}
	return service
}

func NewTaskStateServiceWithClock(repository agentpersistence.AgentTaskRunRepository, now func() time.Time) *TaskStateService {
	service := NewTaskStateService(repository)
	if now != nil {
		service.now = now
	}
	return service
}

// ValidateHarnessCapabilities is called by Assembly before it starts workers.
// Runtime paths must never discover a missing durable Store after accepting
// work, so the deferred constructor error is surfaced at the process boundary.
func (s *TaskStateService) ValidateHarnessCapabilities() error {
	if s == nil || s.repository == nil {
		return fmt.Errorf("Task Run repository is unavailable")
	}
	if s.runtimeErr != nil {
		return fmt.Errorf("initialize Task Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil || s.runRuntime.CapabilityDigest() == "" {
		return fmt.Errorf("Task Run Runtime has no compiled Harness capability digest")
	}
	return nil
}

func (s *TaskStateService) HarnessCapabilityDigest() harness.Digest {
	if s == nil || s.runRuntime == nil {
		return ""
	}
	return s.runRuntime.CapabilityDigest()
}

func (s *TaskStateService) StateCapabilityDigest() harness.Digest {
	if s == nil {
		return ""
	}
	return s.ports.descriptor.Digest()
}

func (s *TaskStateService) ValidateActiveHarnessRuntime(ctx context.Context, runKind string, kernelDigest, handlerDigest harness.Digest) error {
	if s.ports.runtimeValidation == nil {
		// Remote SaaS bindings do not own the snapshot table; the server-side
		// persistence owner performs this gate before exposing its API.
		return nil
	}
	return s.ports.runtimeValidation.ValidateActiveHarnessRuntime(ctx, runKind, kernelDigest, handlerDigest)
}

// NewChildSupervisor exposes the generic durable supervisor assembled from the
// same Commit Store and clock as Task state. It does not start another worker;
// Assembly registers it as one source in the shared RunExecutionRuntime.
func (s *TaskStateService) NewChildSupervisor() (*execution.ChildSupervisor, error) {
	if s == nil || s.runRuntime == nil {
		return nil, fmt.Errorf("Task Run Runtime is unavailable")
	}
	if s.ports.childJoin == nil {
		return nil, fmt.Errorf("Task Run repository does not implement ChildJoinStore")
	}
	supervisor, err := execution.NewChildSupervisor(s.ports.childJoin, s.runRuntime, taskStateClock{now: func() time.Time { return s.now().UTC() }})
	if err != nil {
		return nil, fmt.Errorf("assemble durable child supervisor: %w", err)
	}
	return supervisor, nil
}

func (s *TaskStateService) Create(ctx context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, bool, error) {
	if err := ctx.Err(); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.run_envelope_required")
}

func (s *TaskStateService) CreateTaskRun(ctx context.Context, run agentmodel.AgentTaskRun, envelope harness.RunEnvelope) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.repository_unavailable")
	}
	if s.ports.admission == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.run_admission_unavailable")
	}
	prepared, err := s.prepareCreate(run)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	if envelope.Validate() != nil || envelope.ID() != harness.RunID(prepared.ID) || envelope.Mode() != harness.RunModeTask {
		return agentmodel.AgentTaskRun{}, false, badRequest("agent.task.run_envelope_invalid")
	}
	return s.ports.admission.CreateTaskRun(ctx, prepared, envelope)
}

func (s *TaskStateService) prepareCreate(run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error) {
	now := s.now().UTC()
	run.ID, run.TenantID = strings.TrimSpace(run.ID), strings.TrimSpace(run.TenantID)
	run.TaskKey, run.TaskVersion, run.IdempotencyKey = strings.TrimSpace(run.TaskKey), strings.TrimSpace(run.TaskVersion), strings.TrimSpace(run.IdempotencyKey)
	run.Status, run.Attempt, run.Revision = agentmodel.AgentTaskRunPending, 0, 1
	run.CreatedAt, run.UpdatedAt = now, now
	if run.MaxAttempts <= 0 {
		return agentmodel.AgentTaskRun{}, badRequest("agent.task.max_attempts_invalid")
	}
	if !run.ValidForCreate() || !validTenant(run.TenantID) {
		return agentmodel.AgentTaskRun{}, badRequest("agent.task.contract_invalid")
	}
	return run, nil
}

func (s *TaskStateService) Get(ctx context.Context, tenantID, runID string) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.repository_unavailable")
	}
	tenantID, runID = strings.TrimSpace(tenantID), strings.TrimSpace(runID)
	if !validTenant(tenantID) || runID == "" {
		return agentmodel.AgentTaskRun{}, false, badRequest("agent.task.query_invalid")
	}
	return s.repository.Get(ctx, tenantID, runID)
}

func (s *TaskStateService) List(ctx context.Context, tenantID string, filter agentpersistence.AgentTaskRunFilter) ([]agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return nil, unavailable("agent.task.repository_unavailable")
	}
	tenantID = strings.TrimSpace(tenantID)
	if !validTenant(tenantID) {
		return nil, badRequest("agent.task.query_invalid")
	}
	if filter.Limit <= 0 || filter.Limit > 500 {
		filter.Limit = 500
	}
	return s.repository.List(ctx, tenantID, filter)
}

func (s *TaskStateService) ClaimNext(ctx context.Context, tenantID, owner string, leaseDuration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	if s == nil || s.repository == nil {
		return agentpersistence.AgentTaskClaim{}, false, unavailable("agent.task.repository_unavailable")
	}
	tenantID, owner = strings.TrimSpace(tenantID), strings.TrimSpace(owner)
	if !validTenant(tenantID) || owner == "" || leaseDuration <= 0 {
		return agentpersistence.AgentTaskClaim{}, false, badRequest("agent.task.claim_invalid")
	}
	claim, found, err := s.repository.ClaimNext(ctx, tenantID, owner, s.now().UTC(), leaseDuration)
	return s.activateClaim(ctx, claim, found, err)
}

func (s *TaskStateService) ClaimTask(ctx context.Context, tenantID, runID, owner string, leaseDuration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	if s == nil || s.repository == nil {
		return agentpersistence.AgentTaskClaim{}, false, unavailable("agent.task.worker_unavailable")
	}
	tenantID, runID, owner = strings.TrimSpace(tenantID), strings.TrimSpace(runID), strings.TrimSpace(owner)
	if s.ports.directClaims == nil || !validTenant(tenantID) || runID == "" || owner == "" || leaseDuration <= 0 {
		return agentpersistence.AgentTaskClaim{}, false, badRequest("agent.task.claim_invalid")
	}
	claim, found, err := s.ports.directClaims.ClaimAgentTaskRun(ctx, tenantID, runID, owner, s.now().UTC(), leaseDuration)
	return s.activateClaim(ctx, claim, found, err)
}

func (s *TaskStateService) ClaimNextForWorker(ctx context.Context, scope agentpersistence.SystemScope, owner string, leaseDuration time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	if s == nil {
		return agentpersistence.AgentTaskClaim{}, false, unavailable("agent.task.system_worker_unavailable")
	}
	if s.ports.systemWorker == nil {
		return agentpersistence.AgentTaskClaim{}, false, unavailable("agent.task.system_worker_unavailable")
	}
	if !validSystemScope(scope) || strings.TrimSpace(owner) == "" || leaseDuration <= 0 {
		return agentpersistence.AgentTaskClaim{}, false, badRequest("agent.task.claim_invalid")
	}
	claim, found, err := s.ports.systemWorker.ClaimNextAgentTaskRunForWorker(ctx, scope, strings.TrimSpace(owner), s.now().UTC(), leaseDuration)
	return s.activateClaim(ctx, claim, found, err)
}

func (s *TaskStateService) ListForWorker(ctx context.Context, scope agentpersistence.SystemScope, filter agentpersistence.AgentTaskRunFilter) ([]agentmodel.AgentTaskRun, error) {
	if s == nil {
		return nil, unavailable("agent.task.system_worker_unavailable")
	}
	if s.ports.systemWorker == nil {
		return nil, unavailable("agent.task.system_worker_unavailable")
	}
	if !validSystemScope(scope) {
		return nil, badRequest("agent.task.query_invalid")
	}
	return s.ports.systemWorker.ListAgentTaskRunsForWorker(ctx, scope, filter)
}

func (s *TaskStateService) Heartbeat(ctx context.Context, tenantID, runID, owner string, token int64, leaseDuration time.Duration) (agentpersistence.AgentTaskHeartbeatResult, error) {
	if s == nil || s.repository == nil {
		return agentpersistence.AgentTaskHeartbeatResult{}, unavailable("agent.task.repository_unavailable")
	}
	tenantID, runID, owner = strings.TrimSpace(tenantID), strings.TrimSpace(runID), strings.TrimSpace(owner)
	if !validTenant(tenantID) || runID == "" || owner == "" || token <= 0 || leaseDuration <= 0 {
		return agentpersistence.AgentTaskHeartbeatResult{}, badRequest("agent.task.heartbeat_invalid")
	}
	return s.repository.Heartbeat(ctx, tenantID, runID, owner, token, s.now().UTC(), leaseDuration)
}

func (s *TaskStateService) WaitForApproval(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64, proposalID string, evidence agentmodel.AgentTaskExecutionEvidence) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	if s.approvalPolicyErr != nil || s.approvalPolicy == nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("initialize Task approval policy: %w", s.approvalPolicyErr)
	}
	now := s.now().UTC()
	run, err := s.approvalPolicy.Begin(run, strings.TrimSpace(owner), token, strings.TrimSpace(proposalID), evidence, now)
	if err != nil {
		if errors.Is(err, enterprisetask.ErrApprovalStateConflict) {
			return agentmodel.AgentTaskRun{}, conflict("agent.task.terminal_fence_rejected")
		}
		return agentmodel.AgentTaskRun{}, mapTaskApprovalPolicyError(err)
	}
	if s.runtimeErr != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("initialize Task Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.run_runtime_unavailable")
	}
	if err := s.commitClaimedTaskProjection(ctx, run, agentmodel.AgentTaskRunRunning, owner, token, taskKernelWaitApproval, "", ""); err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	return run, nil
}

func (s *TaskStateService) ResolveApproval(ctx context.Context, tenantID, runID string, resolution agentpersistence.AgentTaskApprovalResolution) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.repository_unavailable")
	}
	run, found, err := s.Get(ctx, tenantID, runID)
	if err != nil || !found {
		return run, false, err
	}
	return s.resolveApprovalRun(ctx, run, resolution)
}

func (s *TaskStateService) resolveApprovalRun(ctx context.Context, run agentmodel.AgentTaskRun, resolution agentpersistence.AgentTaskApprovalResolution) (agentmodel.AgentTaskRun, bool, error) {
	if s.approvalPolicyErr != nil || s.approvalPolicy == nil {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("initialize Task approval policy: %w", s.approvalPolicyErr)
	}
	result, err := s.approvalPolicy.Resolve(run, enterprisetask.ApprovalResolution{
		ProposalID: strings.TrimSpace(resolution.ProposalID), Decision: strings.TrimSpace(resolution.Decision),
		Actor: strings.TrimSpace(resolution.Actor), Reason: strings.TrimSpace(resolution.Reason), Execution: cloneTaskMap(resolution.Execution),
	}, s.now().UTC())
	if err != nil {
		return result.Run, false, mapTaskApprovalPolicyError(err)
	}
	if result.Replayed {
		return result.Run, true, nil
	}
	run = result.Run
	if s.runtimeErr != nil {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("initialize Task Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.run_runtime_unavailable")
	}
	transition, failureClass := taskTerminalKernelTransition(run.Status)
	err = s.commitCurrentTaskProjection(ctx, run, agentmodel.AgentTaskRunWaitingApproval, transition, failureClass, run.LastErrorCode)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return run, false, nil
}

func mapTaskApprovalPolicyError(err error) error {
	switch {
	case errors.Is(err, enterprisetask.ErrApprovalDecisionInvalid), errors.Is(err, enterprisetask.ErrApprovalPolicyInvalid):
		return badRequest("agent.task.approval_decision_invalid")
	case errors.Is(err, enterprisetask.ErrApprovalStateConflict):
		return conflict("agent.task.approval_state_conflict")
	default:
		return fmt.Errorf("apply Task approval policy: %w", err)
	}
}

func (s *TaskStateService) FailAttempt(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64, errorClass, errorCode string, retryable bool, _ time.Time) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	owner = strings.TrimSpace(owner)
	if run.Status != agentmodel.AgentTaskRunRunning || !run.Lease.Matches(owner, token) {
		return agentmodel.AgentTaskRun{}, conflict("agent.task.terminal_fence_rejected")
	}
	if s.runtimeErr != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("initialize Task Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.run_runtime_unavailable")
	}
	failureClass, err := taskFailureClass(errorClass, retryable)
	if err != nil {
		return agentmodel.AgentTaskRun{}, errors.Join(badRequest("agent.task.failure_class_invalid"), err)
	}
	session, err := s.openClaimedTaskSession(ctx, run, owner, token)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	policy := session.State().RetryPolicy()
	if session.State().Status() != harness.RunStateRunning || int(session.State().AttemptNumber()) != run.Attempt || int(policy.MaxAttempts()) != run.MaxAttempts {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("Task retry projection differs from frozen Kernel policy")
	}
	now := s.now().UTC()
	run.LastErrorCode, run.UpdatedAt, run.Revision = strings.TrimSpace(errorCode), now, run.Revision+1
	if len(run.Attempts) > 0 {
		attempt := &run.Attempts[len(run.Attempts)-1]
		attempt.FinishedAt, attempt.ErrorClass, attempt.ErrorCode, attempt.Retryable = &now, strings.TrimSpace(errorClass), run.LastErrorCode, retryable
	}
	decision := harness.RetryDecision{}
	if retryable {
		decision, err = policy.Decide(harness.RetryObservation{
			Attempt: uint32(run.Attempt), StartedAtUnixMilli: run.CreatedAt.UTC().UnixMilli(), ObservedAtUnixMilli: now.UnixMilli(),
			JitterKey: taskRetryJitterKey(run.TenantID, run.ID), Retryable: true,
		})
		if err != nil {
			return agentmodel.AgentTaskRun{}, fmt.Errorf("decide Task retry from frozen policy: %w", err)
		}
	}
	if decision.Scheduled() {
		next := time.UnixMilli(decision.ReadyAtUnixMilli()).UTC()
		run.Status, run.NextAttemptAt = agentmodel.AgentTaskRunRetryScheduled, &next
	} else {
		run.Status, run.Outcome, run.CompletedAt, run.NextAttemptAt = agentmodel.AgentTaskRunDeadLetter, "error", &now, nil
	}
	if run.Status == agentmodel.AgentTaskRunRetryScheduled {
		err = s.commitTaskProjection(ctx, session, run, agentmodel.AgentTaskRunRunning, owner, token, taskKernelScheduleRetry, "", "")
	} else {
		transition := taskKernelFail
		if failureClass == harness.FailureClassDeadline {
			transition = taskKernelTimeout
		}
		err = s.commitTaskProjection(ctx, session, run, agentmodel.AgentTaskRunRunning, owner, token, transition, failureClass, run.LastErrorCode)
	}
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	return run, nil
}

func taskRetryJitterKey(tenantID, runID string) string {
	return "task:" + string(harness.NewDigest([]byte(strings.TrimSpace(tenantID)+"\x00"+strings.TrimSpace(runID))))
}

func (s *TaskStateService) Complete(ctx context.Context, run agentmodel.AgentTaskRun, owner string, token int64, completion agentpersistence.AgentTaskRunCompletion) (agentmodel.AgentTaskRun, error) {
	completed, err := s.projectTaskCompletion(run, owner, token, completion)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	if s.runtimeErr != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("initialize Task Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.run_runtime_unavailable")
	}
	transition, failureClass := taskTerminalKernelTransition(completed.Status)
	err = s.commitClaimedTaskProjection(ctx, completed, agentmodel.AgentTaskRunRunning, owner, token, transition, failureClass, completed.LastErrorCode)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	return completed, nil
}

func (s *TaskStateService) projectTaskCompletion(run agentmodel.AgentTaskRun, owner string, token int64, completion agentpersistence.AgentTaskRunCompletion) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	owner = strings.TrimSpace(owner)
	if run.Status != agentmodel.AgentTaskRunRunning || !run.Lease.Matches(owner, token) || !completion.Status.Terminal() {
		return agentmodel.AgentTaskRun{}, conflict("agent.task.terminal_fence_rejected")
	}
	now := s.now().UTC()
	run.Status, run.Outcome, run.Output = completion.Status, strings.TrimSpace(completion.Outcome), cloneTaskMap(completion.Output)
	run.RawEvidenceRef, run.LastErrorCode = strings.TrimSpace(completion.RawEvidenceRef), strings.TrimSpace(completion.ErrorCode)
	run.Evidence, run.Reconciliation, run.UpdatedAt, run.CompletedAt, run.Revision = completion.Evidence, completion.Reconciliation, now, &now, run.Revision+1
	if len(run.Attempts) > 0 {
		run.Attempts[len(run.Attempts)-1].FinishedAt = &now
		run.Attempts[len(run.Attempts)-1].ErrorCode = run.LastErrorCode
		run.Attempts[len(run.Attempts)-1].ExternalRunID = strings.TrimSpace(completion.ExternalRunID)
	}
	return run, nil
}

func (s *TaskStateService) MarkWorkflowCompletionDelivered(ctx context.Context, tenantID, runID string) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	run, found, err := s.Get(ctx, tenantID, runID)
	if err != nil || !found {
		return run, err
	}
	claimed, owned, err := s.claimWorkflowCompletionDelivery(ctx, run)
	if err != nil || !owned {
		return claimed, err
	}
	return s.markWorkflowCompletionDelivered(ctx, claimed)
}

// claimWorkflowCompletionDelivery is the cross-process ownership boundary for
// the external workflow callback. Both the normal executor and recovery worker
// must win this durable CAS before calling the Host.
func (s *TaskStateService) claimWorkflowCompletionDelivery(ctx context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.repository == nil || s.ports.workflowCompletion == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.workflow_completion_projection_unavailable")
	}
	if !run.Status.Terminal() || run.ProcessID == "" || !run.Reconciliation.Required {
		return run, false, conflict("agent.task.workflow_completion_not_pending")
	}
	now := s.now().UTC()
	if run.Reconciliation.State == "workflow_callback_delivering" {
		if run.Reconciliation.LastCheckedAt == nil || run.Reconciliation.LastCheckedAt.After(now.Add(-taskWorkflowCompletionDeliveryClaimTTL)) {
			return run, false, nil
		}
	} else if run.Reconciliation.State != "workflow_callback_pending" {
		return run, false, conflict("agent.task.workflow_completion_not_pending")
	}
	expectedRevision := run.Revision
	run.Reconciliation.State = "workflow_callback_delivering"
	run.Reconciliation.Reason = "workflow completion callback delivery is in progress"
	run.Reconciliation.LastCheckedAt = &now
	run.UpdatedAt, run.Revision = now, run.Revision+1
	updated, err := s.ports.workflowCompletion.ClaimTaskWorkflowCompletionDelivery(ctx, run, expectedRevision, now.Add(-taskWorkflowCompletionDeliveryClaimTTL))
	if err != nil || !updated {
		return run, false, err
	}
	return run, true, nil
}

func (s *TaskStateService) releaseWorkflowCompletionDelivery(ctx context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil || s.ports.workflowCompletion == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.workflow_completion_projection_unavailable")
	}
	if !run.Status.Terminal() || !run.Reconciliation.Required || run.Reconciliation.State != "workflow_callback_delivering" {
		return run, conflict("agent.task.workflow_completion_delivery_not_owned")
	}
	expectedRevision := run.Revision
	now := s.now().UTC()
	run.Reconciliation.State = "workflow_callback_pending"
	run.Reconciliation.Reason = "workflow completion callback has not been acknowledged"
	run.Reconciliation.LastCheckedAt = &now
	run.UpdatedAt, run.Revision = now, run.Revision+1
	updated, err := s.ports.workflowCompletion.ReleaseTaskWorkflowCompletionDelivery(ctx, run, expectedRevision)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	if !updated {
		return agentmodel.AgentTaskRun{}, conflict("agent.task.workflow_completion_delivery_conflict")
	}
	return run, nil
}

// markWorkflowCompletionDelivered records acknowledgement from the exact
// terminal projection that was delivered to the workflow Host. The execution
// path already owns that committed value, so reloading the whole Task Run here
// would turn one acknowledgement into another management-model read.
func (s *TaskStateService) markWorkflowCompletionDelivered(ctx context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	if !run.Status.Terminal() || run.Reconciliation.State != "workflow_callback_delivering" || !run.Reconciliation.Required {
		return run, conflict("agent.task.workflow_completion_not_terminal")
	}
	expectedRevision := run.Revision
	now := s.now().UTC()
	run.Reconciliation.Required = false
	run.Reconciliation.State = "workflow_callback_delivered"
	run.Reconciliation.Reason = ""
	run.Reconciliation.LastCheckedAt = &now
	run.UpdatedAt, run.Revision = now, run.Revision+1
	if s.ports.workflowCompletion == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.workflow_completion_projection_unavailable")
	}
	updated, err := s.ports.workflowCompletion.UpdateTaskWorkflowCompletionDelivered(ctx, run, expectedRevision)
	if err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	if !updated {
		return agentmodel.AgentTaskRun{}, conflict("agent.task.workflow_completion_state_conflict")
	}
	return run, nil
}

func (s *TaskStateService) RequestCancel(ctx context.Context, tenantID, runID, reason string) (agentmodel.AgentTaskRun, bool, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.repository_unavailable")
	}
	run, found, err := s.Get(ctx, tenantID, runID)
	if err != nil {
		return run, false, err
	} else if !found {
		return run, false, notFound("agent.task.not_found")
	}
	if run.Status.Terminal() || run.CancelRequestedAt != nil {
		return run, true, nil
	}
	now := s.now().UTC()
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return agentmodel.AgentTaskRun{}, false, badRequest("agent.task.cancel_reason_required")
	}
	if s.runtimeErr != nil {
		return agentmodel.AgentTaskRun{}, false, fmt.Errorf("initialize Task Run Runtime: %w", s.runtimeErr)
	}
	if s.runRuntime == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.run_runtime_unavailable")
	}
	if run.Status == agentmodel.AgentTaskRunPending || run.Status == agentmodel.AgentTaskRunRetryScheduled {
		expected := run.Status
		run.CancelRequestedAt, run.CancellationReason = &now, reason
		run.Status, run.Outcome, run.LastErrorCode = agentmodel.AgentTaskRunCancelled, "cancelled", "agent.task.cancelled"
		run.UpdatedAt, run.CompletedAt, run.Revision = now, &now, run.Revision+1
		if err = s.commitUnclaimedTaskCancellation(ctx, run, expected); err != nil {
			return agentmodel.AgentTaskRun{}, false, err
		}
		return run, false, nil
	}
	run, replayed, err := s.repository.RequestCancel(ctx, strings.TrimSpace(tenantID), strings.TrimSpace(runID), reason, now)
	if err != nil || run.Status != agentmodel.AgentTaskRunWaitingApproval || run.Approval == nil {
		return run, replayed, err
	}
	return s.resolveApprovalRun(ctx, run, agentpersistence.AgentTaskApprovalResolution{ProposalID: run.Approval.ProposalID, Decision: "cancelled", Actor: "system", Reason: run.CancellationReason})
}

func (s *TaskStateService) ExpireApprovals(ctx context.Context, tenantID string, before time.Time) (int, error) {
	if s == nil || s.repository == nil {
		return 0, unavailable("agent.task.repository_unavailable")
	}
	tenantID, before = strings.TrimSpace(tenantID), before.UTC()
	if !validTenant(tenantID) || before.IsZero() {
		return 0, badRequest("agent.task.approval_expiry_invalid")
	}
	if s.approvalPolicyErr != nil || s.approvalPolicy == nil {
		return 0, fmt.Errorf("initialize Task approval policy: %w", s.approvalPolicyErr)
	}
	if s.ports.approvalExpiry == nil {
		return 0, unavailable("agent.task.approval_expiry_batch_unavailable")
	}
	if s.ports.batchCommits == nil {
		return 0, unavailable("agent.task.approval_expiry_commit_unavailable")
	}
	candidates, err := s.ports.approvalExpiry.LoadExpiredTaskApprovals(ctx, tenantID, before, 500)
	if err != nil || len(candidates) == 0 {
		return 0, err
	}
	now := s.now().UTC()
	kernel := harness.NewStateMachineKernel()
	requests := make([]harness.CommitRequest, len(candidates))
	for index, candidate := range candidates {
		result, policyErr := s.approvalPolicy.Expire(candidate.Run, now)
		if policyErr != nil {
			return 0, fmt.Errorf("expire Task approval %q: %w", candidate.Run.ID, mapTaskApprovalPolicyError(policyErr))
		}
		failure, failureErr := harness.NewEffectFailure(harness.FailureClassDeadline, "agent.task.approval_timeout")
		if failureErr != nil {
			return 0, fmt.Errorf("compile Task approval timeout %q: %w", candidate.Run.ID, failureErr)
		}
		occurredAt := now.UnixMilli()
		if occurredAt < candidate.Committed.State.UpdatedAtUnixMilli() {
			occurredAt = candidate.Committed.State.UpdatedAtUnixMilli()
		}
		cancellation, cancellationErr := harness.NewCancellationCause(harness.CancellationKindTimeout, candidate.Run.Approval.ExpiresAt.UTC().UnixMilli())
		if cancellationErr != nil {
			return 0, fmt.Errorf("compile Task approval timeout origin %q: %w", candidate.Run.ID, cancellationErr)
		}
		decision, decisionErr := kernel.Advance(candidate.Committed.State, harness.TimeoutSignal{
			Sequence: candidate.Committed.State.Sequence() + 1, OccurredAt: occurredAt, Cause: failure,
			Cancellation: cancellation,
		})
		if decisionErr != nil {
			return 0, fmt.Errorf("compile Task approval timeout Decision %q: %w", candidate.Run.ID, decisionErr)
		}
		projection := enterprisetask.StateProjection{
			Run: result.Run, ExpectedStatus: agentmodel.AgentTaskRunWaitingApproval,
			LeaseOwner: candidate.Committed.Fence.Owner, Fence: candidate.Committed.Fence.Token,
		}
		payload, freezeErr := harness.FreezeInputSnapshot(enterprisetask.StateProjectionContract, 1, projection)
		if freezeErr != nil {
			return 0, fmt.Errorf("freeze Task approval timeout projection %q: %w", candidate.Run.ID, freezeErr)
		}
		requests[index] = harness.CommitRequest{
			RunNamespace: enterprisetask.RunNamespace, ScopeKey: enterprisetask.RunScopeKey(candidate.Run.TenantID),
			ExpectedRevision: candidate.Committed.Revision, Fence: candidate.Committed.Fence, Decision: decision,
			Projections: []harness.ProjectionMutation{{
				HandlerKey:     enterprisetask.StateProjectionHandlerKey,
				IdempotencyKey: taskProjectionIdempotencyKey(result.Run, decision.Transition.After.Sequence()), Payload: payload,
			}},
		}
	}
	receipts, err := s.ports.batchCommits.CommitDecisionBatch(ctx, requests)
	if err != nil {
		return 0, fmt.Errorf("commit expired Task approval batch: %w", err)
	}
	if len(receipts) != len(requests) {
		return 0, fmt.Errorf("expired Task approval batch receipt mapping is invalid")
	}
	for index, receipt := range receipts {
		if !receipt.Valid() || receipt.RunID != requests[index].Decision.Transition.After.RunID() || receipt.Revision != requests[index].ExpectedRevision+1 {
			return 0, fmt.Errorf("expired Task approval batch receipt at index %d is invalid", index)
		}
	}
	return len(receipts), nil
}

func (s *TaskStateService) OverrideOutput(ctx context.Context, tenantID, runID string, output map[string]any, actor agentpersistence.AgentTaskActor, reason string, audit agentpersistence.AgentTaskAuditAppender) (agentmodel.AgentTaskRun, error) {
	if s == nil || s.repository == nil {
		return agentmodel.AgentTaskRun{}, unavailable("agent.task.repository_unavailable")
	}
	reason, tenantID = strings.TrimSpace(reason), strings.TrimSpace(tenantID)
	if !actor.Known || strings.TrimSpace(actor.UserID) == "" || reason == "" || strings.TrimSpace(actor.TenantID) != tenantID {
		return agentmodel.AgentTaskRun{}, badRequest("agent.task.override_evidence_required")
	}
	run, found, err := s.Get(ctx, tenantID, runID)
	if err != nil {
		return run, err
	}
	if !found {
		return run, notFound("agent.task.not_found")
	}
	if !run.Status.Terminal() {
		return run, conflict("agent.task.override_terminal_required")
	}
	if audit == nil {
		return run, unavailable("agent.task.override_audit_unavailable")
	}
	now, expectedRevision := s.now().UTC(), run.Revision
	auditRef := "agent-task-override:" + run.ID + ":" + strconv.FormatInt(expectedRevision+1, 10)
	beforeHash, err := stableHash(run.Output)
	if err != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("hash previous Agent Task output: %w", err)
	}
	afterHash, err := stableHash(output)
	if err != nil {
		return agentmodel.AgentTaskRun{}, fmt.Errorf("hash replacement Agent Task output: %w", err)
	}
	request := agentpersistence.AgentTaskAuditRequest{Event: "agent_task_output_overridden", ObjectKey: "agent_task_run", RecordID: run.ID, Actor: actor, Summary: "Agent Task output manually overridden", Before: map[string]any{"output_hash": beforeHash}, After: map[string]any{"output_hash": afterHash}, Metadata: map[string]any{"audit_ref": auditRef, "reason": reason, "task_key": run.TaskKey, "task_version": run.TaskVersion, "process_id": run.ProcessID}}
	if err := audit.AppendAgentTaskAudit(ctx, request); err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	run.ManualOverrides = append(run.ManualOverrides, agentmodel.AgentTaskManualOverride{OriginalOutput: cloneTaskMap(run.Output), NewOutput: cloneTaskMap(output), Actor: actor.UserID, Reason: reason, AuditRef: auditRef, CreatedAt: now})
	run.Evidence.AuditRefs = append(run.Evidence.AuditRefs, auditRef)
	run.Output, run.UpdatedAt, run.Revision = cloneTaskMap(output), now, run.Revision+1
	if err := s.repository.SaveTerminalOverride(ctx, run, expectedRevision); err != nil {
		return agentmodel.AgentTaskRun{}, err
	}
	return run, nil
}

func (s *TaskStateService) Operate(ctx context.Context, tenantID, runID, kind, idempotencyKey, reason string, actor agentpersistence.AgentTaskActor, audit agentpersistence.AgentTaskAuditAppender) (agentmodel.AgentTaskRun, bool, error) {
	kind, idempotencyKey, reason = strings.TrimSpace(kind), strings.TrimSpace(idempotencyKey), strings.TrimSpace(reason)
	tenantID = strings.TrimSpace(tenantID)
	if s == nil || s.repository == nil || audit == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.operation_unavailable")
	}
	if !actor.Known || strings.TrimSpace(actor.TenantID) != tenantID || strings.TrimSpace(actor.UserID) == "" || idempotencyKey == "" || reason == "" {
		return agentmodel.AgentTaskRun{}, false, badRequest("agent.task.operation_evidence_required")
	}
	run, found, err := s.Get(ctx, tenantID, runID)
	if err != nil {
		return run, false, err
	}
	if !found {
		return run, false, notFound("agent.task.not_found")
	}
	for _, operation := range run.Operations {
		if operation.IdempotencyKey == idempotencyKey {
			if operation.Kind != kind {
				return run, false, conflict("backend.idempotency.key_reused")
			}
			return run, true, nil
		}
	}
	previousStatus, expectedRevision, now := run.Status, run.Revision, s.now().UTC()
	switch kind {
	case "retry":
		if run.Status != agentmodel.AgentTaskRunFailed && run.Status != agentmodel.AgentTaskRunDeadLetter && run.Status != agentmodel.AgentTaskRunCancelled {
			return run, false, conflict("agent.task.retry_state_invalid")
		}
		return run, false, conflict("agent.task.retry_requires_new_run")
	case "reconcile":
		if !run.Status.Terminal() || !run.Reconciliation.Required || strings.TrimSpace(run.Reconciliation.ExternalRunID) == "" {
			return run, false, conflict("agent.task.reconcile_state_invalid")
		}
		return run, false, conflict("agent.task.reconcile_requires_new_run")
	case "resolve":
		if !run.Status.Terminal() || !run.Reconciliation.Required {
			return run, false, conflict("agent.task.resolve_state_invalid")
		}
		run.Status, run.Outcome, run.LastErrorCode = agentmodel.AgentTaskRunManualReview, "manual_review", ""
		if run.ProcessID != "" {
			run.Reconciliation = agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "manual resolution has not been delivered to the workflow"}
		} else {
			run.Reconciliation.Required, run.Reconciliation.State, run.Reconciliation.Reason = false, "manually_resolved", reason
		}
	default:
		return run, false, badRequest("agent.task.operation_invalid")
	}
	auditRef := "agent-task-operation:" + run.ID + ":" + kind + ":" + strconv.FormatInt(expectedRevision+1, 10)
	request := agentpersistence.AgentTaskAuditRequest{Event: "agent_task_" + kind, ObjectKey: "agent_task_run", RecordID: run.ID, Actor: actor, Summary: "Agent Task operator action", Before: map[string]any{"status": previousStatus}, After: map[string]any{"status": run.Status}, Metadata: map[string]any{"audit_ref": auditRef, "reason": reason, "idempotency_key": idempotencyKey, "process_id": run.ProcessID}}
	if err := audit.AppendAgentTaskAudit(ctx, request); err != nil {
		return run, false, err
	}
	run.Operations = append(run.Operations, agentmodel.AgentTaskOperationEvidence{Kind: kind, IdempotencyKey: idempotencyKey, Actor: actor.UserID, Reason: reason, AuditRef: auditRef, CreatedAt: now})
	run.Evidence.AuditRefs = append(run.Evidence.AuditRefs, auditRef)
	run.UpdatedAt, run.Revision = now, run.Revision+1
	if err := s.repository.SaveOperationalTransition(ctx, run, previousStatus, expectedRevision); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	return run, false, nil
}

func validTenant(value string) bool {
	value = strings.TrimSpace(value)
	return value != "" && !strings.EqualFold(value, "default")
}

func validSystemScope(scope agentpersistence.SystemScope) bool {
	return strings.TrimSpace(scope.Kind) == agentpersistence.AgentSystemScopeKindGlobal && strings.TrimSpace(scope.Purpose) != ""
}

func cloneTaskMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = item
	}
	return out
}

func stableHash(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode stable hash input: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw)), nil
}

var _ agentpersistence.AgentTaskStateService = (*TaskStateService)(nil)
