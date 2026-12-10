package application

import (
	"context"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type taskStateRepositoryStub struct {
	current agentmodel.AgentTaskRun
	claim   agentpersistence.AgentTaskClaim
	saved   agentmodel.AgentTaskRun
}

func (s *taskStateRepositoryStub) Create(_ context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, bool, error) {
	s.current = run
	return run, false, nil
}
func (s *taskStateRepositoryStub) Get(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error) {
	return s.current, s.current.ID != "", nil
}
func (*taskStateRepositoryStub) List(context.Context, string, agentpersistence.AgentTaskRunFilter) ([]agentmodel.AgentTaskRun, error) {
	return nil, nil
}
func (s *taskStateRepositoryStub) ClaimNext(context.Context, string, string, time.Time, time.Duration) (agentpersistence.AgentTaskClaim, bool, error) {
	return s.claim, s.claim.Run.ID != "", nil
}
func (*taskStateRepositoryStub) Heartbeat(context.Context, string, string, string, int64, time.Time, time.Duration) (agentpersistence.AgentTaskHeartbeatResult, error) {
	return agentpersistence.AgentTaskHeartbeatResult{}, nil
}
func (s *taskStateRepositoryStub) SaveRunning(_ context.Context, run agentmodel.AgentTaskRun, _ string, _ int64) error {
	s.current, s.saved = run, run
	return nil
}
func (s *taskStateRepositoryStub) SaveWaitingApproval(_ context.Context, run agentmodel.AgentTaskRun, _ int64) error {
	s.current, s.saved = run, run
	return nil
}
func (s *taskStateRepositoryStub) SaveTerminalOverride(_ context.Context, run agentmodel.AgentTaskRun, _ int64) error {
	s.current, s.saved = run, run
	return nil
}
func (s *taskStateRepositoryStub) UpdateTaskWorkflowCompletionDelivered(_ context.Context, run agentmodel.AgentTaskRun, _ int64) (bool, error) {
	s.current, s.saved = run, run
	return true, nil
}
func (s *taskStateRepositoryStub) ClaimTaskWorkflowCompletionDelivery(_ context.Context, run agentmodel.AgentTaskRun, expectedRevision int64, _ time.Time) (bool, error) {
	if s.current.Revision != expectedRevision || s.current.Reconciliation.State != "workflow_callback_pending" {
		return false, nil
	}
	s.current, s.saved = run, run
	return true, nil
}
func (s *taskStateRepositoryStub) ReleaseTaskWorkflowCompletionDelivery(_ context.Context, run agentmodel.AgentTaskRun, expectedRevision int64) (bool, error) {
	if s.current.Revision != expectedRevision || s.current.Reconciliation.State != "workflow_callback_delivering" {
		return false, nil
	}
	s.current, s.saved = run, run
	return true, nil
}
func (s *taskStateRepositoryStub) SaveOperationalTransition(_ context.Context, run agentmodel.AgentTaskRun, _ agentmodel.AgentTaskRunStatus, _ int64) error {
	s.current, s.saved = run, run
	return nil
}
func (s *taskStateRepositoryStub) RequestCancel(_ context.Context, _, _ string, reason string, now time.Time) (agentmodel.AgentTaskRun, bool, error) {
	s.current.CancelRequestedAt, s.current.CancellationReason = &now, reason
	return s.current, false, nil
}

type taskAuditStub struct {
	request agentpersistence.AgentTaskAuditRequest
}

func (s *taskAuditStub) AppendAgentTaskAudit(_ context.Context, request agentpersistence.AgentTaskAuditRequest) error {
	s.request = request
	return nil
}

func TestTaskStateServiceRejectsLegacyProjectionFallback(t *testing.T) {
	now := time.Date(2026, 8, 31, 9, 0, 0, 0, time.UTC)
	repository := &taskStateRepositoryStub{}
	service := NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	if err := service.ValidateHarnessCapabilities(); err == nil || !strings.Contains(err.Error(), "Harness Run Stores") {
		t.Fatalf("missing Harness stores passed startup validation: %v", err)
	}
	_, replayed, err := service.Create(t.Context(), agentmodel.AgentTaskRun{ID: "run-1", TenantID: "tenant-1"})
	if executionErrorCode(err) != "agent.task.run_envelope_required" || replayed {
		t.Fatalf("legacy Task admission replayed=%v err=%v", replayed, err)
	}
	run := agentmodel.AgentTaskRun{ID: "run-1", TenantID: "tenant-1", TaskKey: "review", TaskVersion: "1", IdempotencyKey: "command-1", MaxAttempts: 2, Status: agentmodel.AgentTaskRunPending, Revision: 1, CreatedAt: now, UpdatedAt: now}
	run.Status, run.Attempt, run.Revision = agentmodel.AgentTaskRunRunning, 1, 2
	run.Lease = agentmodel.AgentTaskLease{Owner: "worker-1", FencingToken: 4, ExpiresAt: now.Add(time.Minute)}
	if _, err := service.WaitForApproval(t.Context(), run, "worker-1", 3, "proposal-1", agentmodel.AgentTaskExecutionEvidence{}); executionErrorCode(err) != "agent.task.terminal_fence_rejected" {
		t.Fatalf("stale fence error=%v", err)
	}
	if _, err := service.WaitForApproval(t.Context(), run, "worker-1", 4, "proposal-1", agentmodel.AgentTaskExecutionEvidence{TaskVersion: "1"}); err == nil || !strings.Contains(err.Error(), "Harness Run Stores") {
		t.Fatalf("legacy Task projection fallback was accepted: %v", err)
	}
	if repository.saved.ID != "" {
		t.Fatalf("legacy SaveRunning path mutated the Task: %+v", repository.saved)
	}
}

func TestTaskStateServiceRejectsOperationsForMissingRuns(t *testing.T) {
	repository := &taskStateRepositoryStub{}
	service := NewTaskStateServiceWithClock(repository, time.Now)
	actor := agentpersistence.AgentTaskActor{Known: true, TenantID: "tenant-1", UserID: "operator"}
	audit := &taskAuditStub{}

	if _, _, err := service.Operate(t.Context(), "tenant-1", "missing", "retry", "retry-missing", "operator evidence", actor, audit); executionErrorCode(err) != "agent.task.not_found" {
		t.Fatalf("missing retry error=%v", err)
	}
	if _, _, err := service.RequestCancel(t.Context(), "tenant-1", "missing", "operator evidence"); executionErrorCode(err) != "agent.task.not_found" {
		t.Fatalf("missing cancel error=%v", err)
	}
	if _, err := service.OverrideOutput(t.Context(), "tenant-1", "missing", map[string]any{"status": "resolved"}, actor, "operator evidence", audit); executionErrorCode(err) != "agent.task.not_found" {
		t.Fatalf("missing override error=%v", err)
	}
}

func TestTaskStateServiceReconcileRequiresTerminalUncertainProviderRunAndGrantsOnePollAttempt(t *testing.T) {
	now := time.Date(2026, 8, 31, 9, 30, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{
		ID: "run-reconcile", TenantID: "tenant-1", Status: agentmodel.AgentTaskRunDeadLetter,
		Attempt: 1, MaxAttempts: 1, Revision: 4,
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, ExternalRunID: "provider-run-1", State: "provider_outcome_uncertain"},
	}
	repository := &taskStateRepositoryStub{current: run}
	service := NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	actor := agentpersistence.AgentTaskActor{Known: true, TenantID: run.TenantID, UserID: "operator"}
	audit := &taskAuditStub{}
	reconciled, replayed, err := service.Operate(t.Context(), run.TenantID, run.ID, "reconcile", "reconcile-1", "provider recovered", actor, audit)
	if executionErrorCode(err) != "agent.task.reconcile_requires_new_run" || replayed || reconciled.Status != run.Status || reconciled.Reconciliation.State != run.Reconciliation.State || audit.request.Event != "" {
		t.Fatalf("terminal Run was rewritten by reconcile: reconciled=%+v replayed=%v audit=%+v err=%v", reconciled, replayed, audit.request, err)
	}
	run.Status = agentmodel.AgentTaskRunRunning
	repository.current = run
	if _, _, err := service.Operate(t.Context(), run.TenantID, run.ID, "reconcile", "reconcile-running", "must be terminal", actor, &taskAuditStub{}); executionErrorCode(err) != "agent.task.reconcile_state_invalid" {
		t.Fatalf("running reconcile error=%v", err)
	}
	run.Status, run.ProcessID = agentmodel.AgentTaskRunDeadLetter, "process-1"
	repository.current = run
	resolved, _, err := service.Operate(t.Context(), run.TenantID, run.ID, "resolve", "resolve-1", "operator confirmed terminal provider outcome", actor, &taskAuditStub{})
	if err != nil || resolved.Status != agentmodel.AgentTaskRunManualReview || !resolved.Reconciliation.Required || resolved.Reconciliation.State != "workflow_callback_pending" {
		t.Fatalf("workflow manual resolution=%+v err=%v", resolved, err)
	}
}

func TestTaskStateServiceOnlyOneCallerClaimsWorkflowDelivery(t *testing.T) {
	run := agentmodel.AgentTaskRun{
		ID: "run-1", TenantID: "tenant-1", ProcessID: "process-1", Status: agentmodel.AgentTaskRunSucceeded, Revision: 4,
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending"},
	}
	repository := &taskStateRepositoryStub{current: run}
	service := NewTaskStateServiceWithClock(repository, time.Now)
	claimed, owned, err := service.claimWorkflowCompletionDelivery(t.Context(), run)
	if err != nil || !owned || claimed.Reconciliation.State != "workflow_callback_delivering" {
		t.Fatalf("first claim=%#v owned=%v err=%v", claimed, owned, err)
	}
	if _, secondOwned, secondErr := service.claimWorkflowCompletionDelivery(t.Context(), run); secondErr != nil || secondOwned {
		t.Fatalf("second owned=%v err=%v", secondOwned, secondErr)
	}
	delivered, err := service.markWorkflowCompletionDelivered(t.Context(), claimed)
	if err != nil || delivered.Reconciliation.Required || delivered.Reconciliation.State != "workflow_callback_delivered" {
		t.Fatalf("delivered=%#v err=%v", delivered, err)
	}
}

type interactiveStateRepositoryStub struct {
	run       agentmodel.AgentInteractiveRun
	committed harness.CommittedState
	updated   bool
}

func (s *interactiveStateRepositoryStub) CreateInteractiveRun(_ context.Context, run agentmodel.AgentInteractiveRun) (agentmodel.AgentInteractiveRun, bool, error) {
	s.run = run
	state, err := harness.NewState(harness.RunID(run.ID))
	if err != nil {
		return agentmodel.AgentInteractiveRun{}, false, err
	}
	s.committed = harness.CommittedState{
		RunNamespace: enterpriseinteractive.RunNamespace,
		ScopeKey:     enterpriseinteractive.RunScopeKey(run.TenantID),
		Fence:        harness.LeaseFence{Owner: "interactive-test-worker", Token: 1},
		Digest:       harness.NewDigest([]byte("interactive test state")),
		State:        state,
	}
	return run, false, nil
}

func (s *interactiveStateRepositoryStub) CreateInteractiveHarnessRun(ctx context.Context, run agentmodel.AgentInteractiveRun, _ harness.RunEnvelope) (agentmodel.AgentInteractiveRun, bool, error) {
	return s.CreateInteractiveRun(ctx, run)
}
func (s *interactiveStateRepositoryStub) GetInteractiveRun(context.Context, string, string) (agentmodel.AgentInteractiveRun, bool, error) {
	return s.run, s.run.ID != "", nil
}
func (s *interactiveStateRepositoryStub) ListInteractiveRuns(context.Context, string, string, string, agentpersistence.AgentInteractiveRunFilter) ([]agentmodel.AgentInteractiveRun, error) {
	return []agentmodel.AgentInteractiveRun{s.run}, nil
}
func (s *interactiveStateRepositoryStub) SaveInteractiveRun(_ context.Context, run agentmodel.AgentInteractiveRun, _ int64) (bool, error) {
	s.run = run
	return s.updated, nil
}
func (s *interactiveStateRepositoryStub) CommitInteractiveTaskHandoff(_ context.Context, run agentmodel.AgentInteractiveRun, _ int64, task agentmodel.AgentTaskRun) (agentmodel.AgentInteractiveRun, bool, error) {
	run.Status, run.TaskRunID = agentmodel.AgentInteractiveRunHandedOff, task.ID
	s.run = run
	return run, false, nil
}

func (s *interactiveStateRepositoryStub) LoadCommittedState(_ context.Context, namespace, scopeKey string, runID harness.RunID) (harness.CommittedState, bool, error) {
	if s.committed.RunNamespace != namespace || s.committed.ScopeKey != scopeKey || s.committed.State.RunID() != runID {
		return harness.CommittedState{}, false, nil
	}
	return s.committed, true, nil
}

func (s *interactiveStateRepositoryStub) CommitDecision(_ context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	if err := request.Validate(); err != nil {
		return harness.CommitReceipt{}, err
	}
	if request.RunNamespace != s.committed.RunNamespace || request.ScopeKey != s.committed.ScopeKey || request.Fence != s.committed.Fence || request.ExpectedRevision != s.committed.Revision {
		return harness.CommitReceipt{}, harness.ErrRevisionConflict
	}
	digest, err := request.Digest()
	if err != nil {
		return harness.CommitReceipt{}, err
	}
	s.committed.Revision = request.Decision.Transition.After.Sequence()
	s.committed.State = request.Decision.Transition.After.Clone()
	s.committed.Digest = digest
	return harness.CommitReceipt{RunID: s.committed.State.RunID(), Revision: s.committed.Revision, Digest: digest}, nil
}

func (*interactiveStateRepositoryStub) LoadPreparedEffects(context.Context, string, string, harness.RunID, []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	return nil, harnessports.ErrPreparedEffectLoadInvalid
}

func TestInteractiveStateServiceOwnsIdentityIsolationAndRequiresHarnessHandoff(t *testing.T) {
	now := time.Date(2026, 8, 31, 10, 0, 0, 0, time.UTC)
	repository := &interactiveStateRepositoryStub{updated: true}
	service := NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	if err := service.ValidateHarnessCapabilities(); err != nil {
		t.Fatal(err)
	}
	authority := agentpersistence.AgentInteractiveAuthority{Known: true, TenantID: "tenant-1", UserID: "user-1", RoleKey: "operator", AuthorizationRevision: "auth-1"}
	global := agentsdk.GlobalContext{ContextRevision: "context-1", EntrypointKey: "assistant.global", AgentKey: "reviewer", RouteKey: "customer.detail", Principal: agentsdk.PrincipalReference{TenantID: authority.TenantID, UserID: authority.UserID, RoleKey: authority.RoleKey, AuthorizationRevision: authority.AuthorizationRevision}}
	created, replayed, err := service.CreateInteractiveRun(t.Context(), agentmodel.AgentInteractiveRun{ID: "irun_nonce", SessionID: "session-1", IdempotencyKey: "message-1", Context: global}, authority, interactiveStateTestEnvelope(t, "irun_nonce"))
	if err != nil || replayed || created.ID != "irun_nonce" || created.Authorization.AuthorizationRevision != "auth-1" {
		t.Fatalf("created=%#v replayed=%v err=%v", created, replayed, err)
	}
	revoked := authority
	revoked.AuthorizationRevision = "auth-2"
	if _, _, err := service.Get(t.Context(), created.ID, revoked); executionErrorCode(err) != "agent.interactive.principal_denied" {
		t.Fatalf("revoked read error=%v", err)
	}
	task := agentmodel.AgentTaskRun{ID: "task-1", TenantID: authority.TenantID, TaskKey: "customer.review", TaskVersion: "1"}
	_, replayed, err = service.HandoffTask(t.Context(), created, agentpersistence.AgentInteractiveRoute{RouteType: agentsdk.AgentRouteTask, TargetKey: task.TaskKey, TargetVersion: task.TaskVersion, IdempotencyKey: "handoff-1"}, task)
	if executionErrorCode(err) != "agent.interactive.task_run_envelope_required" || replayed {
		t.Fatalf("legacy handoff replayed=%v err=%v", replayed, err)
	}
}

func interactiveStateTestEnvelope(t *testing.T, runID string) harness.RunEnvelope {
	t.Helper()
	input, err := harness.FreezeInputSnapshot("test.interactive-input", 1, map[string]any{"run_id": runID})
	if err != nil {
		t.Fatal(err)
	}
	agent := harness.SnapshotRef{Key: "agent", Version: "1", Digest: harness.NewDigest([]byte("agent"))}
	model := harness.SnapshotRef{Key: "model", Version: "1", Digest: harness.NewDigest([]byte("model"))}
	tools := harness.SnapshotRef{Key: "tools", Version: "1", Digest: harness.NewDigest([]byte("tools"))}
	spec, err := harness.NewHarnessSpecSnapshot(agent, model, tools, harness.DisabledMemoryPolicy(), harness.NewDigest([]byte("test-handler")))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := harness.NewRunPolicySnapshot("test-policy-v1", map[string]any{"allowed": true}, harness.DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := harness.NewRunEnvelope(harness.RunID(runID), harness.RunModeInteractive, input, spec, policy, nil)
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func executionErrorCode(err error) string {
	if err == nil {
		return ""
	}
	type coded interface{ ErrorCode() string }
	if value, ok := err.(coded); ok {
		return value.ErrorCode()
	}
	return ""
}
