package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/definition"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-agent/internal/observability"
	"github.com/domainry/domainry-foundation/apperror"
	"github.com/domainry/domainry-foundation/logging"
	identitysdk "github.com/domainry/domainry-identity-sdk"
)

// TaskExecutionService is the Agent-owned durable asynchronous task
// capability. Start only persists and accepts a command; provider execution,
// polling, retries and the later Runtime completion notification happen on the
// Agent worker, outside the Runtime workflow call stack.
type TaskExecutionService struct {
	state                agentpersistence.AgentTaskStateService
	ports                taskExecutionPorts
	attachments          *taskAttachmentCoordinator
	modelSnapshot        enterprisetask.ModelSnapshotProvider
	runSource            *taskRunExecutionSourceAdapter
	runCompiler          *enterprisetask.RunCompiler
	handlerDigest        agentharness.Digest
	releaseDigest        agentharness.Digest
	releaseSet           bool
	handlerErr           error
	effectResourceLimits execution.EffectResourceLimits

	mu            sync.RWMutex
	executionWake func(RunExecutionLocator)
}

type taskProviderEffectSessionState interface {
	openTaskProviderEffectSession(context.Context, agentmodel.AgentTaskRun, string, int64) (*execution.RunSession, error)
	compileTaskTerminalProjection(agentmodel.AgentTaskRun, string, int64, agentpersistence.AgentTaskRunCompletion, uint64) (agentmodel.AgentTaskRun, execution.DecisionParticipants, error)
}

type taskCurrentEffectSessionState interface {
	openCurrentTaskEffectSession(context.Context, agentmodel.AgentTaskRun) (*execution.RunSession, error)
}

type taskWorkflowCommittedState interface {
	claimWorkflowCompletionDelivery(context.Context, agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, bool, error)
	releaseWorkflowCompletionDelivery(context.Context, agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error)
	markWorkflowCompletionDelivered(context.Context, agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error)
}

type taskExecutionProjectionState interface {
	loadTaskExecutionProjection(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error)
}

type claimedTaskExecutionContextKey struct{}

func withClaimedTaskExecution(ctx context.Context, run agentmodel.AgentTaskRun) context.Context {
	return context.WithValue(ctx, claimedTaskExecutionContextKey{}, run)
}

func claimedTaskExecution(ctx context.Context, reference enterprisetask.ProviderEffectReference) (agentmodel.AgentTaskRun, bool) {
	if ctx == nil {
		return agentmodel.AgentTaskRun{}, false
	}
	run, ok := ctx.Value(claimedTaskExecutionContextKey{}).(agentmodel.AgentTaskRun)
	if !ok || run.ID != reference.TaskRunID || run.TenantID != reference.TenantID || run.Status != agentmodel.AgentTaskRunRunning {
		return agentmodel.AgentTaskRun{}, false
	}
	return run, true
}

// taskProviderEffectCoordinator owns the durable Provider Effect session and
// settlement protocol. It does not own Task claim, retry or product projection
// decisions.
type taskProviderEffectCoordinator struct {
	state            agentpersistence.AgentTaskStateService
	providerSessions taskProviderEffectSessionState
	currentSessions  taskCurrentEffectSessionState
	runtime          *execution.EffectRuntime
}

type taskProviderExecution struct {
	Result            agentsdk.TaskResult
	Authorization     modulehost.TaskAuthorization
	RawEvidenceRef    string
	FailureClass      agentharness.FailureClass
	ProviderUncertain bool
	Completed         *agentmodel.AgentTaskRun
	Err               error
}

// taskWorkflowNotifier owns the exact terminal callback protocol. Tool-bearing
// Tasks reload independently committed Tool evidence before delivery. Tasks
// without Tools already carry the exact committed terminal projection.
type taskWorkflowNotifier struct {
	state agentpersistence.AgentTaskStateService
	host  modulehost.TaskHost
}

type taskAttachmentCoordinator struct {
	mu        sync.RWMutex
	storage   agentsdk.TaskAttachmentStorage
	batch     TaskAttachmentBatchStorage
	runtimeID string
}

type TaskAttachmentPutItem struct {
	Index        int
	AttachmentID string
	SHA256       string
	Data         []byte
}

type TaskAttachmentPutResult struct {
	Index        int
	AttachmentID string
	BodyRef      string
	Err          error
}

type TaskAttachmentReadItem struct {
	Index        int
	AttachmentID string
	BodyRef      string
}

type TaskAttachmentReadResult struct {
	Index        int
	AttachmentID string
	Data         []byte
	Err          error
}

// TaskAttachmentBatchStorage is the explicit host capability required when a
// Task carries more than one attachment. Implementations must perform one
// backend batch operation and preserve item identity; looping over the singular
// TaskAttachmentStorage methods is not a valid implementation.
type TaskAttachmentBatchStorage interface {
	PutAttachmentContentBatch(context.Context, []TaskAttachmentPutItem, agentsdk.ConversationAuthority) ([]TaskAttachmentPutResult, error)
	ReadAttachmentContentBatch(context.Context, []TaskAttachmentReadItem, agentsdk.ConversationAuthority) ([]TaskAttachmentReadResult, error)
}

func (coordinator *taskAttachmentCoordinator) Configure(storage agentsdk.TaskAttachmentStorage, runtimeID string) error {
	if coordinator == nil || storage == nil || strings.TrimSpace(runtimeID) == "" {
		return fmt.Errorf("Agent task attachment storage is incomplete")
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.storage != nil || coordinator.runtimeID != "" {
		return fmt.Errorf("Agent task attachment storage is already configured")
	}
	coordinator.storage, coordinator.runtimeID = storage, strings.TrimSpace(runtimeID)
	coordinator.batch = executionCapabilityPort[TaskAttachmentBatchStorage](storage)
	return nil
}

func newTaskWorkflowNotifier(state agentpersistence.AgentTaskStateService, host modulehost.TaskHost) (*taskWorkflowNotifier, error) {
	if state == nil || host == nil {
		return nil, fmt.Errorf("Task workflow notifier is incomplete")
	}
	return &taskWorkflowNotifier{state: state, host: host}, nil
}

func notifyTaskWorkflow(ctx context.Context, notifier *taskWorkflowNotifier, run agentmodel.AgentTaskRun) error {
	if notifier == nil {
		return unavailable("agent.task.workflow_notifier_unavailable")
	}
	return notifier.Notify(ctx, run)
}

func newTaskProviderEffectCoordinator(state agentpersistence.AgentTaskStateService, ports taskExecutionPorts, runtime *execution.EffectRuntime) (*taskProviderEffectCoordinator, error) {
	if state == nil || ports.providerSessions == nil || ports.currentSessions == nil || runtime == nil {
		return nil, fmt.Errorf("Task provider Effect coordinator is incomplete")
	}
	return &taskProviderEffectCoordinator{state: state, providerSessions: ports.providerSessions, currentSessions: ports.currentSessions, runtime: runtime}, nil
}

var taskAttachmentIDPattern = regexp.MustCompile(`^att_[a-f0-9]{32}$`)

func NewTaskExecutionService(state agentpersistence.AgentTaskStateService, provider agentsdk.TaskRunner, workerID string) *TaskExecutionService {
	workerID = strings.TrimSpace(workerID)
	if workerID == "" {
		workerID = fmt.Sprintf("agent-worker-%d", time.Now().UnixNano())
	}
	ports := compileTaskExecutionPorts(state, provider)
	runSource := &taskRunExecutionSourceAdapter{
		state: state, provider: provider, workerID: workerID,
		pollInterval: 500 * time.Millisecond, leaseTTL: 30 * time.Second,
	}
	if state == nil {
		runSource.validationErr = fmt.Errorf("Task state is unavailable")
	} else {
		runSource.validationErr = ports.validateRequired(provider != nil)
		runSource.validator = ports.runtimeValidation
	}
	attachments := &taskAttachmentCoordinator{}
	runSource.attachments = attachments
	runSource.memory = newTaskMemoryCoordinatorWithPorts(state, ports)
	runSource.outcomes = newTaskClaimOutcomeCoordinatorWithPorts(state, ports, runSource.memory)
	service := &TaskExecutionService{
		state: state, ports: ports, attachments: attachments, runSource: runSource, runCompiler: enterprisetask.NewRunCompiler(),
		releaseDigest: agentharness.DevelopmentReleaseDigest(), effectResourceLimits: execution.DefaultEffectResourceLimits(),
	}
	service.handlerDigest, service.handlerErr = enterprisetask.EffectRuntimeSpecDigest()
	runSource.wakeBinder = service
	service.modelSnapshot = ports.modelSnapshot
	return service
}

// ConfigureEffectResourceLimits binds the existing Effect resource pools to
// the deployment worker topology before execution starts. In particular, Task
// model concurrency must not stay at the library default of four when the
// deployment explicitly provisions a larger Run worker pool.
func (s *TaskExecutionService) ConfigureEffectResourceLimits(limits execution.EffectResourceLimits) error {
	if s == nil || !limits.Valid() {
		return fmt.Errorf("Task Effect resource limits are invalid")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.executionWake != nil {
		return fmt.Errorf("Task Effect resource limits cannot change after Run execution starts")
	}
	s.effectResourceLimits = limits
	return nil
}

func (s *TaskExecutionService) ExecutionCapabilityDigest() agentharness.Digest {
	if s == nil {
		return ""
	}
	return s.ports.descriptor.Digest()
}

func (s *TaskExecutionService) ValidateExecutionCapabilities() error {
	if s == nil || s.runSource == nil {
		return fmt.Errorf("Task execution service is unavailable")
	}
	return s.ports.validateRequired(s.runSource.provider != nil)
}

// ConfigureReleaseDigest binds the immutable Release Manifest before any Run
// execution wake is installed. It is deliberately one-shot startup state.
func (s *TaskExecutionService) ConfigureReleaseDigest(digest agentharness.Digest) error {
	if s == nil || !digest.Valid() {
		return fmt.Errorf("Task Release Manifest digest is invalid")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.executionWake != nil {
		return fmt.Errorf("Task Release Manifest cannot change after Run execution starts")
	}
	if s.releaseSet {
		return fmt.Errorf("Task Release Manifest digest is already configured")
	}
	s.releaseDigest, s.releaseSet = digest, true
	return nil
}

func (s *TaskExecutionService) bindRunExecutionWake(wake func(RunExecutionLocator)) error {
	if s == nil || wake == nil {
		return fmt.Errorf("Task Run execution wake binding is incomplete")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.executionWake != nil {
		return fmt.Errorf("Task Run execution wake is already bound")
	}
	s.executionWake = wake
	return nil
}

// ConfigureAttachments binds the private byte store used by durable task
// inputs. It is startup-only configuration and must be called before workers
// or public task ingress are started.
func (s *TaskExecutionService) ConfigureAttachments(storage agentsdk.TaskAttachmentStorage, runtimeID string) error {
	if s == nil || s.attachments == nil {
		return fmt.Errorf("Agent task attachment storage is incomplete")
	}
	return s.attachments.Configure(storage, runtimeID)
}

// ConfigureMemory binds Agent-owned personal and conversation-history memory.
// Product-owned project or business memory remains an optional provider on the
// current TaskHost and is merged under the task's definition policy.
func (s *TaskExecutionService) ConfigureMemory(providers []agentsdk.MemoryContextProvider, runtimeID string) error {
	if s == nil || s.runSource == nil || len(providers) == 0 || strings.TrimSpace(runtimeID) == "" {
		return fmt.Errorf("Agent task memory provider is incomplete")
	}
	for _, provider := range providers {
		if provider == nil {
			return fmt.Errorf("Agent task memory provider is incomplete")
		}
	}
	return s.runSource.memory.ConfigureProviders(providers, runtimeID)
}

// ConfigureMemoryRanker adds optional semantic relevance without changing
// provider ownership or authorization. Ranking failure degrades to the
// deterministic lexical selector and never fails an otherwise valid task.
func (s *TaskExecutionService) ConfigureMemoryRanker(ranker agentsdk.MemoryContextRanker) {
	if s == nil || s.runSource == nil {
		return
	}
	s.runSource.memory.ConfigureRanker(ranker)
}

func (s *TaskExecutionService) BindHost(host modulehost.TaskHost) error {
	if s == nil || s.runSource == nil || host == nil {
		return fmt.Errorf("Agent task host is incomplete")
	}
	workflow, err := newTaskWorkflowNotifier(s.runSource.state, host)
	if err != nil {
		return err
	}
	var effectRuntime *execution.EffectRuntime
	if s.runSource.provider != nil {
		providerHandler, err := enterprisetask.NewProviderEffectHandler(s.runSource.provider, host, s.runSource, s.runSource.pollInterval)
		if err != nil {
			return fmt.Errorf("compile Task provider Effect Handler: %w", err)
		}
		cancelHandler, err := enterprisetask.NewProviderCancelEffectHandler(s.runSource.provider)
		if err != nil {
			return fmt.Errorf("compile Task provider Cancel Effect Handler: %w", err)
		}
		memoryHandler, err := enterprisetask.NewMemorySnapshotEffectHandler(host, s.runSource)
		if err != nil {
			return fmt.Errorf("compile Task Memory Snapshot Effect Handler: %w", err)
		}
		memoryCandidateHandler, err := enterprisetask.NewMemoryCandidateEffectHandler(host, s.runSource)
		if err != nil {
			return fmt.Errorf("compile Task Memory Candidate Effect Handler: %w", err)
		}
		registry, err := harnessports.NewEffectRegistry(providerHandler, cancelHandler, memoryHandler, memoryCandidateHandler)
		if err != nil {
			return fmt.Errorf("compile Task provider Effect Registry: %w", err)
		}
		s.mu.RLock()
		resourceLimits := s.effectResourceLimits
		s.mu.RUnlock()
		dispatcher, err := execution.NewEffectDispatcherWithResourceLimits(registry, resourceLimits)
		if err != nil {
			return fmt.Errorf("compile Task provider Effect Dispatcher: %w", err)
		}
		effectRuntime, err = execution.NewEffectRuntime(dispatcher, 5*time.Second)
		if err != nil {
			return fmt.Errorf("compile Task provider Effect Runtime: %w", err)
		}
		if s.handlerErr != nil || !s.handlerDigest.Valid() || effectRuntime.SpecDigest() != s.handlerDigest {
			return errors.Join(fmt.Errorf("Task Effect Runtime does not match its admission Handler manifest"), s.handlerErr)
		}
	}
	s.runSource.mu.Lock()
	defer s.runSource.mu.Unlock()
	if s.runSource.host != nil {
		return fmt.Errorf("Agent task host is already bound")
	}
	s.runSource.host = host
	if effectRuntime != nil {
		coordinator, err := newTaskProviderEffectCoordinator(s.runSource.state, s.ports, effectRuntime)
		if err != nil {
			s.runSource.host = nil
			return err
		}
		s.runSource.effects = coordinator
		if err = s.runSource.outcomes.BindEffects(coordinator); err != nil {
			s.runSource.host = nil
			s.runSource.effects = nil
			return fmt.Errorf("bind Task Memory Candidate Effect coordinator: %w", err)
		}
	}
	if err := s.runSource.memory.BindHost(host); err != nil {
		s.runSource.host = nil
		s.runSource.effects = nil
		return fmt.Errorf("bind Task Memory host: %w", err)
	}
	if err := s.runSource.outcomes.BindWorkflow(workflow); err != nil {
		s.runSource.host = nil
		s.runSource.effects = nil
		return fmt.Errorf("bind Task outcome workflow: %w", err)
	}
	return nil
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
	if s == nil || s.state == nil || s.modelSnapshot == nil || s.runSource == nil || s.runSource.provider == nil {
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
	attachments, err = s.attachments.Persist(ctx, request)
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
		ID: strings.TrimSpace(request.TaskRunID), TenantID: strings.TrimSpace(request.TenantID),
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
	envelopeRequest := request
	envelopeRequest.Attachments = attachments
	envelope, err := s.compileTaskRunEnvelope(ctx, envelopeRequest)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	admission, ok := s.state.(taskRunAdmissionState)
	if !ok {
		return agentmodel.AgentTaskRun{}, false, unavailable("agent.task.run_admission_unavailable")
	}
	created, replayed, err := admission.CreateTaskRun(ctx, run, envelope)
	if err != nil {
		return agentmodel.AgentTaskRun{}, false, err
	}
	if replayed && !sameTaskCommand(created, run) {
		return agentmodel.AgentTaskRun{}, false, conflict("agent.task.idempotency_conflict")
	}
	if !replayed || !created.Status.Terminal() {
		s.Wake(created.TenantID, created.ID)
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
	tenantID, runID, ok := decodeTaskLocator(externalRunID)
	if !ok || s == nil || s.state == nil {
		return taskFailure("request_contract", "agent.task.locator_invalid", false), badRequest("agent.task.locator_invalid")
	}
	run, found, err := s.state.Get(ctx, tenantID, runID)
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
		if s.runSource == nil {
			return taskResultFromRun(run), unavailable("agent.task.run_source_unavailable")
		}
		if err := s.runSource.outcomes.NotifyWorkflow(ctx, run); err != nil {
			return taskResultFromRun(run), err
		}
	}
	return taskResultFromRun(run), nil
}

func (s *TaskExecutionService) Cancel(ctx context.Context, externalRunID, idempotencyKey string) (agentsdk.TaskResult, error) {
	if !agentsdk.HasAuthorizedServiceAction(ctx, agentsdk.ActionAgentTaskExecutionCancel, agentsdk.AgentRuntimeServiceAudience) {
		return taskFailure("authorization", "agent.authorization.service_action_denied", false), forbidden("agent.authorization.service_action_denied")
	}
	tenantID, runID, ok := decodeTaskLocator(externalRunID)
	if !ok || s == nil || s.state == nil {
		return taskFailure("request_contract", "agent.task.locator_invalid", false), badRequest("agent.task.locator_invalid")
	}
	run, found, err := s.state.Get(ctx, tenantID, runID)
	if err != nil || !found {
		return taskFailure("state", "agent.task.not_found", false), err
	}
	if strings.TrimSpace(idempotencyKey) != "" && strings.TrimSpace(idempotencyKey) != run.IdempotencyKey {
		return taskFailure("request_contract", "agent.task.idempotency_mismatch", false), badRequest("agent.task.idempotency_mismatch")
	}
	run, _, err = s.state.RequestCancel(ctx, tenantID, runID, "capability cancellation requested")
	if err != nil {
		return taskFailure("state", "agent.task.cancel_failed", true), err
	}
	s.Wake(tenantID, runID)
	return taskResultFromRun(run), nil
}

func (s *TaskExecutionService) Wake(tenantID, runID string) {
	if s == nil || strings.TrimSpace(tenantID) == "" || strings.TrimSpace(runID) == "" {
		return
	}
	s.mu.RLock()
	wake := s.executionWake
	s.mu.RUnlock()
	if wake != nil {
		wake(RunExecutionLocator{Source: taskRunExecutionSource, TenantID: strings.TrimSpace(tenantID), RunID: strings.TrimSpace(runID)})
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
	run, _, err := s.state.ResolveApproval(ctx, proposal.TenantID, runID, agentpersistence.AgentTaskApprovalResolution{
		ProposalID: proposal.ProposalID, Decision: proposal.Status, Actor: principal.UserID,
		Reason: proposal.DecisionReason, Execution: cloneTaskMap(proposal.Execution),
	})
	if err != nil {
		return err
	}
	if run.Status.Terminal() && run.ProcessID != "" {
		run.Reconciliation = agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"}
		if s.runSource == nil {
			return unavailable("agent.task.run_source_unavailable")
		}
		return s.runSource.outcomes.NotifyWorkflow(ctx, run)
	}
	return nil
}

func (s *taskRunExecutionSourceAdapter) executeClaimedRun(parent context.Context, claim agentpersistence.AgentTaskClaim) (returnErr error) {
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
	if s.taskHost() == nil {
		return nil
	}
	if s.effects == nil {
		return unavailable("agent.task.provider_effect_unavailable")
	}
	if s.outcomes == nil {
		return unavailable("agent.task.outcome_coordinator_unavailable")
	}
	executed := s.effects.Execute(parent, run, claim.Lease)
	settlement, err := s.outcomes.Settle(parent, claim, executed)
	traceOutcome, traceCode = settlement.TraceOutcome, settlement.TraceCode
	return err
}

func (coordinator *taskProviderEffectCoordinator) Execute(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease) taskProviderExecution {
	if coordinator == nil || coordinator.state == nil || coordinator.runtime == nil {
		return taskProviderExecution{Err: unavailable("agent.task.provider_effect_unavailable")}
	}
	s := coordinator
	if s == nil || s.state == nil {
		return taskProviderExecution{Err: unavailable("agent.task.repository_unavailable")}
	}
	runtime := s.runtime
	state := s.providerSessions
	if state == nil {
		return taskProviderExecution{Err: unavailable("agent.task.provider_effect_state_unavailable")}
	}
	// The winning claim already returned the fenced Task projection. Carry it
	// through the in-process Effect call so ordinary execution does not reload
	// the same immutable input. Recovery/Reconcile has no such context value and
	// deliberately falls back to the durable execution projection.
	ctx = withClaimedTaskExecution(ctx, run)
	session, err := state.openTaskProviderEffectSession(ctx, run, lease.Owner, lease.FencingToken)
	if err != nil {
		return taskProviderExecution{Err: fmt.Errorf("open Task provider Effect session: %w", err)}
	}
	kernelAttempt := session.State().AttemptNumber()
	if kernelAttempt == 0 {
		return taskProviderExecution{Err: fmt.Errorf("Task provider Effect Kernel attempt is unavailable")}
	}
	providerAttemptKey := taskProviderAttemptKey(run, kernelAttempt)
	reference := enterprisetask.ProviderEffectReference{
		TaskRunID: run.ID, TenantID: run.TenantID, ProcessID: run.ProcessID, NodeInstanceID: run.NodeInstanceID,
		TaskKey: run.TaskKey, TaskVersion: run.TaskVersion, RunAttempt: int(kernelAttempt), ProviderAttempt: 1, Identity: run.Identity,
		PreviousEvidence:       append([]agentmodel.AgentAuthorizationEvidence(nil), run.Evidence.Authorization...),
		BusinessIdempotencyKey: strings.TrimSpace(run.IdempotencyKey), ProviderAttemptIdempotencyKey: providerAttemptKey,
	}
	if session.MemoryRead() {
		if err = coordinator.ensureTaskMemorySnapshotEffect(ctx, session, run, reference); err != nil {
			return taskProviderExecution{Err: err}
		}
	}
	effectID := taskProviderEffectID(run.ID, kernelAttempt)
	effect, err := enterprisetask.NewProviderEffectRequest(effectID, reference)
	if err != nil {
		return taskProviderExecution{Err: fmt.Errorf("compile Task provider Effect: %w", err)}
	}
	terminal := &taskProviderTerminalCompiler{state: state, session: session, run: run, lease: lease, results: newTaskResultProjector(), enabled: !session.MemoryRead()}
	batch, runErr := runtime.RunBatch(ctx, session, []agentharness.EffectRequest{effect}, execution.EffectDecisionParticipants{TerminalCompiler: terminal})
	if errors.Is(runErr, execution.ErrEffectAlreadySettled) {
		authorization, authorizationErr := loadTaskProviderEffectAuthorization(ctx, session, effect.ID)
		if authorizationErr != nil {
			return taskProviderExecution{Err: authorizationErr}
		}
		result, settledErr := restoreTaskEffect(session.State(), effect.ID)
		if settledErr != nil {
			return taskProviderExecution{Authorization: authorization, Err: settledErr}
		}
		outcome, decodeErr := enterprisetask.DecodeProviderEffectOutcome(result)
		if decodeErr != nil {
			return taskProviderExecution{Authorization: authorization, Err: fmt.Errorf("decode settled Task provider Effect: %w", decodeErr)}
		}
		return taskProviderExecution{Result: outcome.Result, Authorization: authorization, RawEvidenceRef: outcome.RawEvidenceRef, FailureClass: outcome.FailureClass, ProviderUncertain: result.Outcome() == agentharness.EffectOutcomeUncertain}
	}
	outcomes := batch.ExecutionOutcomes()
	if len(outcomes) != 1 || outcomes[0].Index != 0 || outcomes[0].EffectID != effect.ID {
		if runErr != nil {
			return taskProviderExecution{Err: runErr}
		}
		return taskProviderExecution{Err: fmt.Errorf("Task provider Effect outcome mapping is invalid")}
	}
	authorization, authorizationErr := taskProviderEffectAuthorization(batch, effect.ID)
	if authorizationErr != nil {
		return taskProviderExecution{Err: errors.Join(runErr, authorizationErr)}
	}
	item := outcomes[0]
	if !item.Result.Valid() {
		return taskProviderExecution{Authorization: authorization, Err: errors.Join(runErr, item.Err)}
	}
	outcome, decodeErr := enterprisetask.DecodeProviderEffectOutcome(item.Result)
	if decodeErr != nil {
		return taskProviderExecution{Authorization: authorization, Err: errors.Join(runErr, fmt.Errorf("decode Task provider Effect: %w", decodeErr))}
	}
	return taskProviderExecution{
		Result: outcome.Result, Authorization: authorization, RawEvidenceRef: outcome.RawEvidenceRef, FailureClass: outcome.FailureClass,
		ProviderUncertain: item.Result.Outcome() == agentharness.EffectOutcomeUncertain, Completed: terminal.Completed(), Err: errors.Join(runErr, item.Err),
	}
}

func (coordinator *taskProviderEffectCoordinator) ensureTaskMemorySnapshotEffect(ctx context.Context, session *execution.RunSession, run agentmodel.AgentTaskRun, reference enterprisetask.ProviderEffectReference) error {
	if coordinator == nil || coordinator.runtime == nil || session == nil {
		return unavailable("agent.task.memory_effect_unavailable")
	}
	attemptID := memoryAttemptID(run.ID, run.Attempt)
	effectID := taskMemorySnapshotEffectID(run.ID, uint32(reference.RunAttempt))
	request := enterprisetask.MemorySnapshotEffectRequest{Reference: reference, AttemptID: attemptID, FrozenAt: time.Now().UTC().UnixMilli()}
	effect, err := enterprisetask.NewMemorySnapshotEffectRequest(effectID, "agent-task-memory:"+attemptID, request)
	if err != nil {
		return fmt.Errorf("compile Task Memory Snapshot Effect: %w", err)
	}
	for _, snapshot := range session.State().Effects() {
		if snapshot.ID() != effectID {
			continue
		}
		committed := snapshot.Request()
		stored, decodeErr := enterprisetask.DecodeMemorySnapshotEffectRequest(committed)
		if decodeErr != nil || stored.Reference.TaskRunID != run.ID || stored.Reference.TenantID != run.TenantID || stored.Reference.RunAttempt != reference.RunAttempt || stored.AttemptID != attemptID {
			return errors.Join(fmt.Errorf("restore Task Memory Snapshot Effect %q", effectID), decodeErr)
		}
		effect = committed
		break
	}
	batch, runErr := coordinator.runtime.RunBatch(ctx, session, []agentharness.EffectRequest{effect}, execution.EffectDecisionParticipants{})
	if errors.Is(runErr, execution.ErrEffectAlreadySettled) {
		result, restoreErr := restoreTaskEffect(session.State(), effect.ID)
		if restoreErr != nil {
			return restoreErr
		}
		_, decodeErr := enterprisetask.DecodeMemorySnapshotEffectResult(result, attemptID)
		return decodeErr
	}
	if runErr != nil {
		return fmt.Errorf("execute Task Memory Snapshot Effect: %w", runErr)
	}
	outcomes := batch.ExecutionOutcomes()
	if len(outcomes) != 1 || outcomes[0].Index != 0 || outcomes[0].EffectID != effect.ID {
		return fmt.Errorf("Task Memory Snapshot Effect outcome mapping is invalid")
	}
	if outcomes[0].Err != nil {
		return outcomes[0].Err
	}
	_, err = enterprisetask.DecodeMemorySnapshotEffectResult(outcomes[0].Result, attemptID)
	return err
}

func taskMemorySnapshotEffectID(runID string, attempt uint32) agentharness.EffectID {
	digest := sha256.Sum256([]byte(fmt.Sprintf("agent-task-memory-snapshot-effect\x00%s\x00%d", strings.TrimSpace(runID), attempt)))
	return agentharness.EffectID("task_memory_snapshot_" + hex.EncodeToString(digest[:]))
}

func (coordinator *taskProviderEffectCoordinator) ExecuteMemoryCandidates(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease, candidates []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	if coordinator == nil || coordinator.state == nil || coordinator.runtime == nil || len(candidates) == 0 {
		return nil, unavailable("agent.task.memory_candidate_effect_unavailable")
	}
	state := coordinator.providerSessions
	if state == nil {
		return nil, unavailable("agent.task.provider_effect_state_unavailable")
	}
	session, err := state.openTaskProviderEffectSession(ctx, run, lease.Owner, lease.FencingToken)
	if err != nil {
		return nil, fmt.Errorf("open Task Memory Candidate Effect session: %w", err)
	}
	kernelAttempt := session.State().AttemptNumber()
	if kernelAttempt == 0 {
		return nil, fmt.Errorf("Task Memory Candidate Effect Kernel attempt is unavailable")
	}
	reference := taskProviderReference(run, kernelAttempt)
	effectID := taskMemoryCandidateEffectID(run.ID, kernelAttempt)
	effect, err := enterprisetask.NewMemoryCandidateEffectRequest(effectID, "agent-task-memory-candidates:"+taskProviderAttemptKey(run, kernelAttempt), enterprisetask.MemoryCandidateEffectRequest{
		Reference: reference, Candidates: append([]agentsdk.AgentMemoryCandidate(nil), candidates...),
	})
	if err != nil {
		return nil, fmt.Errorf("compile Task Memory Candidate Effect: %w", err)
	}
	for _, snapshot := range session.State().Effects() {
		if snapshot.ID() != effectID {
			continue
		}
		stored, decodeErr := enterprisetask.DecodeMemoryCandidateEffectRequest(snapshot.Request())
		if decodeErr != nil || stored.Reference.TaskRunID != run.ID || stored.Reference.RunAttempt != int(kernelAttempt) || !reflect.DeepEqual(stored.Candidates, candidates) {
			return nil, errors.Join(fmt.Errorf("restore Task Memory Candidate Effect %q", effectID), decodeErr)
		}
		effect = snapshot.Request()
		break
	}
	batch, runErr := coordinator.runtime.RunBatch(ctx, session, []agentharness.EffectRequest{effect}, execution.EffectDecisionParticipants{})
	if errors.Is(runErr, execution.ErrEffectAlreadySettled) {
		return restoreTaskMemoryCandidateEffect(session.State(), effectID, candidates)
	}
	outcomes := batch.ExecutionOutcomes()
	if len(outcomes) == 1 && outcomes[0].Index == 0 && outcomes[0].EffectID == effectID && outcomes[0].Result.Valid() && outcomes[0].Err == nil {
		receipts, decodeErr := enterprisetask.DecodeMemoryCandidateEffectResult(outcomes[0].Result)
		return receipts, errors.Join(runErr, decodeErr)
	}
	if terminal := taskMemoryCandidateTerminalFailure(session.State(), effectID); terminal != nil {
		return memoryCandidateDisposition(candidates, agentsdk.AgentMemoryCandidateNotSubmitted, errorCode(terminal, "memory_candidate_delivery_failed")), errors.Join(runErr, terminal)
	}
	if len(outcomes) == 1 {
		return nil, errors.Join(runErr, outcomes[0].Err)
	}
	return nil, errors.Join(runErr, fmt.Errorf("Task Memory Candidate Effect outcome mapping is invalid"))
}

func (coordinator *taskProviderEffectCoordinator) RestoreMemoryCandidateReceipts(ctx context.Context, run agentmodel.AgentTaskRun) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	if coordinator == nil || coordinator.state == nil || run.Evidence.Memory == nil || len(run.Evidence.Memory.Candidates) == 0 {
		return nil, unavailable("agent.task.memory_candidate_effect_unavailable")
	}
	state := coordinator.currentSessions
	if state == nil {
		return nil, unavailable("agent.task.provider_effect_state_unavailable")
	}
	session, err := state.openCurrentTaskEffectSession(ctx, run)
	if err != nil {
		return nil, fmt.Errorf("open current Task Memory Candidate Effect session: %w", err)
	}
	attempt := session.State().AttemptNumber()
	if attempt == 0 {
		return nil, fmt.Errorf("Task Memory Candidate Effect Kernel attempt is unavailable")
	}
	return restoreTaskMemoryCandidateEffect(session.State(), taskMemoryCandidateEffectID(run.ID, attempt), run.Evidence.Memory.Candidates)
}

func restoreTaskMemoryCandidateEffect(state agentharness.State, effectID agentharness.EffectID, candidates []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	result, err := restoreTaskEffect(state, effectID)
	if err == nil {
		return enterprisetask.DecodeMemoryCandidateEffectResult(result)
	}
	if terminal := taskMemoryCandidateTerminalFailure(state, effectID); terminal != nil {
		return memoryCandidateDisposition(candidates, agentsdk.AgentMemoryCandidateNotSubmitted, errorCode(terminal, "memory_candidate_delivery_failed")), terminal
	}
	return nil, err
}

func taskMemoryCandidateTerminalFailure(state agentharness.State, effectID agentharness.EffectID) error {
	for _, effect := range state.Effects() {
		if effect.ID() != effectID {
			continue
		}
		switch effect.State() {
		case agentharness.EffectStateFailed, agentharness.EffectStateCancelled, agentharness.EffectStateCompensationFailed:
			if failure := effect.Failure(); failure != nil {
				return taskProviderDurableFailure(*failure)
			}
			return fmt.Errorf("Task Memory Candidate Effect failed without a durable failure")
		default:
			return nil
		}
	}
	return nil
}

func taskMemoryCandidateEffectID(runID string, attempt uint32) agentharness.EffectID {
	digest := sha256.Sum256([]byte(fmt.Sprintf("agent-task-memory-candidate-effect\x00%s\x00%d", strings.TrimSpace(runID), attempt)))
	return agentharness.EffectID("task_memory_candidates_" + hex.EncodeToString(digest[:]))
}

func taskProviderReference(run agentmodel.AgentTaskRun, kernelAttempt uint32) enterprisetask.ProviderEffectReference {
	return enterprisetask.ProviderEffectReference{
		TaskRunID: run.ID, TenantID: run.TenantID, ProcessID: run.ProcessID, NodeInstanceID: run.NodeInstanceID,
		TaskKey: run.TaskKey, TaskVersion: run.TaskVersion, RunAttempt: int(kernelAttempt), ProviderAttempt: 1, Identity: run.Identity,
		PreviousEvidence:       append([]agentmodel.AgentAuthorizationEvidence(nil), run.Evidence.Authorization...),
		BusinessIdempotencyKey: strings.TrimSpace(run.IdempotencyKey), ProviderAttemptIdempotencyKey: taskProviderAttemptKey(run, kernelAttempt),
	}
}

func taskProviderEffectAuthorization(batch execution.EffectBatchRun, effectID agentharness.EffectID) (modulehost.TaskAuthorization, error) {
	preparation := batch.PreparationOutcomes()
	if len(preparation) != 1 || preparation[0].Index != 0 || preparation[0].EffectID != effectID || !preparation[0].Prepared.Valid() {
		return modulehost.TaskAuthorization{}, fmt.Errorf("Task provider Effect authorization mapping is invalid")
	}
	authorization, err := enterprisetask.DecodeProviderEffectAuthorization(preparation[0].Prepared)
	if err != nil {
		return modulehost.TaskAuthorization{}, fmt.Errorf("decode Task provider Effect authorization: %w", err)
	}
	return authorization, nil
}

func loadTaskProviderEffectAuthorization(ctx context.Context, session *execution.RunSession, effectID agentharness.EffectID) (modulehost.TaskAuthorization, error) {
	records, err := session.LoadPreparedEffects(ctx, []agentharness.EffectID{effectID})
	if err != nil {
		return modulehost.TaskAuthorization{}, fmt.Errorf("load settled Task provider Effect authorization: %w", err)
	}
	if len(records) != 1 || records[0].Index != 0 || records[0].EffectID != effectID {
		return modulehost.TaskAuthorization{}, fmt.Errorf("settled Task provider Effect authorization mapping is invalid")
	}
	authorization, err := enterprisetask.DecodeProviderEffectAuthorization(records[0].Prepared)
	if err != nil {
		return modulehost.TaskAuthorization{}, fmt.Errorf("decode settled Task provider Effect authorization: %w", err)
	}
	return authorization, nil
}

func restoreTaskEffect(state agentharness.State, effectID agentharness.EffectID) (harnessports.EffectResult, error) {
	for _, effect := range state.Effects() {
		if effect.ID() != effectID {
			continue
		}
		receipt := effect.Receipt()
		if receipt == nil {
			failure := effect.Failure()
			if failure == nil {
				return harnessports.EffectResult{}, fmt.Errorf("settled Task Effect has no receipt or failure")
			}
			return harnessports.EffectResult{}, taskProviderDurableFailure(*failure)
		}
		outcome := agentharness.EffectOutcomeSucceeded
		switch effect.State() {
		case agentharness.EffectStateSucceeded, agentharness.EffectStateCompensated:
		case agentharness.EffectStateFailed, agentharness.EffectStateCompensationFailed:
			outcome = agentharness.EffectOutcomeFailed
		case agentharness.EffectStateCancelled:
			outcome = agentharness.EffectOutcomeCancelled
		case agentharness.EffectStateUncertain:
			outcome = agentharness.EffectOutcomeUncertain
		default:
			return harnessports.EffectResult{}, fmt.Errorf("Task Effect state %q is not settled", effect.State())
		}
		result, err := harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
			Outcome: outcome, Receipt: receipt.Result(), ProviderOperation: receipt.ProviderOperationID(),
			IdempotencyReceipt: receipt.IdempotencyReceipt(), ExternalVersion: receipt.ExternalVersion(),
			Usage: receipt.Usage(), Failure: effect.Failure(),
		})
		if err != nil {
			return harnessports.EffectResult{}, fmt.Errorf("restore settled Task Effect: %w", err)
		}
		return result, nil
	}
	return harnessports.EffectResult{}, fmt.Errorf("settled Task Effect %q is missing", effectID)
}

func taskProviderDurableFailure(failure agentharness.EffectFailure) error {
	class := agentsdk.ErrorClassInternal
	retryable := false
	switch failure.Class() {
	case agentharness.FailureClassInvalidContract:
		class = agentsdk.ErrorClassBadRequest
	case agentharness.FailureClassAuthorization:
		class = agentsdk.ErrorClassForbidden
	case agentharness.FailureClassRetryable:
		class, retryable = agentsdk.ErrorClassUnavailable, true
	case agentharness.FailureClassDeadline:
		class = agentsdk.ErrorClassUnavailable
	}
	return &agentsdk.Error{Class: class, Code: failure.Code(), Retryable: retryable}
}

func taskProviderEffectID(runID string, attempt uint32) agentharness.EffectID {
	digest := sha256.Sum256([]byte(fmt.Sprintf("agent-task-provider-effect\x00%s\x00%d", strings.TrimSpace(runID), attempt)))
	return agentharness.EffectID("task_provider_" + hex.EncodeToString(digest[:]))
}

func (coordinator *taskProviderEffectCoordinator) Cancel(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease, externalRunID string) (enterprisetask.ProviderCancelOutcome, bool, error) {
	if coordinator == nil || coordinator.state == nil || coordinator.runtime == nil {
		return enterprisetask.ProviderCancelOutcome{}, false, unavailable("agent.task.provider_cancel_effect_unavailable")
	}
	s := coordinator
	if s == nil || s.state == nil || run.CancelRequestedAt == nil {
		return enterprisetask.ProviderCancelOutcome{}, false, unavailable("agent.task.provider_cancel_state_unavailable")
	}
	runtime := s.runtime
	state := s.providerSessions
	if state == nil {
		return enterprisetask.ProviderCancelOutcome{}, false, unavailable("agent.task.provider_cancel_effect_state_unavailable")
	}
	session, err := state.openTaskProviderEffectSession(ctx, run, lease.Owner, lease.FencingToken)
	if err != nil {
		return enterprisetask.ProviderCancelOutcome{}, false, fmt.Errorf("open Task provider Cancel Effect session: %w", err)
	}
	kernelAttempt := session.State().AttemptNumber()
	if kernelAttempt == 0 {
		return enterprisetask.ProviderCancelOutcome{}, false, fmt.Errorf("Task provider Cancel Effect Kernel attempt is unavailable")
	}
	requestedAt := run.CancelRequestedAt.UTC()
	reference := enterprisetask.ProviderCancelReference{
		TaskRunID: run.ID, TenantID: run.TenantID, ExternalRunID: strings.TrimSpace(externalRunID),
		RunAttempt: int(kernelAttempt), CancelAttempt: 1,
		ProviderCancelIdempotencyKey: taskProviderCancelKey(run, requestedAt), CancelRequestedAtUnixMilli: requestedAt.UnixMilli(),
		CancelReasonDigest: agentharness.NewDigest([]byte(strings.TrimSpace(run.CancellationReason))),
	}
	effect, err := enterprisetask.NewProviderCancelEffectRequest(taskProviderCancelEffectID(run.ID, requestedAt), reference)
	if err != nil {
		return enterprisetask.ProviderCancelOutcome{}, false, fmt.Errorf("compile Task provider Cancel Effect: %w", err)
	}
	batch, runErr := runtime.RunBatch(ctx, session, []agentharness.EffectRequest{effect}, execution.EffectDecisionParticipants{})
	if errors.Is(runErr, execution.ErrEffectAlreadySettled) {
		result, settledErr := restoreTaskEffect(session.State(), effect.ID)
		if settledErr != nil {
			return enterprisetask.ProviderCancelOutcome{}, false, settledErr
		}
		outcome, decodeErr := enterprisetask.DecodeProviderCancelEffectOutcome(result)
		if decodeErr != nil {
			return enterprisetask.ProviderCancelOutcome{}, false, fmt.Errorf("decode settled Task provider Cancel Effect: %w", decodeErr)
		}
		return outcome, result.Outcome() == agentharness.EffectOutcomeUncertain, nil
	}
	outcomes := batch.ExecutionOutcomes()
	if len(outcomes) != 1 || outcomes[0].Index != 0 || outcomes[0].EffectID != effect.ID {
		if runErr != nil {
			return enterprisetask.ProviderCancelOutcome{}, false, runErr
		}
		return enterprisetask.ProviderCancelOutcome{}, false, fmt.Errorf("Task provider Cancel Effect outcome mapping is invalid")
	}
	item := outcomes[0]
	if !item.Result.Valid() {
		return enterprisetask.ProviderCancelOutcome{}, false, errors.Join(runErr, item.Err)
	}
	outcome, decodeErr := enterprisetask.DecodeProviderCancelEffectOutcome(item.Result)
	if decodeErr != nil {
		return enterprisetask.ProviderCancelOutcome{}, false, errors.Join(runErr, fmt.Errorf("decode Task provider Cancel Effect: %w", decodeErr))
	}
	return outcome, item.Result.Outcome() == agentharness.EffectOutcomeUncertain, errors.Join(runErr, item.Err)
}

func taskProviderCancelKey(run agentmodel.AgentTaskRun, requestedAt time.Time) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("agent-task-provider-cancel\x00%s\x00%s\x00%d", strings.TrimSpace(run.ID), strings.TrimSpace(run.IdempotencyKey), requestedAt.UTC().UnixMilli())))
	return "agent-task-cancel:" + hex.EncodeToString(digest[:])
}

func taskProviderCancelEffectID(runID string, requestedAt time.Time) agentharness.EffectID {
	digest := sha256.Sum256([]byte(fmt.Sprintf("agent-task-provider-cancel-effect\x00%s\x00%d", strings.TrimSpace(runID), requestedAt.UTC().UnixMilli())))
	return agentharness.EffectID("task_provider_cancel_" + hex.EncodeToString(digest[:]))
}

// LoadTaskProviderEffectInput materializes the exact provider input only after
// EffectRuntime has committed the small ProviderEffectReference. The current
// Task projection remains the single source of truth for input and Memory;
// attachment content is digest-checked by materializeTaskAttachments.
func (s *taskRunExecutionSourceAdapter) LoadTaskProviderEffectInput(ctx context.Context, reference enterprisetask.ProviderEffectReference, authorization modulehost.TaskAuthorization) (enterprisetask.ProviderEffectInput, error) {
	if s == nil || s.state == nil {
		return enterprisetask.ProviderEffectInput{}, unavailable("agent.task.repository_unavailable")
	}
	run, found := claimedTaskExecution(ctx, reference)
	var err error
	if !found {
		executionState, ok := s.state.(taskExecutionProjectionState)
		if !ok {
			return enterprisetask.ProviderEffectInput{}, unavailable("agent.task.execution_projection_unavailable")
		}
		run, found, err = executionState.loadTaskExecutionProjection(ctx, reference.TenantID, reference.TaskRunID)
		if err != nil {
			return enterprisetask.ProviderEffectInput{}, fmt.Errorf("load Task provider projection: %w", err)
		}
	}
	if !found || run.Status != agentmodel.AgentTaskRunRunning || run.ID != reference.TaskRunID || run.TenantID != reference.TenantID ||
		run.ProcessID != reference.ProcessID || run.NodeInstanceID != reference.NodeInstanceID || run.TaskKey != reference.TaskKey || run.TaskVersion != reference.TaskVersion ||
		run.IdempotencyKey != reference.BusinessIdempotencyKey {
		return enterprisetask.ProviderEffectInput{}, conflict("agent.task.provider_input_state_invalid")
	}
	if s.memory == nil {
		return enterprisetask.ProviderEffectInput{}, unavailable("agent.task.memory_coordinator_unavailable")
	}
	memoryContext, err := s.memory.Resolve(ctx, run, authorization)
	if err != nil {
		return enterprisetask.ProviderEffectInput{}, fmt.Errorf("resolve Task provider Memory input: %w", err)
	}
	if s.attachments == nil {
		return enterprisetask.ProviderEffectInput{}, unavailable("agent.task.attachments_unavailable")
	}
	attachments, err := s.attachments.Materialize(ctx, run)
	if err != nil {
		return enterprisetask.ProviderEffectInput{}, fmt.Errorf("materialize Task provider attachments: %w", err)
	}
	attemptToolCalls, usedCost := 0, int64(0)
	for _, call := range run.Evidence.ToolInvocations {
		if call.Attempt != run.Attempt {
			continue
		}
		attemptToolCalls++
		usedCost, err = agentharness.AddBudgetValue(usedCost, int64(call.CostUnits), agentharness.BudgetDimensionCostUnits)
		if err != nil {
			return enterprisetask.ProviderEffectInput{}, fmt.Errorf("sum Task provider tool cost: %w", err)
		}
	}
	return enterprisetask.ProviderEffectInput{
		Input: cloneTaskMap(run.Input), Attachments: attachments, MemoryPreference: run.MemoryPreference, MemoryContext: memoryContext,
		TimeoutSeconds: run.TimeoutSeconds, MaxToolCalls: agentTaskMaxToolCalls(run.MaxToolCalls), MaxCostUnits: agentTaskMaxCostUnits(run.MaxCostUnits),
		UsedToolCalls: attemptToolCalls, UsedCostUnits: int(usedCost), CredentialTTL: taskCredentialTTL(run.TimeoutSeconds),
	}, nil
}

func (s *taskRunExecutionSourceAdapter) ResolveTaskMemorySnapshot(ctx context.Context, reference enterprisetask.ProviderEffectReference, authorization modulehost.TaskAuthorization, attemptID string, frozenAt int64) (*agentsdk.MemoryContextSnapshot, error) {
	if s == nil || s.state == nil || s.memory == nil {
		return nil, unavailable("agent.task.memory_coordinator_unavailable")
	}
	run, found, err := s.state.Get(ctx, reference.TenantID, reference.TaskRunID)
	if err != nil {
		return nil, fmt.Errorf("load Task Memory projection: %w", err)
	}
	if !found || run.Status != agentmodel.AgentTaskRunRunning || run.ID != reference.TaskRunID || run.TenantID != reference.TenantID || run.ProcessID != reference.ProcessID || run.NodeInstanceID != reference.NodeInstanceID || run.TaskKey != reference.TaskKey || run.TaskVersion != reference.TaskVersion || run.IdempotencyKey != reference.BusinessIdempotencyKey {
		return nil, conflict("agent.task.memory_input_state_invalid")
	}
	snapshot, err := s.memory.ResolveAt(ctx, run, authorization, attemptID, frozenAt)
	if err != nil {
		return nil, err
	}
	if snapshot == nil {
		return nil, nil
	}
	copy := *snapshot
	return &copy, nil
}

func (s *taskRunExecutionSourceAdapter) SubmitTaskMemoryCandidates(ctx context.Context, reference enterprisetask.ProviderEffectReference, authorization modulehost.TaskAuthorization, candidates []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	if s == nil || s.state == nil || s.memory == nil {
		return nil, unavailable("agent.task.memory_coordinator_unavailable")
	}
	run, found, err := s.state.Get(ctx, reference.TenantID, reference.TaskRunID)
	if err != nil {
		return nil, fmt.Errorf("load Task Memory candidate projection: %w", err)
	}
	if !found || run.Status != agentmodel.AgentTaskRunRunning || run.ID != reference.TaskRunID || run.TenantID != reference.TenantID || run.ProcessID != reference.ProcessID || run.NodeInstanceID != reference.NodeInstanceID || run.TaskKey != reference.TaskKey || run.TaskVersion != reference.TaskVersion || run.IdempotencyKey != reference.BusinessIdempotencyKey {
		return nil, conflict("agent.task.memory_candidate_state_invalid")
	}
	if _, create := effectiveMemoryPreference(authorization.Task.Memory, run.MemoryPreference); !create {
		return memoryCandidateDisposition(candidates, agentsdk.AgentMemoryCandidateNotSubmitted, "memory_creation_disabled"), nil
	}
	receipts, err := s.memory.SubmitCandidates(ctx, run, authorization, candidates)
	if err != nil {
		return nil, err
	}
	if len(receipts) == 0 {
		return nil, fmt.Errorf("Task Memory candidate sink returned no receipts")
	}
	return receipts, nil
}

func taskProviderAttemptKey(run agentmodel.AgentTaskRun, kernelAttempt uint32) string {
	digest := sha256.Sum256([]byte(fmt.Sprintf("agent-task-provider-attempt\x00%s\x00%s\x00%d", strings.TrimSpace(run.ID), strings.TrimSpace(run.IdempotencyKey), kernelAttempt)))
	return "agent-task-attempt:" + hex.EncodeToString(digest[:])
}

func (coordinator *taskAttachmentCoordinator) Persist(ctx context.Context, request agentsdk.TaskRequest) ([]agentsdk.TaskAttachment, error) {
	if len(request.Attachments) == 0 {
		return nil, nil
	}
	if coordinator == nil {
		return nil, badRequest("agent.task.attachments_unavailable")
	}
	coordinator.mu.RLock()
	storage, batch, runtimeID := coordinator.storage, coordinator.batch, coordinator.runtimeID
	coordinator.mu.RUnlock()
	if len(request.Attachments) > agentsdk.TaskAttachmentMaxCount || storage == nil || strings.TrimSpace(runtimeID) == "" {
		return nil, badRequest("agent.task.attachments_unavailable")
	}
	authority := taskAttachmentAuthority(runtimeID, request.TenantID, request.Identity)
	if !authority.Known {
		return nil, forbidden("agent.task.attachment_access_denied")
	}
	out := make([]agentsdk.TaskAttachment, 0, len(request.Attachments))
	seen := map[string]bool{}
	pending := make([]TaskAttachmentPutItem, 0, len(request.Attachments))
	for index, source := range request.Attachments {
		attachment := cloneTaskAttachment(source, false)
		if err := validateTaskAttachment(source, true); err != nil || seen[attachment.ID] {
			return nil, badRequest("agent.task.attachment_invalid")
		}
		seen[attachment.ID] = true
		if strings.TrimSpace(attachment.BodyRef) == "" {
			pending = append(pending, TaskAttachmentPutItem{Index: index, AttachmentID: attachment.ID, SHA256: attachment.SHA256, Data: append([]byte(nil), source.Data...)})
		}
		out = append(out, attachment)
	}
	if err := coordinator.persistAttachmentBodies(ctx, storage, batch, authority, pending, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (coordinator *taskAttachmentCoordinator) persistAttachmentBodies(ctx context.Context, storage agentsdk.TaskAttachmentStorage, batch TaskAttachmentBatchStorage, authority agentsdk.ConversationAuthority, pending []TaskAttachmentPutItem, out []agentsdk.TaskAttachment) error {
	if len(pending) == 0 {
		return nil
	}
	if len(pending) == 1 {
		item := pending[0]
		reference, err := storage.PutAttachmentContent(ctx, item.AttachmentID, item.SHA256, item.Data, authority)
		if err != nil {
			return fmt.Errorf("persist Task attachment %q: %w", item.AttachmentID, err)
		}
		if strings.TrimSpace(reference) == "" {
			return fmt.Errorf("persist Task attachment %q: empty body reference", item.AttachmentID)
		}
		out[item.Index].BodyRef = strings.TrimSpace(reference)
		return nil
	}
	if batch == nil {
		return unavailable("agent.task.attachment_batch_unavailable")
	}
	results, err := batch.PutAttachmentContentBatch(ctx, pending, authority)
	if err != nil {
		return fmt.Errorf("persist Task attachment batch: %w", err)
	}
	if len(results) != len(pending) {
		return fmt.Errorf("persist Task attachment batch: result mapping is invalid")
	}
	expected := make(map[int]string, len(pending))
	for _, item := range pending {
		expected[item.Index] = item.AttachmentID
	}
	seen := make(map[int]bool, len(results))
	for _, result := range results {
		if seen[result.Index] || expected[result.Index] != result.AttachmentID || strings.TrimSpace(result.BodyRef) == "" && result.Err == nil {
			return fmt.Errorf("persist Task attachment batch: result mapping is invalid")
		}
		seen[result.Index] = true
		if result.Err != nil {
			return fmt.Errorf("persist Task attachment %q: %w", result.AttachmentID, result.Err)
		}
		out[result.Index].BodyRef = strings.TrimSpace(result.BodyRef)
	}
	return nil
}

func (coordinator *taskAttachmentCoordinator) Materialize(ctx context.Context, run agentmodel.AgentTaskRun) ([]agentsdk.TaskAttachment, error) {
	if len(run.Attachments) == 0 {
		return nil, nil
	}
	if coordinator == nil {
		return nil, unavailable("agent.task.attachments_unavailable")
	}
	coordinator.mu.RLock()
	storage, batch, runtimeID := coordinator.storage, coordinator.batch, coordinator.runtimeID
	coordinator.mu.RUnlock()
	if len(run.Attachments) > agentsdk.TaskAttachmentMaxCount || storage == nil || strings.TrimSpace(runtimeID) == "" {
		return nil, unavailable("agent.task.attachments_unavailable")
	}
	authority := taskAttachmentAuthority(runtimeID, run.TenantID, run.Identity)
	if !authority.Known {
		return nil, forbidden("agent.task.attachment_access_denied")
	}
	out := make([]agentsdk.TaskAttachment, 0, len(run.Attachments))
	items := make([]TaskAttachmentReadItem, len(run.Attachments))
	for index, frozen := range run.Attachments {
		if err := validateTaskAttachment(frozen, false); err != nil || strings.TrimSpace(frozen.BodyRef) == "" {
			return nil, unavailable("agent.task.attachment_identity_invalid")
		}
		attachment := cloneTaskAttachment(frozen, false)
		attachment.BodyRef = ""
		out = append(out, attachment)
		items[index] = TaskAttachmentReadItem{Index: index, AttachmentID: frozen.ID, BodyRef: frozen.BodyRef}
	}
	if err := coordinator.materializeAttachmentBodies(ctx, storage, batch, authority, items, run.Attachments, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (coordinator *taskAttachmentCoordinator) materializeAttachmentBodies(ctx context.Context, storage agentsdk.TaskAttachmentStorage, batch TaskAttachmentBatchStorage, authority agentsdk.ConversationAuthority, items []TaskAttachmentReadItem, frozen, out []agentsdk.TaskAttachment) error {
	if len(items) == 1 {
		raw, err := storage.ReadAttachmentContent(ctx, items[0].AttachmentID, items[0].BodyRef, authority)
		if err != nil {
			return fmt.Errorf("read Task attachment %q: %w", items[0].AttachmentID, err)
		}
		return applyTaskAttachmentBody(items[0].Index, raw, frozen, out)
	}
	if batch == nil {
		return unavailable("agent.task.attachment_batch_unavailable")
	}
	results, err := batch.ReadAttachmentContentBatch(ctx, items, authority)
	if err != nil {
		return fmt.Errorf("read Task attachment batch: %w", err)
	}
	if len(results) != len(items) {
		return fmt.Errorf("read Task attachment batch: result mapping is invalid")
	}
	expected := make(map[int]string, len(items))
	for _, item := range items {
		expected[item.Index] = item.AttachmentID
	}
	seen := make(map[int]bool, len(results))
	for _, result := range results {
		if seen[result.Index] || expected[result.Index] != result.AttachmentID {
			return fmt.Errorf("read Task attachment batch: result mapping is invalid")
		}
		seen[result.Index] = true
		if result.Err != nil {
			return fmt.Errorf("read Task attachment %q: %w", result.AttachmentID, result.Err)
		}
		if err := applyTaskAttachmentBody(result.Index, result.Data, frozen, out); err != nil {
			return err
		}
	}
	return nil
}

func applyTaskAttachmentBody(index int, raw []byte, frozen, out []agentsdk.TaskAttachment) error {
	if index < 0 || index >= len(frozen) || index >= len(out) {
		return fmt.Errorf("Task attachment result index %d is invalid", index)
	}
	digest := sha256.Sum256(raw)
	if int64(len(raw)) != frozen[index].Bytes || hex.EncodeToString(digest[:]) != frozen[index].SHA256 {
		return unavailable("agent.task.attachment_content_mismatch")
	}
	out[index].Data = append([]byte(nil), raw...)
	return nil
}

func taskAttachmentAuthority(runtimeID, tenantID string, identity agentsdk.ExecutionIdentity) agentsdk.ConversationAuthority {
	return agentsdk.ConversationAuthority{
		Known:     strings.TrimSpace(runtimeID) != "" && strings.TrimSpace(tenantID) != "" && strings.TrimSpace(identity.Initiator.UserID) != "",
		RuntimeID: strings.TrimSpace(runtimeID), TenantID: strings.TrimSpace(tenantID), UserID: strings.TrimSpace(identity.Initiator.UserID),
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

func (s *taskRunExecutionSourceAdapter) cancelClaim(ctx context.Context, run agentmodel.AgentTaskRun, lease agentmodel.AgentTaskLease) error {
	externalID := latestProviderRunID(run)
	if externalID != "" {
		if s.effects == nil {
			return unavailable("agent.task.provider_cancel_effect_unavailable")
		}
		outcome, uncertain, cancelErr := s.effects.Cancel(ctx, run, lease, externalID)
		if uncertain {
			if cancelErr == nil {
				cancelErr = fmt.Errorf("Task provider cancellation result is uncertain")
			}
			logging.RecordFailure(ctx, "agent_task_provider_cancel_reconciliation_required", cancelErr, logging.Failure{Stage: "task_provider_cancel", Dependency: "task_runner"})
			return cancelErr
		}
		if cancelErr != nil {
			logging.RecordFailure(ctx, "agent_task_provider_cancel_failed", cancelErr, logging.Failure{Stage: "task_provider_cancel", Dependency: "task_runner"})
			return cancelErr
		}
		if outcome.Status != agentsdk.ProviderRunCancelled || outcome.ExternalRunID != externalID {
			return fmt.Errorf("Task provider cancellation receipt is invalid")
		}
	}
	if s.outcomes == nil {
		return unavailable("agent.task.outcome_coordinator_unavailable")
	}
	return s.outcomes.CompleteCancellation(ctx, run, lease)
}

func (notifier *taskWorkflowNotifier) Notify(ctx context.Context, run agentmodel.AgentTaskRun) error {
	if notifier == nil || notifier.host == nil || run.ProcessID == "" || !run.Status.Terminal() {
		return nil
	}
	if notifier.state == nil {
		return unavailable("agent.task.repository_unavailable")
	}
	// Tool calls commit independently under the Task fence, so the caller's
	// value may predate their ledger. A zero ToolCallCount proves there is no
	// independent Tool state to merge and avoids a full management-model read.
	if run.ToolCallCount > 0 {
		committed, found, err := notifier.state.Get(ctx, run.TenantID, run.ID)
		if err != nil {
			return err
		}
		if !found || committed.ID != run.ID || committed.TenantID != run.TenantID || committed.ProcessID != run.ProcessID || committed.NodeInstanceID != run.NodeInstanceID || committed.TaskKey != run.TaskKey || committed.TaskVersion != run.TaskVersion || !committed.Status.Terminal() {
			return unavailable("agent.task.workflow_completion_state_unavailable")
		}
		run = committed
	}
	committedState, ok := notifier.state.(taskWorkflowCommittedState)
	if !ok {
		return unavailable("agent.task.workflow_completion_claim_unavailable")
	}
	claimed, owned, err := committedState.claimWorkflowCompletionDelivery(ctx, run)
	if err != nil || !owned {
		return err
	}
	run = claimed
	err = notifier.host.CompleteWorkflowTask(ctx, modulehost.WorkflowTaskCompletion{
		TenantID: run.TenantID, TaskRunID: run.ID, ProcessID: run.ProcessID, NodeInstanceID: run.NodeInstanceID,
		TaskKey: run.TaskKey, TaskVersion: run.TaskVersion, Identity: run.Identity,
		Status: string(run.Status), Outcome: run.Outcome, Output: cloneTaskMap(run.Output), ErrorCode: run.LastErrorCode, Evidence: run.Evidence,
	})
	if err != nil {
		_, releaseErr := committedState.releaseWorkflowCompletionDelivery(ctx, run)
		return errors.Join(err, releaseErr)
	}
	_, err = committedState.markWorkflowCompletionDelivered(ctx, run)
	if err != nil {
		return fmt.Errorf("record Task workflow completion delivery: %w", err)
	}
	return nil
}

func (s *taskRunExecutionSourceAdapter) taskHost() modulehost.TaskHost {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.host
}

func taskResultFromRun(run agentmodel.AgentTaskRun) agentsdk.TaskResult {
	result := agentsdk.TaskResult{ExternalRunID: encodeTaskLocator(run.TenantID, run.ID), Outcome: run.Outcome, Output: cloneTaskMap(run.Output), ErrorCode: run.LastErrorCode, Usage: cloneTaskMap(run.Evidence.Usage)}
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

func encodeTaskLocator(tenantID, runID string) string {
	return strings.TrimSpace(tenantID) + "/" + strings.TrimSpace(runID)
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
