package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	"github.com/domainry/domainry-agent/internal/enterprise/effectusage"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
)

type taskCancelRecoveryRunner struct {
	calls int
	keys  []string
	cause error
}

func (*taskCancelRecoveryRunner) Start(context.Context, agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	return agentsdk.TaskResult{}, errors.New("unexpected Task Start")
}

func (*taskCancelRecoveryRunner) Poll(context.Context, string, string) (agentsdk.TaskResult, error) {
	return agentsdk.TaskResult{}, errors.New("unexpected Task Poll")
}

func (runner *taskCancelRecoveryRunner) Cancel(_ context.Context, externalRunID, idempotencyKey string) (agentsdk.TaskResult, error) {
	runner.calls++
	runner.keys = append(runner.keys, idempotencyKey)
	if runner.calls == 1 {
		return agentsdk.TaskResult{Status: agentsdk.ProviderRunRunning, ExternalRunID: externalRunID}, runner.cause
	}
	return agentsdk.TaskResult{Status: agentsdk.ProviderRunCancelled, ExternalRunID: externalRunID}, nil
}

type taskCancelRecoveryHost struct{}

func (taskCancelRecoveryHost) AuthorizeTask(context.Context, modulehost.TaskAuthorizationRequest) (modulehost.TaskAuthorization, error) {
	return modulehost.TaskAuthorization{}, errors.New("unexpected Task authorization")
}

func (taskCancelRecoveryHost) IssueTaskCredential(context.Context, modulehost.TaskCredentialRequest) (string, error) {
	return "", errors.New("unexpected Task credential")
}

func (taskCancelRecoveryHost) InvokeTaskTool(context.Context, modulehost.TaskToolRequest) (modulehost.TaskToolResult, error) {
	return modulehost.TaskToolResult{}, errors.New("unexpected Task Tool invocation")
}

func (taskCancelRecoveryHost) CompleteWorkflowTask(context.Context, modulehost.WorkflowTaskCompletion) error {
	return errors.New("unexpected workflow completion")
}

func TestTaskRuntimePhysicalProjectionRejectsDrift(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{
		ID: "task-runtime-projection", TenantID: "tenant-runtime-projection", TaskKey: "review", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "task-runtime-projection", MaxAttempts: 2,
		CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
		t.Fatalf("create replayed=%v err=%v", replayed, err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET task_attempt = -1 WHERE run_kind = 'task' AND run_id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.Get(t.Context(), run.TenantID, run.ID); err == nil || !strings.Contains(err.Error(), "physical projection") {
		t.Fatalf("Task runtime projection drift was not rejected: %v", err)
	}
}

func TestTaskExecutionRecoveryFieldsUsePhysicalColumns(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 9, 30, 0, 0, time.UTC)
	run := agentmodel.AgentTaskRun{
		ID: "task-recovery-columns", TenantID: "tenant-recovery-columns", ProcessID: "process-recovery", NodeInstanceID: "node-recovery",
		InteractiveRunID: "interactive-recovery", TaskKey: "review", TaskVersion: "7", Status: agentmodel.AgentTaskRunPending,
		IdempotencyKey: "task-recovery-columns", MaxAttempts: 3, TimeoutSeconds: 90, MaxToolCalls: 5, MaxCostUnits: 13,
		CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	if _, replayed, err := createAgentTestTaskRun(t, repository, run); err != nil || replayed {
		t.Fatalf("create replayed=%v err=%v", replayed, err)
	}
	var version, nodeInstanceID, interactiveRunID string
	var maxAttempts, timeoutSeconds, maxToolCalls, maxCostUnits, toolCallCount int
	if err := database.QueryRowContext(t.Context(), `SELECT task_version, task_node_instance_id, task_interactive_run_id, task_max_attempts, task_timeout_seconds, task_max_tool_calls, task_max_cost_units, task_tool_call_count FROM _agent_runs WHERE run_kind = 'task' AND run_id = ?`, run.ID).
		Scan(&version, &nodeInstanceID, &interactiveRunID, &maxAttempts, &timeoutSeconds, &maxToolCalls, &maxCostUnits, &toolCallCount); err != nil {
		t.Fatal(err)
	}
	if version != run.TaskVersion || nodeInstanceID != run.NodeInstanceID || interactiveRunID != run.InteractiveRunID ||
		maxAttempts != run.MaxAttempts || timeoutSeconds != run.TimeoutSeconds || maxToolCalls != run.MaxToolCalls || maxCostUnits != run.MaxCostUnits || toolCallCount != 0 {
		t.Fatalf("unexpected physical recovery projection version=%q node=%q interactive=%q attempts=%d timeout=%d tools=%d cost=%d used=%d", version, nodeInstanceID, interactiveRunID, maxAttempts, timeoutSeconds, maxToolCalls, maxCostUnits, toolCallCount)
	}
	var raw []byte
	var payloadVersion int64
	if err := database.QueryRowContext(t.Context(), `SELECT payload_json, task_payload_version FROM _agent_runs WHERE run_kind = 'task' AND run_id = ?`, run.ID).Scan(&raw, &payloadVersion); err != nil {
		t.Fatal(err)
	}
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		t.Fatal(err)
	}
	if payloadVersion != agentTaskValueSnapshotVersion {
		t.Fatalf("Task value snapshot version=%d", payloadVersion)
	}
	if _, found := snapshot["physical_digest"]; found {
		t.Fatal("Task value snapshot still duplicates physical fields through physical_digest")
	}
	for _, hotField := range []string{"id", "tenant_id", "status", "lease", "revision", "attempt", "attempts", "max_attempts", "timeout_seconds", "max_tool_calls", "max_cost_units", "cancel_requested_at", "reconciliation"} {
		if _, found := snapshot[hotField]; found {
			t.Errorf("Task hot field %q remained in payload_json", hotField)
		}
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET task_max_attempts = 0 WHERE run_kind = 'task' AND run_id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.Get(t.Context(), run.TenantID, run.ID); err == nil || !strings.Contains(err.Error(), "physical projection") {
		t.Fatalf("Task recovery projection drift was not rejected: %v", err)
	}
}

func compileHarnessTaskRun(t *testing.T, request agentsdk.TaskRequest) harness.RunEnvelope {
	return compileHarnessTaskRunWithHandler(t, request, harnessStoreTestHandlerDigest())
}

func compileHarnessTaskRunWithHandler(t *testing.T, request agentsdk.TaskRequest, handlerDigest harness.Digest) harness.RunEnvelope {
	t.Helper()
	model, err := enterprisetask.FreezeSnapshotReference("task-model", "model-v1", map[string]any{"provider": "test", "model": "reasoner"})
	if err != nil {
		t.Fatal(err)
	}
	envelope, err := enterprisetask.NewRunCompiler().Compile(enterprisetask.RunCompileRequest{Task: request, Model: model, HandlerDigest: handlerDigest, ReleaseDigest: harnessStoreTestReleaseDigest()})
	if err != nil {
		t.Fatal(err)
	}
	return envelope
}

func TestTaskAndInteractiveLegacyAdmissionWithoutEnvelopeIsRejected(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	task := agentmodel.AgentTaskRun{
		ID: "legacy-task-admission", TenantID: "tenant-legacy-admission", TaskKey: "review", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "legacy-task-admission", MaxAttempts: 1, CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := repository.Create(t.Context(), task); err == nil || !strings.Contains(err.Error(), "without a frozen Harness envelope") {
		t.Fatalf("legacy Task admission error=%v", err)
	}
	interactive := agentmodel.AgentInteractiveRun{
		ID: "legacy-interactive-admission", SessionID: "session-legacy", TenantID: task.TenantID, UserID: "user-legacy", RoleKey: "operator",
		Status: agentmodel.AgentInteractiveRunRunning, IdempotencyKey: "legacy-interactive-admission", CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := repository.CreateInteractiveRun(t.Context(), interactive); err == nil || !strings.Contains(err.Error(), "without a frozen Harness envelope") {
		t.Fatalf("legacy Interactive admission error=%v", err)
	}
	if _, found, err := repository.Get(t.Context(), task.TenantID, task.ID); err != nil || found {
		t.Fatalf("rejected legacy Task admission found=%t err=%v", found, err)
	}
	if _, found, err := repository.GetInteractiveRun(t.Context(), interactive.TenantID, interactive.ID); err != nil || found {
		t.Fatalf("rejected legacy Interactive admission found=%t err=%v", found, err)
	}
}

func TestTaskHarnessEnvelopeIsAtomicAndImmutableAcrossProjectionUpdates(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Now().UTC().Truncate(time.Millisecond)
	request := agentsdk.TaskRequest{
		TaskRunID: "task-harness-1", TenantID: "tenant-harness-1", IdempotencyKey: "task-harness-command-1", MaxAttempts: 2,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
		Input: map[string]any{"record_id": "record-1"}, AllowedTools: []string{"records.query"}, AllowedOutcomes: []string{"success"},
	}
	envelope := compileHarnessTaskRun(t, request)
	run := agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		Status: agentmodel.AgentTaskRunPending, Input: request.Input, MaxAttempts: 2, IdempotencyKey: request.IdempotencyKey,
		CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	created, replay, err := repository.CreateTaskRun(t.Context(), run, envelope)
	if err != nil || replay || created.ID != run.ID {
		t.Fatalf("create=%+v replay=%v err=%v", created, replay, err)
	}
	stored, found, err := repository.getHarnessRunEnvelope(t.Context(), run.TenantID, agentRunKindTask, run.ID)
	if err != nil || !found || !envelope.Equal(stored) {
		t.Fatalf("stored envelope found=%v err=%v equal=%v", found, err, envelope.Equal(stored))
	}
	assertHarnessAdmissionState(t, store, agentRunKindTask, run.TenantID, envelope.ID(), envelope.Policy().RetryPolicy())

	claimed, found, err := repository.ClaimAgentTaskRun(t.Context(), run.TenantID, run.ID, "worker-1", now.Add(time.Second), time.Minute)
	if err != nil || !found || claimed.Run.Status != agentmodel.AgentTaskRunRunning {
		t.Fatalf("claim=%+v found=%v err=%v", claimed, found, err)
	}
	storedAfterClaim, found, err := repository.getHarnessRunEnvelope(t.Context(), run.TenantID, agentRunKindTask, run.ID)
	if err != nil || !found || !envelope.Equal(storedAfterClaim) {
		t.Fatalf("claim changed immutable envelope: found=%v err=%v", found, err)
	}

	_, replay, err = repository.CreateTaskRun(t.Context(), run, envelope)
	if err != nil || !replay {
		t.Fatalf("exact replay replay=%v err=%v", replay, err)
	}
	changedRequest := request
	changedRequest.MaxAttempts = 3
	changed := compileHarnessTaskRun(t, changedRequest)
	if _, _, err = repository.CreateTaskRun(t.Context(), run, changed); err == nil {
		t.Fatal("changed frozen Task policy reused the original idempotency key")
	}
}

func TestTaskRetryScheduleComesFromFrozenKernelPolicy(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	service := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	request := agentsdk.TaskRequest{
		TaskRunID: "task-frozen-retry", TenantID: "tenant-frozen-retry", IdempotencyKey: "task-frozen-retry-command", MaxAttempts: 3,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
		Input: map[string]any{"record_id": "record-retry"}, AllowedOutcomes: []string{"success"},
	}
	envelope := compileHarnessTaskRun(t, request)
	created, replayed, err := service.CreateTaskRun(t.Context(), agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		Input: request.Input, MaxAttempts: request.MaxAttempts, IdempotencyKey: request.IdempotencyKey,
	}, envelope)
	if err != nil || replayed {
		t.Fatalf("create=%+v replayed=%v err=%v", created, replayed, err)
	}
	now = now.Add(time.Second)
	claim, found, err := service.ClaimTask(t.Context(), created.TenantID, created.ID, "worker-retry", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	now = now.Add(time.Second)
	policy := envelope.Policy().RetryPolicy()
	decision, err := policy.Decide(harness.RetryObservation{
		Attempt: uint32(claim.Run.Attempt), StartedAtUnixMilli: claim.Run.CreatedAt.UnixMilli(), ObservedAtUnixMilli: now.UnixMilli(),
		JitterKey: "task:" + string(harness.NewDigest([]byte(claim.Run.TenantID+"\x00"+claim.Run.ID))), Retryable: true,
	})
	if err != nil || !decision.Scheduled() {
		t.Fatalf("expected retry decision=%+v err=%v", decision, err)
	}
	callerSchedule := now.Add(23 * time.Hour)
	failed, err := service.FailAttempt(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, string(harness.FailureClassRetryable), "provider_unavailable", true, callerSchedule)
	if err != nil {
		t.Fatal(err)
	}
	want := time.UnixMilli(decision.ReadyAtUnixMilli()).UTC()
	if failed.Status != agentmodel.AgentTaskRunRetryScheduled || failed.NextAttemptAt == nil || !failed.NextAttemptAt.Equal(want) || failed.NextAttemptAt.Equal(callerSchedule) {
		t.Fatalf("retry schedule=%v status=%s want=%v caller=%v", failed.NextAttemptAt, failed.Status, want, callerSchedule)
	}
	committed, found, err := repository.LoadCommittedState(t.Context(), enterprisetask.RunNamespace, enterprisetask.RunScopeKey(failed.TenantID), harness.RunID(failed.ID))
	if err != nil || !found || committed.State.Status() != harness.RunStateRetryScheduled || committed.State.RetryAtUnixMilli() != want.UnixMilli() {
		t.Fatalf("committed retry state=%+v found=%v err=%v", committed.State, found, err)
	}
}

func TestTaskKernelAndEnterpriseTerminalProjectionCommitAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	service := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	request := agentsdk.TaskRequest{
		TaskRunID: "task-atomic-terminal", TenantID: "tenant-task-atomic", IdempotencyKey: "task-atomic-terminal-command", MaxAttempts: 2,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
		Input: map[string]any{"record_id": "record-atomic"}, AllowedOutcomes: []string{"success"},
	}
	run := agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		Input: request.Input, MaxAttempts: request.MaxAttempts, IdempotencyKey: request.IdempotencyKey,
	}
	created, replayed, err := service.CreateTaskRun(t.Context(), run, compileHarnessTaskRun(t, request))
	if err != nil || replayed {
		t.Fatalf("create=%+v replayed=%v err=%v", created, replayed, err)
	}
	now = now.Add(time.Second)
	claim, found, err := service.ClaimTask(t.Context(), created.TenantID, created.ID, "worker-atomic", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunRunning, harness.RunStateRunning, "worker-atomic", claim.Lease.FencingToken)

	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_task_terminal_projection BEFORE UPDATE ON _agent_runs WHEN NEW.run_kind = 'task' AND NEW.status = 'succeeded' BEGIN SELECT RAISE(ABORT, 'injected Task projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	completion := agentpersistence.AgentTaskRunCompletion{Status: agentmodel.AgentTaskRunSucceeded, Outcome: "success", Output: map[string]any{"result": "ok"}}
	if _, err = service.Complete(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, completion); err == nil {
		t.Fatal("terminal projection failure unexpectedly committed")
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunRunning, harness.RunStateRunning, "worker-atomic", claim.Lease.FencingToken)
	var terminalJournals int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'task' AND run_id = ? AND signal_kind = 'complete'`, created.ID).Scan(&terminalJournals); err != nil || terminalJournals != 0 {
		t.Fatalf("rolled-back terminal journals=%d err=%v", terminalJournals, err)
	}
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_task_terminal_projection`); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Second)
	completed, err := service.Complete(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, completion)
	if err != nil || completed.Status != agentmodel.AgentTaskRunSucceeded {
		t.Fatalf("completed=%+v err=%v", completed, err)
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunSucceeded, harness.RunStateCompleted, "worker-atomic", claim.Lease.FencingToken)
	stored, found, err := repository.Get(t.Context(), created.TenantID, created.ID)
	if err != nil || !found || stored.Status != agentmodel.AgentTaskRunSucceeded || stored.Output["result"] != "ok" {
		t.Fatalf("stored=%+v found=%v err=%v", stored, found, err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'task' AND run_id = ? AND signal_kind = 'complete'`, created.ID).Scan(&terminalJournals); err != nil || terminalJournals != 1 {
		t.Fatalf("terminal journals=%d err=%v", terminalJournals, err)
	}
}

func TestTaskApprovalResolutionCompletesExactWaitInOneAtomicCommit(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 12, 30, 0, 0, time.UTC)
	service := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	request := agentsdk.TaskRequest{
		TaskRunID: "task-approval-atomic", TenantID: "tenant-task-approval-atomic", IdempotencyKey: "task-approval-atomic-command", MaxAttempts: 1,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
	}
	created, replayed, err := service.CreateTaskRun(t.Context(), agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		MaxAttempts: request.MaxAttempts, IdempotencyKey: request.IdempotencyKey,
	}, compileHarnessTaskRun(t, request))
	if err != nil || replayed {
		t.Fatalf("created=%+v replayed=%v err=%v", created, replayed, err)
	}
	now = now.Add(time.Second)
	claim, found, err := service.ClaimTask(t.Context(), created.TenantID, created.ID, "approval-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	now = now.Add(time.Second)
	if _, err = service.WaitForApproval(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, "proposal-atomic", claim.Run.Evidence); err != nil {
		t.Fatal(err)
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunWaitingApproval, harness.RunStateWaiting, claim.Lease.Owner, claim.Lease.FencingToken)
	repository = newTestAgentTaskRunStore(t, store)
	service = agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	restarted, found, err := repository.Get(t.Context(), created.TenantID, created.ID)
	if err != nil || !found || restarted.Status != agentmodel.AgentTaskRunWaitingApproval || restarted.Approval == nil || restarted.Approval.Status != "pending" || restarted.Approval.ProposalID != "proposal-atomic" {
		t.Fatalf("approval wait changed across service restart: run=%+v found=%v err=%v", restarted, found, err)
	}

	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_task_approval_projection BEFORE UPDATE ON _agent_runs WHEN NEW.run_kind = 'task' AND NEW.status = 'succeeded' BEGIN SELECT RAISE(ABORT, 'injected Task approval projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	resolution := agentpersistence.AgentTaskApprovalResolution{ProposalID: "proposal-atomic", Decision: "approved", Actor: "reviewer", Execution: map[string]any{"status": "completed"}}
	if _, _, err = service.ResolveApproval(t.Context(), created.TenantID, created.ID, resolution); err == nil {
		t.Fatal("approval projection failure unexpectedly committed")
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunWaitingApproval, harness.RunStateWaiting, claim.Lease.Owner, claim.Lease.FencingToken)
	assertTaskApprovalJournalCounts(t, database, created.ID, 0, 0)
	var approvalStatus, waitState string
	if err = database.QueryRowContext(t.Context(), `SELECT task_approval_status, kernel_wait_state FROM _agent_runs WHERE run_kind = 'task' AND run_id = ?`, created.ID).Scan(&approvalStatus, &waitState); err != nil || approvalStatus != "pending" || waitState != string(harness.WaitStateApproval) {
		t.Fatalf("rolled-back approval status=%q wait=%q err=%v", approvalStatus, waitState, err)
	}
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_task_approval_projection`); err != nil {
		t.Fatal(err)
	}

	now = now.Add(time.Second)
	resolved, replayed, err := service.ResolveApproval(t.Context(), created.TenantID, created.ID, resolution)
	if err != nil || replayed || resolved.Status != agentmodel.AgentTaskRunSucceeded {
		t.Fatalf("resolved=%+v replayed=%v err=%v", resolved, replayed, err)
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunSucceeded, harness.RunStateCompleted, claim.Lease.Owner, claim.Lease.FencingToken)
	assertTaskApprovalJournalCounts(t, database, created.ID, 1, 0)
}

func assertTaskApprovalJournalCounts(t *testing.T, database *sql.DB, runID string, complete, resume int) {
	t.Helper()
	var completeCount, resumeCount int
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'task' AND run_id = ? AND signal_kind = 'complete'`, runID).Scan(&completeCount); err != nil {
		t.Fatal(err)
	}
	if err := database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'task' AND run_id = ? AND signal_kind = 'resume'`, runID).Scan(&resumeCount); err != nil {
		t.Fatal(err)
	}
	if completeCount != complete || resumeCount != resume {
		t.Fatalf("approval journals complete=%d/%d resume=%d/%d", completeCount, complete, resumeCount, resume)
	}
}

func TestPendingTaskCancellationCommitsKernelAndProjectionAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	service := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	request := agentsdk.TaskRequest{
		TaskRunID: "task-atomic-cancel", TenantID: "tenant-task-cancel", IdempotencyKey: "task-atomic-cancel-command", MaxAttempts: 2,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
	}
	created, replayed, err := service.CreateTaskRun(t.Context(), agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		MaxAttempts: request.MaxAttempts, IdempotencyKey: request.IdempotencyKey,
	}, compileHarnessTaskRun(t, request))
	if err != nil || replayed {
		t.Fatalf("created=%+v replayed=%v err=%v", created, replayed, err)
	}
	admissionOwner := enterprisetask.RunLeaseOwner(created.ID)
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunPending, harness.RunStateQueued, admissionOwner, 1)
	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_task_cancel_projection BEFORE UPDATE ON _agent_runs WHEN NEW.run_kind = 'task' AND NEW.status = 'cancelled' BEGIN SELECT RAISE(ABORT, 'injected Task cancel projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, _, err = service.RequestCancel(t.Context(), created.TenantID, created.ID, "operator stop"); err == nil {
		t.Fatal("Task cancellation projection failure unexpectedly committed")
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunPending, harness.RunStateQueued, admissionOwner, 1)
	stored, found, err := repository.Get(t.Context(), created.TenantID, created.ID)
	if err != nil || !found || stored.CancelRequestedAt != nil {
		t.Fatalf("rolled-back Task=%+v found=%v err=%v", stored, found, err)
	}
	var cancelJournals int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'task' AND run_id = ? AND signal_kind = 'cancel'`, created.ID).Scan(&cancelJournals); err != nil || cancelJournals != 0 {
		t.Fatalf("rolled-back cancel journals=%d err=%v", cancelJournals, err)
	}
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_task_cancel_projection`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	cancelled, replayed, err := service.RequestCancel(t.Context(), created.TenantID, created.ID, "operator stop")
	if err != nil || replayed || cancelled.Status != agentmodel.AgentTaskRunCancelled || cancelled.CancelRequestedAt == nil {
		t.Fatalf("cancelled=%+v replayed=%v err=%v", cancelled, replayed, err)
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunCancelled, harness.RunStateCancelled, admissionOwner, 1)
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'task' AND run_id = ? AND signal_kind = 'cancel'`, created.ID).Scan(&cancelJournals); err != nil || cancelJournals != 1 {
		t.Fatalf("committed cancel journals=%d err=%v", cancelJournals, err)
	}
}

func TestRunningTaskProviderCancellationReconcilesBeforeLocalTerminalCommit(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC)
	state := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	cause := errors.New("connection closed after provider accepted cancellation")
	runner := &taskCancelRecoveryRunner{cause: cause}
	service := agentapplication.NewTaskExecutionService(state, runner, "worker-recovery")
	if err := service.BindHost(taskCancelRecoveryHost{}); err != nil {
		t.Fatal(err)
	}
	request := agentsdk.TaskRequest{
		TaskRunID: "task-provider-cancel-recovery", TenantID: "tenant-task-cancel", IdempotencyKey: "task-provider-cancel-command", MaxAttempts: 2,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
	}
	created, replayed, err := state.CreateTaskRun(t.Context(), agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		MaxAttempts: request.MaxAttempts, IdempotencyKey: request.IdempotencyKey,
	}, compileHarnessTaskRunWithHandler(t, request, service.HarnessHandlerDigest()))
	if err != nil || replayed {
		t.Fatalf("created=%+v replayed=%v err=%v", created, replayed, err)
	}
	var payloadBeforeClaim []byte
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_runs WHERE run_kind='task' AND run_id=?`, created.ID).Scan(&payloadBeforeClaim); err != nil {
		t.Fatal(err)
	}
	claim, found, err := state.ClaimTask(t.Context(), created.TenantID, created.ID, "worker-initial", 30*time.Second)
	if err != nil || !found || len(claim.Run.Attempts) != 1 {
		t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
	}
	var payloadAfterClaim []byte
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_runs WHERE run_kind='task' AND run_id=?`, created.ID).Scan(&payloadAfterClaim); err != nil {
		t.Fatal(err)
	}
	if string(payloadBeforeClaim) != string(payloadAfterClaim) {
		t.Fatal("Task Ready Queue claim rewrote the cold payload")
	}
	commitTaskProviderOperationFixture(t, repository, claim, "provider-run-cancel", map[string]any{"input_tokens": 13, "output_tokens": 2})
	persisted, found, err := repository.Get(t.Context(), created.TenantID, created.ID)
	if err != nil || !found || len(persisted.Attempts) != 1 || persisted.Attempts[0].ExternalRunID != "provider-run-cancel" || persisted.Attempts[0].FinishedAt == nil || persisted.Evidence.Usage["input_tokens"] != float64(13) || len(persisted.Evidence.Authorization) != 1 || persisted.Evidence.Authorization[0].AuthorizationRevision != "provider-auth-fixture" {
		t.Fatalf("Provider Effect attempt projection=%+v found=%v err=%v", persisted.Attempts, found, err)
	}
	var usageInputTokens, usageOutputTokens, operationRunAttempt, operationStep, operationAttempt int64
	var operationScope, operationKind string
	if err = database.QueryRowContext(t.Context(), `SELECT usage_input_tokens,usage_output_tokens,operation_scope,operation_kind,operation_run_attempt,operation_step,operation_attempt FROM _agent_run_effects WHERE run_namespace='task' AND run_id=? AND handler_key=?`, created.ID, enterprisetask.ProviderEffectHandlerKey).
		Scan(&usageInputTokens, &usageOutputTokens, &operationScope, &operationKind, &operationRunAttempt, &operationStep, &operationAttempt); err != nil || usageInputTokens != 13 || usageOutputTokens != 2 || operationScope != "task.provider" || operationKind != "execute" || operationRunAttempt != int64(claim.Run.Attempt) || operationStep != 0 || operationAttempt <= 0 {
		t.Fatalf("physical Provider usage input=%d output=%d operation=%s/%s/%d/%d/%d err=%v", usageInputTokens, usageOutputTokens, operationScope, operationKind, operationRunAttempt, operationStep, operationAttempt, err)
	}
	var taskPayload []byte
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_runs WHERE run_kind = 'task' AND run_id = ?`, created.ID).Scan(&taskPayload); err != nil {
		t.Fatal(err)
	}
	var taskSnapshot map[string]json.RawMessage
	if err = json.Unmarshal(taskPayload, &taskSnapshot); err != nil {
		t.Fatal(err)
	}
	if _, duplicate := taskSnapshot["attempts"]; duplicate {
		t.Fatal("Task attempts remained duplicated in payload_json")
	}
	var evidence map[string]json.RawMessage
	if err = json.Unmarshal(taskSnapshot["evidence"], &evidence); err != nil {
		t.Fatal(err)
	}
	if _, duplicate := evidence["usage"]; duplicate {
		t.Fatal("Provider Effect usage remained duplicated in Task payload_json")
	}
	if _, duplicate := evidence["authorization"]; duplicate {
		t.Fatal("Provider Effect authorization remained duplicated in Task payload_json")
	}
	if _, replayed, err = state.RequestCancel(t.Context(), created.TenantID, created.ID, "operator stop"); err != nil || replayed {
		t.Fatalf("request cancel replayed=%v err=%v", replayed, err)
	}

	source := agentapplication.NewTaskRunExecutionSource(service)
	now = now.Add(time.Minute)
	_, firstErr := source.Execute(t.Context(), agentapplication.RunExecutionLocator{Source: "task", TenantID: created.TenantID, RunID: created.ID})
	if !errors.Is(firstErr, cause) || runner.calls != 1 {
		t.Fatalf("first cancellation calls=%d err=%v", runner.calls, firstErr)
	}
	stored, found, err := repository.Get(t.Context(), created.TenantID, created.ID)
	if err != nil || !found || stored.Status != agentmodel.AgentTaskRunRunning || stored.CancelRequestedAt == nil || stored.CompletedAt != nil {
		t.Fatalf("uncertain cancellation committed local terminal state: stored=%+v found=%v err=%v", stored, found, err)
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunRunning, harness.RunStateWaiting, "worker-recovery", stored.Lease.FencingToken)
	var waitState, effectState string
	if err = database.QueryRowContext(t.Context(), `SELECT kernel_wait_state FROM _agent_runs WHERE run_kind = 'task' AND run_id = ?`, created.ID).Scan(&waitState); err != nil || waitState != string(harness.WaitStateReconciliation) {
		t.Fatalf("wait_state=%q err=%v", waitState, err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT status FROM _agent_run_effects WHERE run_namespace = 'task' AND run_id = ? AND handler_key = ?`, created.ID, enterprisetask.ProviderCancelEffectHandlerKey).Scan(&effectState); err != nil || effectState != string(harness.EffectStateUncertain) {
		t.Fatalf("effect_state=%q err=%v", effectState, err)
	}
	var cancelKernelAttempt int64
	if err = database.QueryRowContext(t.Context(), `SELECT kernel_attempt_number FROM _agent_runs WHERE run_kind='task' AND run_id=?`, created.ID).Scan(&cancelKernelAttempt); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT operation_scope,operation_kind,operation_run_attempt,operation_step,operation_attempt FROM _agent_run_effects WHERE run_namespace='task' AND run_id=? AND handler_key=?`, created.ID, enterprisetask.ProviderCancelEffectHandlerKey).
		Scan(&operationScope, &operationKind, &operationRunAttempt, &operationStep, &operationAttempt); err != nil || operationScope != "task.provider.cancel" || operationKind != "cancel" || operationRunAttempt != cancelKernelAttempt || operationStep != 0 || operationAttempt != 1 {
		t.Fatalf("physical Provider cancel operation=%s/%s/%d/%d/%d err=%v", operationScope, operationKind, operationRunAttempt, operationStep, operationAttempt, err)
	}

	now = now.Add(time.Minute)
	if _, err = source.Execute(t.Context(), agentapplication.RunExecutionLocator{Source: "task", TenantID: created.TenantID, RunID: created.ID}); err != nil {
		t.Fatal(err)
	}
	stored, found, err = repository.Get(t.Context(), created.TenantID, created.ID)
	if err != nil || !found || stored.Status != agentmodel.AgentTaskRunCancelled || stored.CompletedAt == nil || runner.calls != 2 {
		t.Fatalf("reconciled cancellation stored=%+v found=%v calls=%d err=%v", stored, found, runner.calls, err)
	}
	if len(runner.keys) != 2 || runner.keys[0] == "" || runner.keys[0] != runner.keys[1] {
		t.Fatalf("cancellation did not reuse idempotency key: %v", runner.keys)
	}
	assertTaskPhysicalState(t, database, created.ID, agentmodel.AgentTaskRunCancelled, harness.RunStateCancelled, "worker-recovery", stored.Lease.FencingToken)
	var effects int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_effects WHERE run_namespace = 'task' AND run_id = ? AND handler_key = ? AND status = ?`, created.ID, enterprisetask.ProviderCancelEffectHandlerKey, string(harness.EffectStateSucceeded)).Scan(&effects); err != nil || effects != 1 {
		t.Fatalf("settled cancel effects=%d err=%v", effects, err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_run_effects SET operation_attempt=operation_attempt+1 WHERE run_namespace='task' AND run_id=? AND handler_key=?`, created.ID, enterprisetask.ProviderEffectHandlerKey); err != nil {
		t.Fatal(err)
	}
	if _, _, err = repository.Get(t.Context(), created.TenantID, created.ID); err == nil || !strings.Contains(err.Error(), "operation projection drift") {
		t.Fatalf("Provider operation projection drift was accepted: %v", err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_run_effects SET operation_attempt=operation_attempt-1 WHERE run_namespace='task' AND run_id=? AND handler_key=?`, created.ID, enterprisetask.ProviderEffectHandlerKey); err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_run_effects SET usage_input_tokens=usage_input_tokens+1 WHERE run_namespace='task' AND run_id=? AND handler_key=?`, created.ID, enterprisetask.ProviderEffectHandlerKey); err != nil {
		t.Fatal(err)
	}
	if _, _, err = repository.Get(t.Context(), created.TenantID, created.ID); err == nil || !strings.Contains(err.Error(), "usage physical projection drift") {
		t.Fatalf("Provider usage projection drift was accepted: %v", err)
	}
}

func commitTaskProviderOperationFixture(t *testing.T, repository *AgentTaskRunStore, claim agentpersistence.AgentTaskClaim, externalRunID string, usageValue map[string]any) {
	commitTaskProviderOperationFixtureWithCandidates(t, repository, claim, externalRunID, usageValue, nil)
}

func commitTaskProviderOperationFixtureWithCandidates(t *testing.T, repository *AgentTaskRunStore, claim agentpersistence.AgentTaskClaim, externalRunID string, usageValue map[string]any, candidates []agentsdk.AgentMemoryCandidate) {
	t.Helper()
	committed, found, err := repository.LoadCommittedState(
		t.Context(), enterprisetask.RunNamespace, enterprisetask.RunScopeKey(claim.Run.TenantID), harness.RunID(claim.Run.ID),
	)
	if err != nil || !found {
		t.Fatalf("load claimed Task Kernel state found=%v err=%v", found, err)
	}
	kernel := harness.NewStateMachineKernel()
	identity := agentsdk.ExecutionIdentity{Execution: agentsdk.PrincipalReference{
		TenantID: claim.Run.TenantID, UserID: "provider-user-fixture", RoleKey: "member", AuthorizationRevision: "provider-auth-fixture",
	}}
	reference := enterprisetask.ProviderEffectReference{
		TaskRunID: claim.Run.ID, TenantID: claim.Run.TenantID, ProcessID: claim.Run.ProcessID, NodeInstanceID: claim.Run.NodeInstanceID,
		TaskKey: claim.Run.TaskKey, TaskVersion: claim.Run.TaskVersion, RunAttempt: int(committed.State.AttemptNumber()), ProviderAttempt: 1, Identity: identity,
		BusinessIdempotencyKey: claim.Run.IdempotencyKey, ProviderAttemptIdempotencyKey: "provider-effect-fixture",
	}
	effect, err := enterprisetask.NewProviderEffectRequest("provider-effect-fixture", reference)
	if err != nil {
		t.Fatal(err)
	}
	occurredAt := committed.State.UpdatedAtUnixMilli() + 1
	dispatch, err := kernel.Advance(committed.State, harness.DispatchSignal{Sequence: committed.State.Sequence() + 1, OccurredAt: occurredAt, Requests: []harness.EffectRequest{effect}})
	if err != nil {
		t.Fatal(err)
	}
	authorization := modulehost.TaskAuthorization{
		Principal: modulehost.Principal{Known: true, TenantID: claim.Run.TenantID, UserID: "provider-user-fixture", RoleKey: "member", AuthorizationRevision: "provider-auth-fixture"},
		Identity:  identity,
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: claim.Run.TaskKey, Version: claim.Run.TaskVersion, AgentKey: "provider-fixture",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
			SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
		Evidence: agentmodel.AgentAuthorizationEvidence{Decision: "allowed", Code: "task_allowed", PolicyRevision: "policy-fixture", AuthorizationRevision: "provider-auth-fixture"},
	}
	authorizationSnapshot := harnessCommitTestInput(t, "enterprise.task.provider-effect-authorization", map[string]any{"authorization": authorization})
	planSnapshot := harnessCommitTestInput(t, "enterprise.task.provider-effect-plan", reference)
	prepared, err := harness.NewPreparedEffect(effect, harness.NewDigest([]byte("task.provider@1")), authorizationSnapshot, planSnapshot)
	if err != nil {
		t.Fatal(err)
	}
	request := harness.CommitRequest{
		RunNamespace: enterprisetask.RunNamespace, ScopeKey: enterprisetask.RunScopeKey(claim.Run.TenantID),
		ExpectedRevision: committed.Revision, Fence: committed.Fence, Decision: dispatch, PreparedEffects: []harness.PreparedEffect{prepared},
	}
	if _, err = repository.CommitDecision(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	started, err := kernel.Advance(dispatch.Transition.After, harness.EffectsStartedSignal{
		Sequence: dispatch.Transition.After.Sequence() + 1, OccurredAt: occurredAt + 1, EffectIDs: []harness.EffectID{effect.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	request.ExpectedRevision, request.Decision, request.PreparedEffects = request.ExpectedRevision+1, started, nil
	if _, err = repository.CommitDecision(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	result := harnessCommitTestInput(t, "enterprise.task.provider-effect-result", map[string]any{
		"result": agentsdk.TaskResult{Status: agentsdk.ProviderRunCompleted, ExternalRunID: externalRunID, Outcome: "success", MemoryCandidates: candidates},
	})
	usage, err := effectusage.FromMap("enterprise.task.provider-effect-usage", usageValue)
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result, ProviderOperation: externalRunID, IdempotencyReceipt: "provider-receipt-fixture", Usage: usage})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := kernel.Advance(started.Transition.After, harness.EffectsSettledSignal{
		Sequence: started.Transition.After.Sequence() + 1, OccurredAt: occurredAt + 2,
		Settlements: []harness.EffectSettlement{{EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	request.ExpectedRevision, request.Decision = request.ExpectedRevision+1, settled
	if _, err = repository.CommitDecision(t.Context(), request); err != nil {
		t.Fatal(err)
	}
}

func assertTaskPhysicalState(t *testing.T, database *sql.DB, runID string, productStatus agentmodel.AgentTaskRunStatus, kernelStatus harness.RunState, owner string, fence int64) {
	t.Helper()
	var storedProduct, storedKernel, productOwner, kernelOwner string
	var productFence, kernelFence int64
	if err := database.QueryRowContext(t.Context(), `SELECT status, kernel_status, lease_owner, kernel_lease_owner, fencing_token, kernel_fencing_token FROM _agent_runs WHERE run_kind = 'task' AND run_id = ?`, runID).
		Scan(&storedProduct, &storedKernel, &productOwner, &kernelOwner, &productFence, &kernelFence); err != nil {
		t.Fatal(err)
	}
	if storedProduct != string(productStatus) || storedKernel != string(kernelStatus) || productOwner != owner || kernelOwner != owner || productFence != fence || kernelFence != fence {
		t.Fatalf("physical Task state product=%s kernel=%s product_fence=%s/%d kernel_fence=%s/%d", storedProduct, storedKernel, productOwner, productFence, kernelOwner, kernelFence)
	}
}
