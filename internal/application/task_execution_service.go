package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/definition"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/observability"
	"github.com/domainry/domainry-foundation/apperror"
	"github.com/domainry/domainry-foundation/logging"
	workerplatform "github.com/domainry/domainry-foundation/worker"
	identitysdk "github.com/domainry/domainry-identity-sdk"
)

type taskLocator struct{ workspaceID, runID string }

// TaskExecutionService is the Agent-owned durable asynchronous task
// capability. Start only persists and accepts a command; provider execution,
// polling, retries and the later Runtime completion notification happen on the
// Agent worker, outside the Runtime workflow call stack.
type TaskExecutionService struct {
	state             agentpersistence.AgentTaskStateService
	provider          agentsdk.TaskRunner
	workerID          string
	pollInterval      time.Duration
	leaseTTL          time.Duration
	wakeups           chan taskLocator
	attachmentStorage agentsdk.TaskAttachmentStorage
	runtimeID         string
	memoryProviders   []agentsdk.MemoryContextProvider
	memoryRanker      agentsdk.MemoryContextRanker
	memoryRuntimeID   string

	mu     sync.RWMutex
	host   modulehost.TaskHost
	cancel context.CancelFunc
	done   chan struct{}
}

var taskAttachmentIDPattern = regexp.MustCompile(`^att_[a-f0-9]{32}$`)

func NewTaskExecutionService(state agentpersistence.AgentTaskStateService, provider agentsdk.TaskRunner, workerID string) *TaskExecutionService {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		workerID = fmt.Sprintf("agent-worker-%d", time.Now().UnixNano())
	}
	return &TaskExecutionService{
		state: state, provider: provider, workerID: workerID,
		pollInterval: 500 * time.Millisecond, leaseTTL: 30 * time.Second,
		wakeups: make(chan taskLocator, 256), done: make(chan struct{}),
	}
}

// ConfigureAttachments binds the private byte store used by durable task
// inputs. It is startup-only configuration and must be called before workers
// or public task ingress are started.
func (s *TaskExecutionService) ConfigureAttachments(storage agentsdk.TaskAttachmentStorage, runtimeID string) error {
	if s == nil || storage == nil || strings.TrimSpace(runtimeID) == "" {
		return fmt.Errorf("Agent task attachment storage is incomplete")
	}
	s.attachmentStorage, s.runtimeID = storage, strings.TrimSpace(runtimeID)
	return nil
}

// ConfigureMemory binds Agent-owned personal and conversation-history memory.
// Product-owned project or business memory remains an optional provider on the
// current TaskHost and is merged under the task's definition policy.
func (s *TaskExecutionService) ConfigureMemory(providers []agentsdk.MemoryContextProvider, runtimeID string) error {
	if s == nil || len(providers) == 0 || strings.TrimSpace(runtimeID) == "" {
		return fmt.Errorf("Agent task memory provider is incomplete")
	}
	for _, provider := range providers {
		if provider == nil {
			return fmt.Errorf("Agent task memory provider is incomplete")
		}
	}
	s.mu.Lock()
	s.memoryProviders, s.memoryRuntimeID = append([]agentsdk.MemoryContextProvider(nil), providers...), strings.TrimSpace(runtimeID)
	s.mu.Unlock()
	return nil
}

// ConfigureMemoryRanker adds optional semantic relevance without changing
// provider ownership or authorization. Ranking failure degrades to the
// deterministic lexical selector and never fails an otherwise valid task.
func (s *TaskExecutionService) ConfigureMemoryRanker(ranker agentsdk.MemoryContextRanker) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.memoryRanker = ranker
	s.mu.Unlock()
}

func (s *TaskExecutionService) BindHost(host modulehost.TaskHost) error {
	if s == nil || host == nil {
		return fmt.Errorf("Agent task host is incomplete")
	}
	s.mu.Lock()
	s.host = host
	s.mu.Unlock()
	return nil
}

func (s *TaskExecutionService) StartWorker(parent context.Context) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(parent))
	s.cancel = cancel
	s.mu.Unlock()
	go s.loop(ctx)
}

func (s *TaskExecutionService) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
		<-s.done
	}
}

func (s *TaskExecutionService) Start(ctx context.Context, request agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	run, _, err := s.StartRun(ctx, request)
	if err != nil {
		return taskFailure(errorClass(err, "state"), errorCode(err, "agent.task.create_failed"), false), err
	}
	return taskResultFromRun(run), nil
}

// StartRun exposes the accepted persisted run to Agent-owned HTTP ingress so
// it can return the stable principal-readable task ID without decoding the
// internal service locator.
func (s *TaskExecutionService) StartRun(ctx context.Context, request agentsdk.TaskRequest) (agentmodel.AgentTaskRun, bool, error) {
	if !agentsdk.HasAuthorizedServiceAction(ctx, agentsdk.ActionAgentTaskExecutionStart, agentsdk.AgentRuntimeServiceAudience) {
		return agentmodel.AgentTaskRun{}, false, forbidden("agent.authorization.service_action_denied")
	}
	if s == nil || s.state == nil || s.provider == nil {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.capability_unavailable")
	}
	if err := definition.ValidateTaskRequest(request); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	attachments, err := normalizeTaskAttachments(request.Task.AttachmentSchema, request.Attachments)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, badRequest("agent.task.attachment_contract_mismatch")
	}
	request.Attachments = attachments
	if err := validateTaskInput(request.Task.InputSchema, request.Input, request.Attachments, request.Task.ExecutionLimits.MaxInputBytes); err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	attachments, err = s.persistTaskAttachments(ctx, request)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	maxAttempts := request.MaxAttempts
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	timeoutSeconds := request.Task.ExecutionLimits.TimeoutSeconds
	if !request.Deadline.IsZero() {
		remaining := time.Until(request.Deadline)
		if remaining > 0 {
			timeoutSeconds = int(remaining.Round(time.Second) / time.Second)
		}
	}
	run := agentmodel.AgentTaskRun{
		ID: strings.TrimSpace(request.TaskRunID), WorkspaceID: strings.TrimSpace(request.WorkspaceID),
		ProcessID: strings.TrimSpace(request.ProcessID), NodeInstanceID: strings.TrimSpace(request.NodeInstanceID), TaskKey: strings.TrimSpace(request.Task.Key), TaskVersion: strings.TrimSpace(request.Task.Version),
		Status: agentmodel.AgentTaskRunPending, Identity: request.Identity, Input: cloneTaskMap(request.Input), Attachments: attachments,
		MemoryPreference: request.MemoryPreference,
		MaxAttempts:      maxAttempts, TimeoutSeconds: timeoutSeconds,
		MaxToolCalls: agentTaskMaxToolCalls(request.Task.ExecutionLimits.MaxToolCalls), MaxCostUnits: execution.TaskCostBudgetUnits(request.Task.ExecutionLimits.CostBudget),
		IdempotencyKey: strings.TrimSpace(request.IdempotencyKey),
		Evidence: agentmodel.AgentTaskExecutionEvidence{
			TaskVersion: request.Task.Version, AgentKey: request.Task.AgentKey,
			Authorization: []agentmodel.AgentAuthorizationEvidence{{
				Decision: "allowed", Code: "agent.task.command_authorized",
				AuthorizationRevision: request.Identity.Execution.AuthorizationRevision,
				AllowedObjects:        append([]string(nil), request.AllowedObjects...),
				AllowedActions:        append([]string(nil), request.AllowedActions...),
				AllowedOutcomes:       append([]string(nil), request.AllowedOutcomes...),
				AllowedTools:          append([]string(nil), request.AllowedTools...),
			}},
		},
	}
	created, replayed, err := s.state.Create(ctx, run)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	if replayed && !sameTaskCommand(created, run) {
		return agentmodel.AgentTaskRun{}, false, conflict("agent.task.idempotency_conflict")
	}
	if !replayed || !created.Status.Terminal() {
		s.Wake(created.WorkspaceID, created.ID)
	}
	return created, replayed, nil
}

func sameTaskCommand(current, requested agentmodel.AgentTaskRun) bool {
	if current.ID != requested.ID || current.TaskKey != requested.TaskKey || current.TaskVersion != requested.TaskVersion || current.IdempotencyKey != requested.IdempotencyKey || current.Identity.Initiator != requested.Identity.Initiator {
		return false
	}
	left, leftErr := json.Marshal(map[string]any{"input": current.Input, "attachments": current.Attachments, "memory_preference": current.MemoryPreference})
	right, rightErr := json.Marshal(map[string]any{"input": requested.Input, "attachments": requested.Attachments, "memory_preference": requested.MemoryPreference})
	return leftErr == nil && rightErr == nil && string(left) == string(right)
}

func (s *TaskExecutionService) Poll(ctx context.Context, externalRunID, idempotencyKey string) (agentsdk.TaskResult, error) {
	if !agentsdk.HasAuthorizedServiceAction(ctx, agentsdk.ActionAgentTaskExecutionPoll, agentsdk.AgentRuntimeServiceAudience) {
		return taskFailure("authorization", "agent.authorization.service_action_denied", false), forbidden("agent.authorization.service_action_denied")
	}
	workspaceID, runID, ok := decodeTaskLocator(externalRunID)
	if !ok || s == nil || s.state == nil {
		return taskFailure("request_contract", "agent.task.locator_invalid", false), badRequest("agent.task.locator_invalid")
	}
	run, found, err := s.state.Get(ctx, workspaceID, runID)
	if err != nil {
		return taskFailure("state", "agent.task.read_failed", true), err
	}
	if !found {
		return agentsdk.TaskResult{Status: agentsdk.ProviderRunUnknown, ErrorClass: "not_found", ErrorCode: "agent.task.not_found"}, nil
	}
	if strings.TrimSpace(idempotencyKey) != "" && strings.TrimSpace(idempotencyKey) != run.IdempotencyKey {
		return taskFailure("request_contract", "agent.task.idempotency_mismatch", false), badRequest("agent.task.idempotency_mismatch")
	}
	if run.Status.Terminal() && run.ProcessID != "" && run.Reconciliation.Required && run.Reconciliation.State == "workflow_callback_pending" {
		if err := s.notifyWorkflow(ctx, run); err != nil {
			return taskResultFromRun(run), err
		}
	}
	return taskResultFromRun(run), nil
}

func (s *TaskExecutionService) Cancel(ctx context.Context, externalRunID, idempotencyKey string) (agentsdk.TaskResult, error) {
	if !agentsdk.HasAuthorizedServiceAction(ctx, agentsdk.ActionAgentTaskExecutionCancel, agentsdk.AgentRuntimeServiceAudience) {
		return taskFailure("authorization", "agent.authorization.service_action_denied", false), forbidden("agent.authorization.service_action_denied")
	}
	workspaceID, runID, ok := decodeTaskLocator(externalRunID)
	if !ok || s == nil || s.state == nil {
		return taskFailure("request_contract", "agent.task.locator_invalid", false), badRequest("agent.task.locator_invalid")
	}
	run, found, err := s.state.Get(ctx, workspaceID, runID)
	if err != nil || !found {
		return taskFailure("state", "agent.task.not_found", false), err
	}
	if strings.TrimSpace(idempotencyKey) != "" && strings.TrimSpace(idempotencyKey) != run.IdempotencyKey {
		return taskFailure("request_contract", "agent.task.idempotency_mismatch", false), badRequest("agent.task.idempotency_mismatch")
	}
	run, _, err = s.state.RequestCancel(ctx, workspaceID, runID, "capability cancellation requested")
	if err != nil {
		return taskFailure("state", "agent.task.cancel_failed", true), err
	}
	s.Wake(workspaceID, runID)
	return taskResultFromRun(run), nil
}

func (s *TaskExecutionService) Wake(workspaceID, runID string) {
	if s == nil || strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(runID) == "" {
		return
	}
	select {
	case s.wakeups <- taskLocator{workspaceID: strings.TrimSpace(workspaceID), runID: strings.TrimSpace(runID)}:
	default:
	}
}

func (s *TaskExecutionService) ResolveProposal(ctx context.Context, proposal agentsdk.AgentProposal, principal modulehost.Principal) error {
	if s == nil || s.state == nil {
		return unavailable("agent.task.capability_unavailable")
	}
	runID := strings.TrimSpace(fmt.Sprint(proposal.Metadata["task_run_id"]))
	if runID == "" || runID == "<nil>" {
		return nil
	}
	run, _, err := s.state.ResolveApproval(ctx, proposal.WorkspaceID, runID, agentpersistence.AgentTaskApprovalResolution{
		ProposalID: proposal.ProposalID, Decision: proposal.Status, Actor: principal.UserID,
		Reason: proposal.DecisionReason, Execution: cloneTaskMap(proposal.Execution),
	})
	if err != nil {
		return err
	}
	if run.Status.Terminal() && run.ProcessID != "" {
		run.Reconciliation = agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"}
		return s.notifyWorkflow(ctx, run)
	}
	return nil
}

func (s *TaskExecutionService) loop(ctx context.Context) {
	defer close(s.done)
	done := workerplatform.StartWakeableRecoveryLoop(ctx, workerplatform.Identity{Owner: "agent", Name: "task_execution"}, 5*time.Second, s.wakeups, s.processRecovery, s.processLocator)
	<-done
}

func (s *TaskExecutionService) processLocator(ctx context.Context, locator taskLocator) (workerplatform.TickResult, error) {
	if s.taskHost() == nil {
		return workerplatform.TickResult{}, nil
	}
	claim, found, err := s.state.ClaimTask(ctx, locator.workspaceID, locator.runID, s.workerID, s.leaseTTL)
	if err != nil {
		return workerplatform.TickResult{}, err
	}
	if !found {
		return workerplatform.TickResult{}, nil
	}
	err = s.executeClaim(ctx, claim)
	return workerplatform.TickResult{Worked: true, ProcessedCount: 1, Attempt: claim.Run.Attempt}, err
}

func (s *TaskExecutionService) processRecovery(ctx context.Context) (workerplatform.TickResult, error) {
	if s.taskHost() == nil {
		return workerplatform.TickResult{}, nil
	}
	result := workerplatform.TickResult{}
	scope := agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "agent_task_execution_recovery"}
	claim, found, err := s.state.ClaimNextForWorker(ctx, scope, s.workerID, s.leaseTTL)
	if err != nil {
		return result, err
	}
	if found {
		if err := s.executeClaim(ctx, claim); err != nil {
			return result, err
		}
		result.Worked = true
		result.ProcessedCount++
		result.Attempt = claim.Run.Attempt
	}
	pendingMemory, listErr := s.state.ListForWorker(ctx, scope, agentpersistence.AgentTaskRunFilter{MemoryCandidatesPending: true, Limit: 100})
	if listErr != nil {
		return result, listErr
	}
	for _, run := range pendingMemory {
		if _, recovered := s.recoverTaskMemoryCandidates(ctx, run); recovered {
			result.Worked = true
			result.ProcessedCount++
		}
	}
	terminal, listErr := s.state.ListForWorker(ctx, scope, agentpersistence.AgentTaskRunFilter{Statuses: []agentmodel.AgentTaskRunStatus{
		agentmodel.AgentTaskRunSucceeded, agentmodel.AgentTaskRunManualReview, agentmodel.AgentTaskRunRejected,
		agentmodel.AgentTaskRunNoResult, agentmodel.AgentTaskRunFailed, agentmodel.AgentTaskRunCancelled, agentmodel.AgentTaskRunDeadLetter,
	}, Limit: 100})
	if listErr != nil {
		return result, listErr
	}
	for _, run := range terminal {
		if run.ProcessID != "" && run.Reconciliation.Required && run.Reconciliation.State == "workflow_callback_pending" {
			if err := s.notifyWorkflow(ctx, run); err != nil {
				return result, err
			}
			result.Worked = true
			result.ProcessedCount++
		}
	}
	return result, nil
}

func (s *TaskExecutionService) executeClaim(parent context.Context, claim agentpersistence.AgentTaskClaim) (returnErr error) {
	run := claim.Run
	parent, runSpan := observability.StartAgent(parent, "agent.task.run", run.ID, run.Attempt)
	traceOutcome, traceCode := "", ""
	defer func() {
		if returnErr != nil {
			traceOutcome = "failed"
			if traceCode == "" {
				traceCode = errorCode(returnErr, "agent.task.execution_failed")
			}
		}
		observability.Finish(runSpan, traceOutcome, traceCode, returnErr)
	}()
	if run.CancelRequestedAt != nil {
		traceOutcome = "cancelled"
		return s.cancelClaim(parent, run, claim.Lease)
	}
	host := s.taskHost()
	if host == nil {
		return nil
	}
	authorization, err := authorizeTaskRun(parent, host, run)
	if err != nil {
		return errors.Join(err, s.failClaim(parent, run, claim.Lease, "authorization", errorCode(err, "agent.task.authorization_failed"), false))
	}
	reconcilingProvider := run.Reconciliation.Required && run.Reconciliation.State == "poll_required" && strings.TrimSpace(run.Reconciliation.ExternalRunID) != ""
	credential := ""
	if !reconcilingProvider {
		memoryContext, memoryErr := s.resolveTaskMemoryContext(parent, run, authorization)
		if memoryErr != nil {
			return errors.Join(memoryErr, s.failClaim(parent, run, claim.Lease, "memory", errorCode(memoryErr, "agent.task.memory_resolution_failed"), false))
		}
		if memoryContext != nil {
			run.MemoryContext = memoryContext
			run.Evidence.Memory = &agentsdk.AgentMemoryEvidence{
				SnapshotID: memoryContext.ID, ContentHash: memoryContext.ContentHash, ItemCount: len(memoryContext.Items),
				Receipts: append([]agentsdk.MemoryContextReceipt(nil), memoryContext.Receipts...), Ranking: memoryContext.Ranking,
			}
		}
		credential, err = host.IssueTaskCredential(parent, modulehost.TaskCredentialRequest{
			WorkspaceID: run.WorkspaceID, ProcessID: run.ProcessID, TaskRunID: run.ID,
			Principal: authorization.Principal, AllowedTools: append([]string(nil), authorization.AllowedTools...),
			TTLSeconds: taskCredentialTTL(run.TimeoutSeconds),
		})
		if err != nil {
			return errors.Join(err, s.failClaim(parent, run, claim.Lease, "credential", errorCode(err, "agent.task.credential_failed"), true))
		}
	}
	executionContext, cancel := context.WithCancel(parent)
	if run.TimeoutSeconds > 0 {
		executionContext, cancel = context.WithTimeout(parent, time.Duration(run.TimeoutSeconds)*time.Second)
	}
	defer cancel()
	heartbeatErrors := make(chan error, 1)
	stopHeartbeat := make(chan struct{})
	go s.heartbeat(executionContext, run, claim.Lease, stopHeartbeat, heartbeatErrors, cancel)
	var result agentsdk.TaskResult
	var externalRunID string
	var providerUncertain bool
	var executeErr error
	if reconcilingProvider {
		result, externalRunID, providerUncertain, executeErr = s.reconcileProvider(executionContext, run)
	} else {
		result, externalRunID, providerUncertain, executeErr = s.runProvider(executionContext, run, authorization, credential)
	}
	close(stopHeartbeat)
	// Billed model steps remain evidence even when generation or the final
	// output contract fails. Do not discard an attempted format correction's
	// usage simply because no business result may be accepted.
	if result.Model != "" {
		run.Evidence.Model = result.Model
	}
	if len(result.Usage) != 0 {
		run.Evidence.Usage = cloneTaskMap(result.Usage)
	}
	select {
	case heartbeatErr := <-heartbeatErrors:
		if heartbeatErr != nil {
			executeErr = heartbeatErr
		}
	default:
	}
	if providerUncertain && externalRunID != "" {
		if len(run.Attempts) > 0 {
			run.Attempts[len(run.Attempts)-1].ExternalRunID = externalRunID
		}
		now := time.Now().UTC()
		run.Reconciliation = agentmodel.AgentTaskReconciliation{
			Required: true, ExternalRunID: externalRunID, State: "provider_outcome_uncertain", LastCheckedAt: &now,
			Reason: "provider execution was accepted but its terminal outcome could not be confirmed",
		}
		if executeErr == nil {
			executeErr = fmt.Errorf("Agent provider outcome requires reconciliation")
		}
		logging.RecordFailure(parent, "agent_task_provider_reconciliation_required", executeErr, logging.Failure{Stage: "task_provider", Dependency: "task_runner"})
		return errors.Join(executeErr, s.failClaim(parent, run, claim.Lease, "provider", "agent.task.provider_outcome_uncertain", false))
	}
	if executeErr != nil {
		logging.RecordFailure(parent, "agent_task_provider_failed", executeErr, logging.Failure{Stage: "task_provider", Dependency: "task_runner"})
		if len(run.Attempts) > 0 {
			run.Attempts[len(run.Attempts)-1].ExternalRunID = externalRunID
		}
		return errors.Join(executeErr, s.failClaim(parent, run, claim.Lease, "provider", valueOrDefault(result.ErrorCode, errorCode(executeErr, "agent.task.execution_failed")), providerRetryable(result, executeErr)))
	}
	if reconcilingProvider {
		now := time.Now().UTC()
		run.Reconciliation = agentmodel.AgentTaskReconciliation{ExternalRunID: externalRunID, State: "provider_reconciled", LastCheckedAt: &now}
	}
	if result.Status == agentsdk.ProviderRunWaitingApproval {
		proposalID := strings.TrimSpace(result.ApprovalProposalID)
		if proposalID == "" || strings.TrimSpace(externalRunID) == "" || len(result.MemoryCandidates) != 0 {
			err := fmt.Errorf("Agent provider returned an invalid approval wait")
			return errors.Join(err, s.failClaim(parent, run, claim.Lease, "provider_contract", "agent.task.approval_wait_invalid", false))
		}
		run.Evidence.TaskVersion, run.Evidence.AgentKey = authorization.Task.Version, authorization.Task.AgentKey
		run.Evidence.Authorization = append(run.Evidence.Authorization, authorization.Evidence)
		run.RawEvidenceRef = stableHash(result.RawEvidence)
		if len(run.Attempts) > 0 {
			run.Attempts[len(run.Attempts)-1].ExternalRunID = externalRunID
		}
		traceOutcome = "waiting"
		_, err := s.state.WaitForApproval(parent, run, claim.Lease.Owner, claim.Lease.FencingToken, proposalID, run.Evidence)
		return err
	}
	if len(result.MemoryCandidates) != 0 && !validateTaskMemoryCandidates(result.MemoryCandidates, run, authorization.Task.Memory) {
		logging.RecordFailure(parent, "agent_task_memory_candidates_invalid", fmt.Errorf("task provider returned invalid memory candidates"), logging.Failure{Stage: "memory_candidate_validation", Dependency: "task_runner"})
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
	completion, completionErr := taskCompletion(authorization, result, externalRunID, run.Evidence)
	if completionErr != nil {
		return errors.Join(completionErr, s.failClaim(parent, run, claim.Lease, "output_validation", errorCode(completionErr, "agent.task.output_invalid"), false))
	}
	if run.ProcessID != "" {
		completion.Reconciliation = agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"}
	} else if reconcilingProvider {
		completion.Reconciliation = run.Reconciliation
	}
	completed, err := s.state.Complete(parent, run, claim.Lease.Owner, claim.Lease.FencingToken, completion)
	if err != nil {
		return err
	}
	if completed.Evidence.Memory != nil && len(completed.Evidence.Memory.Candidates) != 0 {
		receipts := s.submitTaskMemoryCandidates(parent, completed, authorization, completed.Evidence.Memory.Candidates)
		if memoryState, ok := s.state.(agentpersistence.AgentTaskMemoryStateService); ok && len(receipts) != 0 {
			if recorded, recordErr := memoryState.RecordMemoryCandidateReceipts(parent, completed, receipts); recordErr == nil {
				completed = recorded
			} else {
				logging.RecordFailure(parent, "agent_task_memory_receipts_failed", recordErr, logging.Failure{Stage: "memory_candidate_receipts", Dependency: "agent_state"})
			}
		}
	}
	if completed.ProcessID != "" {
		return s.notifyWorkflow(parent, completed)
	}
	return nil
}

func (s *TaskExecutionService) runProvider(ctx context.Context, run agentmodel.AgentTaskRun, authorization modulehost.TaskAuthorization, credential string) (agentsdk.TaskResult, string, bool, error) {
	attachments, err := s.materializeTaskAttachments(ctx, run)
	if err != nil {
		return taskFailure("attachment", errorCode(err, "agent.task.attachment_unavailable"), false), "", false, err
	}
	providerAttemptKey := taskProviderAttemptKey(run)
	request := agentsdk.TaskRequest{
		TaskRunID: run.ID, ProcessID: run.ProcessID, NodeInstanceID: run.NodeInstanceID, WorkspaceID: run.WorkspaceID,
		Task: authorization.Task, Identity: authorization.Identity, Input: cloneTaskMap(run.Input), Attachments: attachments,
		AllowedObjects:                append([]string(nil), authorization.Evidence.AllowedObjects...),
		AllowedActions:                append([]string(nil), authorization.Evidence.AllowedActions...),
		AllowedOutcomes:               append([]string(nil), authorization.Evidence.AllowedOutcomes...),
		AllowedTools:                  append([]string(nil), authorization.AllowedTools...),
		ReadTools:                     append([]agentsdk.ConversationToolDefinition(nil), authorization.ReadTools...),
		ExecutionCredential:           credential,
		IdempotencyKey:                strings.TrimSpace(run.IdempotencyKey),
		ProviderAttemptIdempotencyKey: providerAttemptKey,
		MemoryPreference:              run.MemoryPreference, MemoryContext: run.MemoryContext,
	}
	if run.TimeoutSeconds > 0 {
		request.Deadline = time.Now().UTC().Add(time.Duration(run.TimeoutSeconds) * time.Second)
	}
	attemptToolCalls, usedCost := 0, 0
	for _, call := range run.Evidence.ToolInvocations {
		if call.Attempt != run.Attempt {
			continue
		}
		attemptToolCalls++
		var costErr error
		usedCost, costErr = execution.AddCost(usedCost, call.CostUnits)
		if costErr != nil {
			return agentsdk.TaskResult{}, "", false, costErr
		}
	}
	ctx = execution.WithTaskBudget(ctx, execution.TaskBudget{Limit: execution.Budget{Calls: agentTaskMaxToolCalls(run.MaxToolCalls), Cost: agentTaskMaxCostUnits(run.MaxCostUnits)}, Used: execution.Usage{Calls: attemptToolCalls, Cost: usedCost}})
	result, err := s.provider.Start(ctx, request)
	externalRunID := strings.TrimSpace(result.ExternalRunID)
	if err != nil {
		return result, externalRunID, providerResultUncertain(result, externalRunID), err
	}
	return s.awaitProvider(ctx, result, externalRunID, providerAttemptKey)
}

func (s *TaskExecutionService) reconcileProvider(ctx context.Context, run agentmodel.AgentTaskRun) (agentsdk.TaskResult, string, bool, error) {
	externalRunID := strings.TrimSpace(run.Reconciliation.ExternalRunID)
	providerAttemptKey := taskProviderAttemptKey(run)
	result, err := s.provider.Poll(ctx, externalRunID, providerAttemptKey)
	if err != nil {
		return result, externalRunID, true, err
	}
	if returned := strings.TrimSpace(result.ExternalRunID); returned != "" && returned != externalRunID {
		return result, externalRunID, true, fmt.Errorf("Agent provider changed external run identity during reconciliation")
	}
	return s.awaitProvider(ctx, result, externalRunID, providerAttemptKey)
}

func taskProviderAttemptKey(run agentmodel.AgentTaskRun) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("agent-task-provider-attempt\x00%s\x00%s\x00%d", strings.TrimSpace(run.ID), strings.TrimSpace(run.IdempotencyKey), run.Attempt)))
	return "agent-task-attempt:" + hex.EncodeToString(digest[:])
}

func (s *TaskExecutionService) awaitProvider(ctx context.Context, result agentsdk.TaskResult, externalRunID, idempotencyKey string) (agentsdk.TaskResult, string, bool, error) {
	for result.Status == agentsdk.ProviderRunAccepted || result.Status == agentsdk.ProviderRunRunning {
		if externalRunID == "" {
			return result, "", false, fmt.Errorf("agent provider external run id is required")
		}
		select {
		case <-ctx.Done():
			return result, externalRunID, true, ctx.Err()
		case <-time.After(s.pollInterval):
		}
		polled, err := s.provider.Poll(ctx, externalRunID, idempotencyKey)
		if err != nil {
			return polled, externalRunID, true, err
		}
		if returned := strings.TrimSpace(polled.ExternalRunID); returned != "" && returned != externalRunID {
			return polled, externalRunID, true, fmt.Errorf("Agent provider changed external run identity while polling")
		}
		result = polled
	}
	return result, externalRunID, providerResultUncertain(result, externalRunID), nil
}

func providerResultUncertain(result agentsdk.TaskResult, externalRunID string) bool {
	if strings.TrimSpace(externalRunID) == "" {
		return false
	}
	switch result.Status {
	case agentsdk.ProviderRunCompleted, agentsdk.ProviderRunFailed, agentsdk.ProviderRunCancelled, agentsdk.ProviderRunWaitingApproval:
		return false
	default:
		return true
	}
}

func (s *TaskExecutionService) persistTaskAttachments(ctx context.Context, request agentsdk.TaskRequest) ([]agentsdk.TaskAttachment, error) {
	if len(request.Attachments) == 0 {
		return nil, nil
	}
	if len(request.Attachments) > agentsdk.TaskAttachmentMaxCount || s.attachmentStorage == nil || strings.TrimSpace(s.runtimeID) == "" {
		return nil, badRequest("agent.task.attachments_unavailable")
	}
	authority := taskAttachmentAuthority(s.runtimeID, request.WorkspaceID, request.Identity)
	if !authority.Known {
		return nil, forbidden("agent.task.attachment_access_denied")
	}
	out := make([]agentsdk.TaskAttachment, 0, len(request.Attachments))
	seen := map[string]bool{}
	for _, source := range request.Attachments {
		attachment := cloneTaskAttachment(source, false)
		if err := validateTaskAttachment(source, true); err != nil || seen[attachment.ID] {
			return nil, badRequest("agent.task.attachment_invalid")
		}
		seen[attachment.ID] = true
		if strings.TrimSpace(attachment.BodyRef) == "" {
			reference, err := s.attachmentStorage.PutAttachmentContent(ctx, attachment.ID, attachment.SHA256, source.Data, authority)
			if err != nil {
				return nil, err
			}
			attachment.BodyRef = reference
		}
		out = append(out, attachment)
	}
	return out, nil
}

func (s *TaskExecutionService) materializeTaskAttachments(ctx context.Context, run agentmodel.AgentTaskRun) ([]agentsdk.TaskAttachment, error) {
	if len(run.Attachments) == 0 {
		return nil, nil
	}
	if len(run.Attachments) > agentsdk.TaskAttachmentMaxCount || s.attachmentStorage == nil || strings.TrimSpace(s.runtimeID) == "" {
		return nil, unavailable("agent.task.attachments_unavailable")
	}
	authority := taskAttachmentAuthority(s.runtimeID, run.WorkspaceID, run.Identity)
	if !authority.Known {
		return nil, forbidden("agent.task.attachment_access_denied")
	}
	out := make([]agentsdk.TaskAttachment, 0, len(run.Attachments))
	for _, frozen := range run.Attachments {
		if err := validateTaskAttachment(frozen, false); err != nil || strings.TrimSpace(frozen.BodyRef) == "" {
			return nil, unavailable("agent.task.attachment_identity_invalid")
		}
		raw, err := s.attachmentStorage.ReadAttachmentContent(ctx, frozen.ID, frozen.BodyRef, authority)
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(raw)
		if int64(len(raw)) != frozen.Bytes || hex.EncodeToString(digest[:]) != frozen.SHA256 {
			return nil, unavailable("agent.task.attachment_content_mismatch")
		}
		attachment := cloneTaskAttachment(frozen, false)
		attachment.BodyRef = ""
		attachment.Data = raw
		out = append(out, attachment)
	}
	return out, nil
}

func taskAttachmentAuthority(runtimeID, workspaceID string, identity agentsdk.ExecutionIdentity) agentsdk.ConversationAuthority {
	return agentsdk.ConversationAuthority{
		Known:     strings.TrimSpace(runtimeID) != "" && strings.TrimSpace(workspaceID) != "" && strings.TrimSpace(identity.Initiator.UserID) != "",
		RuntimeID: strings.TrimSpace(runtimeID), WorkspaceID: strings.TrimSpace(workspaceID), UserID: strings.TrimSpace(identity.Initiator.UserID),
		RoleKey: strings.TrimSpace(identity.Initiator.RoleKey),
	}
}

func validateTaskAttachment(attachment agentsdk.TaskAttachment, requireData bool) error {
	attachment.ID, attachment.Filename = strings.TrimSpace(attachment.ID), strings.TrimSpace(attachment.Filename)
	attachment.ContentType, attachment.SHA256 = strings.ToLower(strings.TrimSpace(attachment.ContentType)), strings.ToLower(strings.TrimSpace(attachment.SHA256))
	attachment.Detail = strings.ToLower(strings.TrimSpace(attachment.Detail))
	if attachment.Detail == "" {
		attachment.Detail = "auto"
	}
	if !taskAttachmentIDPattern.MatchString(attachment.ID) || attachment.Filename == "" || len([]byte(attachment.Filename)) > 255 || strings.ContainsAny(attachment.Filename, "/\\") || attachment.Bytes < 1 || attachment.Bytes > agentsdk.TaskAttachmentMaxBytes || len(attachment.SHA256) != 64 || (attachment.Detail != "auto" && attachment.Detail != "low" && attachment.Detail != "high") {
		return fmt.Errorf("invalid Agent task attachment identity")
	}
	for _, r := range attachment.Filename {
		if r == 0 || r < 0x20 || r >= 0x7f && r <= 0x9f {
			return fmt.Errorf("invalid Agent task attachment filename")
		}
	}
	if !agentsdk.SupportedTaskAttachmentContentType(attachment.ContentType) {
		return fmt.Errorf("unsupported Agent task attachment content type")
	}
	if _, err := hex.DecodeString(attachment.SHA256); err != nil {
		return fmt.Errorf("invalid Agent task attachment digest")
	}
	if requireData {
		digest := sha256.Sum256(attachment.Data)
		if int64(len(attachment.Data)) != attachment.Bytes || hex.EncodeToString(digest[:]) != attachment.SHA256 {
			return fmt.Errorf("Agent task attachment content mismatch")
		}
	}
	return nil
}

func taskAttachmentCountAllowed(schema *agentsdk.AgentTaskAttachmentSchema, count int) bool {
	if schema == nil {
		return count == 0
	}
	return count >= schema.MinItems && count <= schema.MaxItems
}

func normalizeTaskAttachments(schema *agentsdk.AgentTaskAttachmentSchema, attachments []agentsdk.TaskAttachment) ([]agentsdk.TaskAttachment, error) {
	if err := agentsdk.ValidateAgentTaskAttachmentSchema(schema); err != nil {
		return nil, err
	}
	if !taskAttachmentCountAllowed(schema, len(attachments)) {
		return nil, fmt.Errorf("Agent task attachment count does not match its contract")
	}
	if len(attachments) == 0 {
		return nil, nil
	}
	allowed := make(map[string]bool, len(schema.AllowedContentTypes))
	for _, contentType := range schema.AllowedContentTypes {
		allowed[contentType] = true
	}
	detail := strings.TrimSpace(schema.ImageDetail)
	if detail == "" {
		detail = "auto"
	}
	out := make([]agentsdk.TaskAttachment, 0, len(attachments))
	for _, source := range attachments {
		attachment := cloneTaskAttachment(source, true)
		if !allowed[attachment.ContentType] {
			return nil, fmt.Errorf("Agent task attachment content type is outside its contract")
		}
		if attachment.Bytes < 1 || attachment.Bytes > schema.MaxBytes {
			return nil, fmt.Errorf("Agent task attachment size is outside its contract")
		}
		attachment.Detail = detail
		out = append(out, attachment)
	}
	return out, nil
}

func cloneTaskAttachment(source agentsdk.TaskAttachment, data bool) agentsdk.TaskAttachment {
	out := source
	out.ID, out.Filename = strings.TrimSpace(source.ID), strings.TrimSpace(source.Filename)
	out.ContentType, out.SHA256 = strings.ToLower(strings.TrimSpace(source.ContentType)), strings.ToLower(strings.TrimSpace(source.SHA256))
	out.BodyRef, out.Detail = strings.TrimSpace(source.BodyRef), strings.ToLower(strings.TrimSpace(source.Detail))
	if out.Detail == "" {
		out.Detail = "auto"
	}
	out.Data = nil
	if data {
		out.Data = append([]byte(nil), source.Data...)
	}
	return out
}

func validateTaskInput(schema map[string]any, input map[string]any, attachments []agentsdk.TaskAttachment, maxBytes int) error {
	raw, err := json.Marshal(input)
	if err != nil {
		return err
	}
	total := int64(len(raw))
	for _, attachment := range attachments {
		total += attachment.Bytes
	}
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	if total > int64(maxBytes) {
		return fmt.Errorf("Agent task input exceeds %d bytes", maxBytes)
	}
	if strings.TrimSpace(fmt.Sprint(schema["type"])) != "object" {
		return fmt.Errorf("Agent task input schema must be an object")
	}
	schemaRaw, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	compiled, err := execution.CompileSchema(schemaRaw)
	if err != nil {
		return err
	}
	return execution.ValidateJSON(compiled, raw)
}

func (s *TaskExecutionService) heartbeat(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease, stop <-chan struct{}, failures chan<- error, cancel context.CancelFunc) {
	ticker := time.NewTicker(s.leaseTTL / 3)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-stop:
			return
		case <-ticker.C:
			result, err := s.state.Heartbeat(ctx, run.WorkspaceID, run.ID, lease.Owner, lease.FencingToken, s.leaseTTL)
			if err != nil || result.Lost {
				if err == nil {
					err = fmt.Errorf("Agent task lease lost")
				}
				select {
				case failures <- err:
				default:
				}
				cancel()
				return
			}
		}
	}
}

func (s *TaskExecutionService) failClaim(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease, class, code string, retryable bool) error {
	next := time.Now().UTC().Add(time.Second * time.Duration(1<<min(run.Attempt, 10)))
	if run.ProcessID != "" && (!retryable || run.Attempt >= run.MaxAttempts) && !run.Reconciliation.Required {
		run.Reconciliation = agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"}
	}
	failed, err := s.state.FailAttempt(ctx, run, lease.Owner, lease.FencingToken, class, code, retryable, next)
	if err != nil {
		return err
	}
	if failed.Status == agentmodel.AgentTaskRunRetryScheduled {
		time.AfterFunc(time.Until(next), func() { s.Wake(failed.WorkspaceID, failed.ID) })
		return nil
	}
	if failed.ProcessID != "" {
		return s.notifyWorkflow(ctx, failed)
	}
	return nil
}

func (s *TaskExecutionService) cancelClaim(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease) error {
	externalID := latestProviderRunID(run)
	var cancelErr error
	if externalID != "" {
		_, cancelErr = s.provider.Cancel(ctx, externalID, run.IdempotencyKey)
	}
	completion := agentpersistence.AgentTaskRunCompletion{
		Status: agentmodel.AgentTaskRunCancelled, Outcome: "cancelled", ErrorCode: "agent.task.cancelled",
		Evidence: run.Evidence,
	}
	if run.ProcessID != "" {
		completion.Reconciliation = agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"}
	}
	completed, err := s.state.Complete(ctx, run, lease.Owner, lease.FencingToken, completion)
	if err != nil {
		return errors.Join(cancelErr, err)
	}
	if completed.ProcessID != "" {
		return errors.Join(cancelErr, s.notifyWorkflow(ctx, completed))
	}
	return cancelErr
}

func (s *TaskExecutionService) notifyWorkflow(ctx context.Context, run agentmodel.AgentTaskRun) error {
	host := s.taskHost()
	if host == nil || run.ProcessID == "" || !run.Status.Terminal() {
		return nil
	}
	if s.state == nil {
		return unavailable("agent.task.repository_unavailable")
	}
	// Tool calls commit independently under the task fence. SaveRunning merges
	// their ledger into storage, but its caller's value can still predate those
	// commits. Notify from the authoritative terminal run, on success, failure,
	// cancellation and reconciliation alike; never acknowledge a stale snapshot.
	committed, found, err := s.state.Get(ctx, run.WorkspaceID, run.ID)
	if err != nil {
		return err
	}
	if !found || committed.ID != run.ID || committed.WorkspaceID != run.WorkspaceID || committed.ProcessID != run.ProcessID || committed.NodeInstanceID != run.NodeInstanceID || committed.TaskKey != run.TaskKey || committed.TaskVersion != run.TaskVersion || !committed.Status.Terminal() {
		return unavailable("agent.task.workflow_completion_state_unavailable")
	}
	run = committed
	err = host.CompleteWorkflowTask(ctx, modulehost.WorkflowTaskCompletion{
		WorkspaceID: run.WorkspaceID, TaskRunID: run.ID, ProcessID: run.ProcessID, NodeInstanceID: run.NodeInstanceID,
		TaskKey: run.TaskKey, TaskVersion: run.TaskVersion, Identity: run.Identity,
		Status: string(run.Status), Outcome: run.Outcome, Output: cloneTaskMap(run.Output), ErrorCode: run.LastErrorCode, Evidence: run.Evidence,
	})
	if err != nil {
		return err
	}
	_, err = s.state.MarkWorkflowCompletionDelivered(ctx, run.WorkspaceID, run.ID)
	return err
}

func (s *TaskExecutionService) taskHost() modulehost.TaskHost {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.host
}

func taskCompletion(authorization modulehost.TaskAuthorization, result agentsdk.TaskResult, externalRunID string, evidence agentmodel.AgentTaskExecutionEvidence) (agentpersistence.AgentTaskRunCompletion, error) {
	switch result.Status {
	case agentsdk.ProviderRunCompleted:
		if !containsString(authorization.Evidence.AllowedOutcomes, result.Outcome) {
			return agentpersistence.AgentTaskRunCompletion{}, fmt.Errorf("Agent task outcome is not authorized")
		}
		if err := validateTaskOutput(authorization.Task.OutputSchema, result.Output, authorization.Task.ExecutionLimits.MaxOutputBytes); err != nil {
			return agentpersistence.AgentTaskRunCompletion{}, err
		}
		evidence.TaskVersion, evidence.AgentKey, evidence.Model, evidence.Usage = authorization.Task.Version, authorization.Task.AgentKey, result.Model, cloneTaskMap(result.Usage)
		evidence.Authorization = append(evidence.Authorization, authorization.Evidence)
		return agentpersistence.AgentTaskRunCompletion{
			Status: taskStatusForOutcome(result.Outcome), Outcome: result.Outcome, Output: cloneTaskMap(result.Output), ExternalRunID: externalRunID,
			RawEvidenceRef: stableHash(result.RawEvidence), Evidence: evidence,
		}, nil
	case agentsdk.ProviderRunCancelled:
		return agentpersistence.AgentTaskRunCompletion{Status: agentmodel.AgentTaskRunCancelled, Outcome: "cancelled", ErrorCode: "agent.task.cancelled", Evidence: evidence}, nil
	case agentsdk.ProviderRunFailed:
		return agentpersistence.AgentTaskRunCompletion{}, fmt.Errorf("%s", valueOrDefault(result.ErrorCode, "agent.task.provider_failed"))
	default:
		return agentpersistence.AgentTaskRunCompletion{}, fmt.Errorf("Agent provider returned unknown status %q", result.Status)
	}
}

func taskResultFromRun(run agentmodel.AgentTaskRun) agentsdk.TaskResult {
	result := agentsdk.TaskResult{ExternalRunID: encodeTaskLocator(run.WorkspaceID, run.ID), Outcome: run.Outcome, Output: cloneTaskMap(run.Output), ErrorCode: run.LastErrorCode, Usage: cloneTaskMap(run.Evidence.Usage)}
	switch run.Status {
	case agentmodel.AgentTaskRunPending, agentmodel.AgentTaskRunRetryScheduled:
		result.Status = agentsdk.ProviderRunAccepted
	case agentmodel.AgentTaskRunRunning:
		result.Status = agentsdk.ProviderRunRunning
	case agentmodel.AgentTaskRunWaitingApproval:
		result.Status = agentsdk.ProviderRunWaitingApproval
		if run.Approval != nil {
			result.ApprovalProposalID = run.Approval.ProposalID
		}
	case agentmodel.AgentTaskRunSucceeded, agentmodel.AgentTaskRunManualReview, agentmodel.AgentTaskRunRejected, agentmodel.AgentTaskRunNoResult:
		result.Status = agentsdk.ProviderRunCompleted
	case agentmodel.AgentTaskRunCancelled:
		result.Status = agentsdk.ProviderRunCancelled
	case agentmodel.AgentTaskRunFailed, agentmodel.AgentTaskRunDeadLetter:
		result.Status, result.ErrorClass = agentsdk.ProviderRunFailed, "execution"
	default:
		result.Status = agentsdk.ProviderRunUnknown
	}
	return result
}

func taskFailure(class, code string, retryable bool) agentsdk.TaskResult {
	return agentsdk.TaskResult{Status: agentsdk.ProviderRunFailed, ErrorClass: class, ErrorCode: code, Retryable: retryable}
}

func encodeTaskLocator(workspaceID, runID string) string {
	return strings.TrimSpace(workspaceID) + "/" + strings.TrimSpace(runID)
}
func decodeTaskLocator(value string) (string, string, bool) {
	parts := strings.SplitN(strings.TrimSpace(value), "/", 2)
	returnPart := len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[1]) != ""
	if !returnPart {
		return "", "", false
	}
	return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), true
}

func latestProviderRunID(run agentmodel.AgentTaskRun) string {
	for index := len(run.Attempts) - 1; index >= 0; index-- {
		if value := strings.TrimSpace(run.Attempts[index].ExternalRunID); value != "" {
			return value
		}
	}
	return strings.TrimSpace(run.Reconciliation.ExternalRunID)
}

func taskCredentialTTL(timeoutSeconds int) int {
	if timeoutSeconds <= 0 {
		return 300
	}
	if timeoutSeconds > 900 {
		return 900
	}
	return timeoutSeconds
}

func taskStatusForOutcome(outcome string) agentmodel.AgentTaskRunStatus {
	switch strings.TrimSpace(outcome) {
	case "success":
		return agentmodel.AgentTaskRunSucceeded
	case "manual_review":
		return agentmodel.AgentTaskRunManualReview
	case "rejected":
		return agentmodel.AgentTaskRunRejected
	case "no_result":
		return agentmodel.AgentTaskRunNoResult
	default:
		return agentmodel.AgentTaskRunFailed
	}
}

func validateTaskOutput(schema map[string]any, output map[string]any, maxBytes int) error {
	raw, err := json.Marshal(output)
	if err != nil {
		return err
	}
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	if len(raw) > maxBytes {
		return fmt.Errorf("Agent task output exceeds %d bytes", maxBytes)
	}
	if strings.TrimSpace(fmt.Sprint(schema["type"])) != "object" {
		return fmt.Errorf("Agent task output schema must be an object")
	}
	schemaRaw, err := json.Marshal(schema)
	if err != nil {
		return err
	}
	compiled, err := execution.CompileSchema(schemaRaw)
	if err != nil {
		return err
	}
	return execution.ValidateJSON(compiled, raw)
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if strings.TrimSpace(value) == strings.TrimSpace(target) {
			return true
		}
	}
	return false
}

func providerRetryable(result agentsdk.TaskResult, err error) bool {
	return result.Retryable || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func errorCode(err error, fallback string) string {
	if err == nil {
		return strings.TrimSpace(fallback)
	}
	type coded interface{ ErrorCode() string }
	if value, ok := err.(coded); ok && strings.TrimSpace(value.ErrorCode()) != "" {
		return strings.TrimSpace(value.ErrorCode())
	}
	var appError *apperror.AppError
	if errors.As(err, &appError) {
		if code := strings.TrimSpace(appError.ErrorCode()); code != "" {
			return code
		}
	}
	var identityError *identitysdk.Error
	if errors.As(err, &identityError) && strings.TrimSpace(identityError.Code) != "" {
		return strings.TrimSpace(identityError.Code)
	}
	return strings.TrimSpace(fallback)
}

func errorClass(err error, fallback string) string {
	if err == nil {
		return strings.TrimSpace(fallback)
	}
	var structured *agentsdk.Error
	if errors.As(err, &structured) && strings.TrimSpace(string(structured.Class)) != "" {
		return strings.TrimSpace(string(structured.Class))
	}
	return strings.TrimSpace(fallback)
}

func valueOrDefault(value, fallback string) string {
	if strings.TrimSpace(value) != "" {
		return strings.TrimSpace(value)
	}
	return strings.TrimSpace(fallback)
}

var _ agentsdk.TaskRunner = (*TaskExecutionService)(nil)
