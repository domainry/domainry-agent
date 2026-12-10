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
	enterpriseinteractive "github.com/domainry/domainry-agent/internal/enterprise/interactive"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
)

type interactiveEffectRunner struct {
	model harness.SnapshotRef
	calls int
}

func (runner *interactiveEffectRunner) InteractiveModelSnapshot(context.Context) (harness.SnapshotRef, error) {
	return runner.model, nil
}

func (runner *interactiveEffectRunner) Run(_ context.Context, request agentsdk.InteractiveRequest) (agentsdk.InteractiveResult, error) {
	runner.calls++
	return agentsdk.InteractiveResult{
		RunID: request.RunID, Status: "completed", Message: "durable answer", Model: "reasoner",
		Structured: map[string]any{"answer": "durable"}, Usage: map[string]any{"input_tokens": 7},
	}, nil
}

type interactiveEffectHost struct {
	authorization modulehost.InteractiveAuthorization
}

func (host interactiveEffectHost) ResolveInteractiveContext(context.Context, modulehost.InteractiveContextRequest) (agentsdk.GlobalContext, error) {
	return host.authorization.Context, nil
}

func (host interactiveEffectHost) AuthorizeInteractive(context.Context, modulehost.InteractiveAuthorizationRequest) (modulehost.InteractiveAuthorization, error) {
	return host.authorization, nil
}

func (interactiveEffectHost) AuthorizeInteractiveTask(context.Context, modulehost.InteractiveTaskAuthorizationRequest) (modulehost.InteractiveTaskAuthorization, error) {
	return modulehost.InteractiveTaskAuthorization{}, errors.New("unexpected Interactive Task authorization")
}

func (interactiveEffectHost) InvokeInteractiveTool(context.Context, modulehost.InteractiveToolInvocationRequest) (modulehost.InteractiveToolInvocationResult, error) {
	return modulehost.InteractiveToolInvocationResult{}, errors.New("unexpected Interactive Tool invocation")
}

func (interactiveEffectHost) StartInteractiveWorkflow(context.Context, modulehost.InteractiveWorkflowHandoffRequest) (string, error) {
	return "", errors.New("unexpected Interactive Workflow handoff")
}

func (interactiveEffectHost) WakeAgentTask(context.Context, string, string) {}

func TestInteractiveModelCallUsesDurableEffectRuntime(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 8, 30, 0, 0, time.UTC)
	state := agentapplication.NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	principal := modulehost.Principal{Known: true, TenantID: "tenant-interactive-effect", UserID: "user-effect", RoleKey: "operator", AuthorizationRevision: "auth-effect", AuthorizedActionKey: "agent.interactive.run"}
	global := agentsdk.GlobalContext{
		ContractVersion: "1", ContextRevision: "context-effect", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference(),
	}
	model := harness.SnapshotRef{Key: "interactive-model", Version: "1", Digest: harness.NewDigest([]byte("interactive-model-effect"))}
	runner := &interactiveEffectRunner{model: model}
	host := interactiveEffectHost{authorization: modulehost.InteractiveAuthorization{
		Principal: principal, Context: global, Agent: agentsdk.AgentSchema{
			Key: "assistant", Version: "1", ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 4, MaxToolCalls: 2, TimeoutSeconds: 30},
		},
	}}
	service := agentapplication.NewInteractiveExecutionService(agentapplication.InteractiveExecutionDependencies{
		State: state, Runner: runner, Host: host, Now: func() time.Time { return now },
	})
	request := agentapplication.InteractiveExecutionRequest{
		SessionID: "session-effect", IdempotencyKey: "interactive-effect-command", Message: "answer durably", Context: global, Principal: principal,
	}
	result, err := service.Execute(t.Context(), request)
	if err != nil || result.Run.Status != agentmodel.AgentInteractiveRunCompleted || result.Result.Message != "durable answer" || runner.calls != 1 {
		t.Fatalf("result=%+v provider_calls=%d err=%v", result, runner.calls, err)
	}
	for _, signal := range []harness.SignalKind{harness.SignalKindDispatchStarted, harness.SignalKindEffectsSettled, harness.SignalKindComplete} {
		var count int
		if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'interactive' AND run_id = ? AND signal_kind = ?`, result.Run.ID, string(signal)).Scan(&count); err != nil || count != 1 {
			t.Fatalf("Interactive signal %s count=%d err=%v", signal, count, err)
		}
	}
	var effectCount int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_effects WHERE run_namespace = 'interactive' AND run_id = ? AND handler_key = ? AND status = 'succeeded'`, result.Run.ID, enterpriseinteractive.ModelEffectHandlerKey).Scan(&effectCount); err != nil || effectCount != 1 {
		t.Fatalf("Interactive Model Effect count=%d err=%v", effectCount, err)
	}
	var operationScope, operationKind string
	var operationRunAttempt, operationStep, operationAttempt int64
	if err = database.QueryRowContext(t.Context(), `SELECT operation_scope,operation_kind,operation_run_attempt,operation_step,operation_attempt FROM _agent_run_effects WHERE run_namespace='interactive' AND run_id=? AND handler_key=?`, result.Run.ID, enterpriseinteractive.ModelEffectHandlerKey).
		Scan(&operationScope, &operationKind, &operationRunAttempt, &operationStep, &operationAttempt); err != nil || operationScope != "interactive.model" || operationKind != "run" || operationRunAttempt != 1 || operationStep != 0 || operationAttempt != 1 {
		t.Fatalf("Interactive Model operation=%s/%s/%d/%d/%d err=%v", operationScope, operationKind, operationRunAttempt, operationStep, operationAttempt, err)
	}
	replayed, err := service.Execute(t.Context(), request)
	if err != nil || replayed.Run.ID != result.Run.ID || runner.calls != 1 {
		t.Fatalf("replayed=%+v provider_calls=%d err=%v", replayed, runner.calls, err)
	}
}

func TestInteractiveHarnessAdmissionAndTaskHandoffCommitFrozenRuns(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Now().UTC().Truncate(time.Millisecond)
	service := agentapplication.NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	principal := modulehost.Principal{Known: true, TenantID: "tenant-interactive-harness", UserID: "user-1", RoleKey: "operator", AuthorizationRevision: "auth-1", AuthorizedActionKey: "agent.interactive.run"}
	global := agentsdk.GlobalContext{ContractVersion: "1", ContextRevision: "context-1", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference()}
	model := harness.SnapshotRef{Key: "interactive-model", Version: "1", Digest: harness.NewDigest([]byte("interactive-model"))}
	interactiveEnvelope, err := enterpriseinteractive.NewRunCompiler().Compile(enterpriseinteractive.RunCompileRequest{
		RunID: "interactive-harness-1", SessionID: "session-1", IdempotencyKey: "interactive-command-1", Message: "review", Model: model, HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(),
		Authorization: modulehost.InteractiveAuthorization{Principal: principal, Context: global, Agent: agentsdk.AgentSchema{Key: "assistant", Version: "1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	interactive := agentmodel.AgentInteractiveRun{
		ID: string(interactiveEnvelope.ID()), SessionID: "session-1", TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey,
		RouteKey: global.RouteKey, AgentKey: global.AgentKey, EntrypointKey: global.EntrypointKey, ContextRevision: global.ContextRevision, Context: global,
		Authorization: agentmodel.AgentAuthorizationEvidence{Decision: "allow", AuthorizationRevision: principal.AuthorizationRevision},
		Status:        agentmodel.AgentInteractiveRunRunning, IdempotencyKey: "interactive-command-1", CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	created, replay, err := repository.CreateInteractiveHarnessRun(t.Context(), interactive, interactiveEnvelope)
	if err != nil || replay || created.ID != interactive.ID {
		t.Fatalf("create=%+v replay=%v err=%v", created, replay, err)
	}
	storedInteractive, found, err := repository.getHarnessRunEnvelope(t.Context(), interactive.TenantID, agentRunKindInteractive, interactive.ID)
	if err != nil || !found || !interactiveEnvelope.Equal(storedInteractive) {
		t.Fatalf("Interactive envelope found=%v err=%v", found, err)
	}
	assertHarnessAdmissionState(t, store, agentRunKindInteractive, interactive.TenantID, interactiveEnvelope.ID(), interactiveEnvelope.Policy().RetryPolicy())
	claim, claimed, err := repository.ClaimInteractiveRun(t.Context(), interactive.TenantID, interactive.ID, "interactive-handoff-worker", now, time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim found=%v err=%v", claimed, err)
	}
	claimedContext := agentapplication.ContextWithInteractiveRunClaim(t.Context(), claim)

	taskDefinition := agentsdk.AgentTaskDefinition{
		ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "assistant", Instruction: "Review",
		InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
		SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
	}
	taskRequest := agentsdk.TaskRequest{TaskRunID: "task-from-interactive-1", TenantID: interactive.TenantID, Task: taskDefinition, Input: map[string]any{"record": "record-1"}, IdempotencyKey: interactive.ID + ":handoff-1", MaxAttempts: 1}
	taskModel, err := enterprisetask.FreezeSnapshotReference("task-model", "1", map[string]any{"model": "reasoner"})
	if err != nil {
		t.Fatal(err)
	}
	supervision, err := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 2, 1, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	taskEnvelope, err := enterprisetask.NewRunCompiler().Compile(enterprisetask.RunCompileRequest{Task: taskRequest, Model: taskModel, HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(), Parent: &harness.RunReference{
		Kind:      harness.RunRelationSupervised,
		Namespace: enterpriseinteractive.RunNamespace, ScopeKey: enterpriseinteractive.RunScopeKey(interactive.TenantID), RunID: harness.RunID(interactive.ID),
		EffectID: harness.EffectID("handoff:" + taskRequest.IdempotencyKey), DelegatedCostUnits: 20, Supervision: &supervision,
	}})
	if err != nil {
		t.Fatal(err)
	}
	task := agentmodel.AgentTaskRun{
		ID: taskRequest.TaskRunID, TenantID: taskRequest.TenantID, InteractiveRunID: interactive.ID, TaskKey: taskDefinition.Key, TaskVersion: taskDefinition.Version,
		Status: agentmodel.AgentTaskRunPending, Input: taskRequest.Input, MaxAttempts: 1, MaxCostUnits: 20, IdempotencyKey: taskRequest.IdempotencyKey, CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	handedOff, replay, err := service.HandoffTaskRun(claimedContext, interactive, agentpersistence.AgentInteractiveRoute{
		RouteType: agentsdk.AgentRouteTask, TargetKey: task.TaskKey, TargetVersion: task.TaskVersion, IdempotencyKey: task.IdempotencyKey,
	}, task, taskEnvelope)
	if err != nil || replay || handedOff.TaskRunID != task.ID || handedOff.Status != agentmodel.AgentInteractiveRunHandedOff {
		t.Fatalf("handoff=%+v replay=%v err=%v", handedOff, replay, err)
	}
	storedTask, found, err := repository.getHarnessRunEnvelope(t.Context(), task.TenantID, agentRunKindTask, task.ID)
	if err != nil || !found || !taskEnvelope.Equal(storedTask) {
		t.Fatalf("Task envelope found=%v err=%v", found, err)
	}
	assertHarnessAdmissionState(t, store, agentRunKindTask, task.TenantID, taskEnvelope.ID(), taskEnvelope.Policy().RetryPolicy())
	storedInteractiveAfter, found, err := repository.getHarnessRunEnvelope(t.Context(), interactive.TenantID, agentRunKindInteractive, interactive.ID)
	if err != nil || !found || !interactiveEnvelope.Equal(storedInteractiveAfter) {
		t.Fatalf("handoff changed Interactive envelope: found=%v err=%v", found, err)
	}
}

func TestInteractiveKernelAndTerminalProjectionCommitAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	service := agentapplication.NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	principal := modulehost.Principal{Known: true, TenantID: "tenant-interactive-atomic", UserID: "user-atomic", RoleKey: "operator", AuthorizationRevision: "auth-atomic", AuthorizedActionKey: "agent.interactive.run"}
	global := agentsdk.GlobalContext{ContractVersion: "1", ContextRevision: "context-atomic", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference()}
	model := harness.SnapshotRef{Key: "interactive-model", Version: "1", Digest: harness.NewDigest([]byte("interactive-model"))}
	envelope, err := enterpriseinteractive.NewRunCompiler().Compile(enterpriseinteractive.RunCompileRequest{
		RunID: "interactive-atomic-terminal", SessionID: "session-atomic", IdempotencyKey: "interactive-atomic-command", Message: "review", Model: model, HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(),
		Authorization: modulehost.InteractiveAuthorization{Principal: principal, Context: global, Agent: agentsdk.AgentSchema{Key: "assistant", Version: "1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	authority := agentpersistence.AgentInteractiveAuthority{Known: true, TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision}
	created, replayed, err := service.CreateInteractiveRun(t.Context(), agentmodel.AgentInteractiveRun{
		ID: string(envelope.ID()), SessionID: "session-atomic", IdempotencyKey: "interactive-atomic-command", Context: global,
	}, authority, envelope)
	if err != nil || replayed {
		t.Fatalf("created=%+v replayed=%v err=%v", created, replayed, err)
	}
	claim, found, err := repository.ClaimInteractiveRun(t.Context(), created.TenantID, created.ID, "interactive-terminal-worker", now, time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v err=%v", found, err)
	}
	claimedContext := agentapplication.ContextWithInteractiveRunClaim(t.Context(), claim)
	assertInteractivePhysicalState(t, database, created.ID, agentmodel.AgentInteractiveRunRunning, harness.RunStateQueued)
	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_interactive_terminal_projection BEFORE UPDATE ON _agent_runs WHEN NEW.run_kind = 'interactive' AND NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'injected Interactive projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, err = service.Complete(claimedContext, created, agentmodel.AgentInteractiveRunCompleted, map[string]any{"answer": "done"}, ""); err == nil {
		t.Fatal("Interactive projection failure unexpectedly committed")
	}
	assertInteractivePhysicalState(t, database, created.ID, agentmodel.AgentInteractiveRunRunning, harness.RunStateRunning)
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_interactive_terminal_projection`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	completed, err := service.Complete(claimedContext, created, agentmodel.AgentInteractiveRunCompleted, map[string]any{"answer": "done"}, "")
	if err != nil || completed.Status != agentmodel.AgentInteractiveRunCompleted {
		t.Fatalf("completed=%+v err=%v", completed, err)
	}
	assertInteractivePhysicalState(t, database, created.ID, agentmodel.AgentInteractiveRunCompleted, harness.RunStateCompleted)
	var journals int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'interactive' AND run_id = ? AND signal_kind = 'complete'`, created.ID).Scan(&journals); err != nil || journals != 1 {
		t.Fatalf("Interactive terminal journals=%d err=%v", journals, err)
	}
}

func TestInteractiveTaskHandoffCommitsParentKernelAndChildAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	service := agentapplication.NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	principal := modulehost.Principal{Known: true, TenantID: "tenant-interactive-handoff", UserID: "user-handoff", RoleKey: "operator", AuthorizationRevision: "auth-handoff", AuthorizedActionKey: "agent.interactive.run"}
	global := agentsdk.GlobalContext{ContractVersion: "1", ContextRevision: "context-handoff", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference()}
	model := harness.SnapshotRef{Key: "interactive-model", Version: "1", Digest: harness.NewDigest([]byte("interactive-model"))}
	interactiveEnvelope, err := enterpriseinteractive.NewRunCompiler().Compile(enterpriseinteractive.RunCompileRequest{
		RunID: "interactive-atomic-handoff", SessionID: "session-handoff", IdempotencyKey: "interactive-handoff-command", Message: "review", Model: model, HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(),
		Authorization: modulehost.InteractiveAuthorization{Principal: principal, Context: global, Agent: agentsdk.AgentSchema{Key: "assistant", Version: "1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	authority := agentpersistence.AgentInteractiveAuthority{Known: true, TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision}
	created, replayed, err := service.CreateInteractiveRun(t.Context(), agentmodel.AgentInteractiveRun{
		ID: string(interactiveEnvelope.ID()), SessionID: "session-handoff", IdempotencyKey: "interactive-handoff-command", Context: global,
	}, authority, interactiveEnvelope)
	if err != nil || replayed {
		t.Fatalf("created=%+v replayed=%v err=%v", created, replayed, err)
	}
	claim, found, err := repository.ClaimInteractiveRun(t.Context(), created.TenantID, created.ID, "interactive-task-worker", now, time.Minute)
	if err != nil || !found {
		t.Fatalf("claim found=%v err=%v", found, err)
	}
	claimedContext := agentapplication.ContextWithInteractiveRunClaim(t.Context(), claim)
	taskDefinition := agentsdk.AgentTaskDefinition{
		ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "assistant", Instruction: "Review",
		InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
		SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
	}
	taskRequest := agentsdk.TaskRequest{
		TaskRunID: "task-interactive-atomic-handoff", TenantID: created.TenantID, Task: taskDefinition, Input: map[string]any{"record": "record-atomic"},
		IdempotencyKey: created.ID + ":handoff", MaxAttempts: 1,
	}
	taskModel, err := enterprisetask.FreezeSnapshotReference("task-model", "1", map[string]any{"model": "reasoner"})
	if err != nil {
		t.Fatal(err)
	}
	supervision, err := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 2, 1, 1, 20)
	if err != nil {
		t.Fatal(err)
	}
	taskEnvelope, err := enterprisetask.NewRunCompiler().Compile(enterprisetask.RunCompileRequest{Task: taskRequest, Model: taskModel, HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(), Parent: &harness.RunReference{
		Kind:      harness.RunRelationSupervised,
		Namespace: enterpriseinteractive.RunNamespace, ScopeKey: enterpriseinteractive.RunScopeKey(created.TenantID), RunID: harness.RunID(created.ID),
		EffectID: harness.EffectID("handoff:" + taskRequest.IdempotencyKey), DelegatedCostUnits: 20, Supervision: &supervision,
	}})
	if err != nil {
		t.Fatal(err)
	}
	task := agentmodel.AgentTaskRun{
		ID: taskRequest.TaskRunID, TenantID: taskRequest.TenantID, InteractiveRunID: created.ID, TaskKey: taskDefinition.Key, TaskVersion: taskDefinition.Version,
		Status: agentmodel.AgentTaskRunPending, Input: taskRequest.Input, MaxAttempts: 1, MaxCostUnits: 20, IdempotencyKey: taskRequest.IdempotencyKey, CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	route := agentpersistence.AgentInteractiveRoute{RouteType: agentsdk.AgentRouteTask, TargetKey: task.TaskKey, TargetVersion: task.TaskVersion, IdempotencyKey: task.IdempotencyKey}
	if _, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_interactive_child_task BEFORE INSERT ON _agent_runs WHEN NEW.run_kind = 'task' AND NEW.run_id = 'task-interactive-atomic-handoff' BEGIN SELECT RAISE(ABORT, 'injected child Task failure'); END`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	if _, _, err = service.HandoffTaskRun(claimedContext, created, route, task, taskEnvelope); err == nil {
		t.Fatal("Interactive Task handoff projection failure unexpectedly committed")
	}
	assertInteractivePhysicalState(t, database, created.ID, agentmodel.AgentInteractiveRunRunning, harness.RunStateRunning)
	if _, found, getErr := repository.Get(t.Context(), task.TenantID, task.ID); getErr != nil || found {
		t.Fatalf("rolled-back child Task found=%v err=%v", found, getErr)
	}
	var terminalJournals int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'interactive' AND run_id = ? AND signal_kind = 'wait'`, created.ID).Scan(&terminalJournals); err != nil || terminalJournals != 0 {
		t.Fatalf("rolled-back Interactive handoff journals=%d err=%v", terminalJournals, err)
	}
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_interactive_child_task`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	handedOff, replayed, err := service.HandoffTaskRun(claimedContext, created, route, task, taskEnvelope)
	if err != nil || replayed || handedOff.Status != agentmodel.AgentInteractiveRunHandedOff || handedOff.TaskRunID != task.ID {
		t.Fatalf("handedOff=%+v replayed=%v err=%v", handedOff, replayed, err)
	}
	assertInteractivePhysicalState(t, database, created.ID, agentmodel.AgentInteractiveRunHandedOff, harness.RunStateWaiting)
	storedTask, found, err := repository.Get(t.Context(), task.TenantID, task.ID)
	if err != nil || !found || storedTask.Status != agentmodel.AgentTaskRunPending {
		t.Fatalf("stored child Task=%+v found=%v err=%v", storedTask, found, err)
	}
	storedEnvelope, found, err := repository.getHarnessRunEnvelope(t.Context(), task.TenantID, agentRunKindTask, task.ID)
	if err != nil || !found || !taskEnvelope.Equal(storedEnvelope) {
		t.Fatalf("stored child Task envelope found=%v err=%v", found, err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_journal WHERE run_namespace = 'interactive' AND run_id = ? AND signal_kind = 'wait'`, created.ID).Scan(&terminalJournals); err != nil || terminalJournals != 1 {
		t.Fatalf("committed Interactive handoff journals=%d err=%v", terminalJournals, err)
	}
}

func TestInteractiveReadRejectsPhysicalProjectionDrift(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	run := agentmodel.AgentInteractiveRun{
		ID: "interactive-projection-drift", SessionID: "session-drift", TenantID: "tenant-drift", UserID: "user-drift", RoleKey: "operator",
		Status: agentmodel.AgentInteractiveRunRunning, IdempotencyKey: "interactive-drift-command", CreatedAt: now, UpdatedAt: now, Revision: 1,
	}
	if _, replayed, err := createAgentTestInteractiveRun(t, repository, run); err != nil || replayed {
		t.Fatalf("replayed=%v err=%v", replayed, err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET status = 'completed' WHERE run_kind = 'interactive' AND run_id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.GetInteractiveRun(t.Context(), run.TenantID, run.ID); err == nil || !strings.Contains(err.Error(), "physical projection") {
		t.Fatalf("Interactive physical projection drift was not rejected: %v", err)
	}
}

func TestInteractiveRecoveryAndCASFieldsUsePhysicalColumns(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 11, 30, 0, 0, time.UTC)
	completedAt := now.Add(time.Second)
	run := agentmodel.AgentInteractiveRun{
		ID: "interactive-physical-runtime", ExternalRunID: "provider-1", SessionID: "session-physical", TenantID: "tenant-physical",
		UserID: "user-physical", RoleKey: "operator", RouteKey: "tenant.review", AgentKey: "assistant", EntrypointKey: "assistant.global",
		ContextRevision: "context-physical", Authorization: agentmodel.AgentAuthorizationEvidence{AuthorizationRevision: "auth-physical"},
		Status: agentmodel.AgentInteractiveRunCompleted, RouteType: agentsdk.AgentRouteWorkflow, RoutedTargetKey: "approve", RoutedTargetVersion: "2",
		ProcessID: "process-physical", ProposalID: "proposal-physical", StructuredResult: map[string]any{"answer": "done"}, Model: "reasoner",
		Usage: map[string]any{"input_tokens": 5}, ToolCallCount: 2, ErrorCode: "", IdempotencyKey: "interactive-physical-command",
		CreatedAt: now, UpdatedAt: completedAt, CompletedAt: &completedAt, Revision: 4,
	}
	if _, replayed, err := createAgentTestInteractiveRun(t, repository, run); err != nil || replayed {
		t.Fatalf("replayed=%v err=%v", replayed, err)
	}
	var payload []byte
	var payloadVersion, revision, toolCalls, storedCompletedAt int64
	var routeKey, agentKey, contextRevision, authorizationRevision, externalRunID, routeType, targetKey, targetVersion, model string
	if err := database.QueryRowContext(t.Context(), `SELECT payload_json, interactive_payload_version, interactive_revision, interactive_route_key, interactive_agent_key, interactive_context_revision, interactive_authorization_revision, interactive_external_run_id, interactive_route_type, interactive_routed_target_key, interactive_routed_target_version, interactive_model, interactive_tool_call_count, interactive_completed_at FROM _agent_runs WHERE run_kind = 'interactive' AND run_id = ?`, run.ID).
		Scan(&payload, &payloadVersion, &revision, &routeKey, &agentKey, &contextRevision, &authorizationRevision, &externalRunID, &routeType, &targetKey, &targetVersion, &model, &toolCalls, &storedCompletedAt); err != nil {
		t.Fatal(err)
	}
	if payloadVersion != interactiveRunValueSnapshotVersion || revision != run.Revision || routeKey != run.RouteKey || agentKey != run.AgentKey || contextRevision != run.ContextRevision ||
		authorizationRevision != run.Authorization.AuthorizationRevision || externalRunID != run.ExternalRunID || routeType != run.RouteType || targetKey != run.RoutedTargetKey ||
		targetVersion != run.RoutedTargetVersion || model != run.Model || toolCalls != int64(run.ToolCallCount) || storedCompletedAt != completedAt.UnixMilli() {
		t.Fatalf("unexpected Interactive physical projection revision=%d route=%q agent=%q context=%q auth=%q external=%q type=%q target=%q/%q model=%q tools=%d completed=%d", revision, routeKey, agentKey, contextRevision, authorizationRevision, externalRunID, routeType, targetKey, targetVersion, model, toolCalls, storedCompletedAt)
	}
	var snapshot map[string]json.RawMessage
	if err := json.Unmarshal(payload, &snapshot); err != nil {
		t.Fatal(err)
	}
	if _, found := snapshot["physical_digest"]; found {
		t.Fatal("Interactive value snapshot still duplicates physical fields through physical_digest")
	}
	for _, hotField := range []string{
		"id", "external_run_id", "session_id", "tenant_id", "user_id", "role_key", "route_key", "agent_key", "entrypoint_key", "context_revision",
		"status", "route_type", "routed_target_key", "routed_target_version", "process_id", "task_run_id", "proposal_id", "model", "tool_call_count",
		"error_code", "idempotency_key", "created_at", "updated_at", "completed_at", "revision",
	} {
		if _, found := snapshot[hotField]; found {
			t.Errorf("Interactive hot field %q remained in payload_json", hotField)
		}
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET interactive_tool_call_count = -1 WHERE run_kind = 'interactive' AND run_id = ?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.GetInteractiveRun(t.Context(), run.TenantID, run.ID); err == nil || !strings.Contains(err.Error(), "physical projection") {
		t.Fatalf("Interactive runtime projection drift was not rejected: %v", err)
	}
}

func TestInteractiveClaimHeartbeatAndTakeoverFenceStaleWorker(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	service := agentapplication.NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	principal := modulehost.Principal{Known: true, TenantID: "tenant-interactive-claim", UserID: "user-claim", RoleKey: "operator", AuthorizationRevision: "auth-claim", AuthorizedActionKey: "agent.interactive.run"}
	global := agentsdk.GlobalContext{ContractVersion: "1", ContextRevision: "context-claim", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference()}
	model := harness.SnapshotRef{Key: "interactive-model", Version: "1", Digest: harness.NewDigest([]byte("interactive-model-claim"))}
	envelope, err := enterpriseinteractive.NewRunCompiler().Compile(enterpriseinteractive.RunCompileRequest{
		RunID: "interactive-claim-takeover", SessionID: "session-claim", IdempotencyKey: "interactive-claim-command", Message: "claim", Model: model, HandlerDigest: harnessStoreTestHandlerDigest(), ReleaseDigest: harnessStoreTestReleaseDigest(),
		Authorization: modulehost.InteractiveAuthorization{Principal: principal, Context: global, Agent: agentsdk.AgentSchema{Key: "assistant", Version: "1"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	authority := agentpersistence.AgentInteractiveAuthority{Known: true, TenantID: principal.TenantID, UserID: principal.UserID, RoleKey: principal.RoleKey, AuthorizationRevision: principal.AuthorizationRevision}
	created, replayed, err := service.CreateInteractiveRun(t.Context(), agentmodel.AgentInteractiveRun{
		ID: string(envelope.ID()), SessionID: "session-claim", IdempotencyKey: "interactive-claim-command", Context: global,
	}, authority, envelope)
	if err != nil || replayed {
		t.Fatalf("created=%+v replayed=%v err=%v", created, replayed, err)
	}
	var payloadBeforeClaim []byte
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_runs WHERE run_kind='interactive' AND run_id=?`, created.ID).Scan(&payloadBeforeClaim); err != nil {
		t.Fatal(err)
	}
	first, found, err := repository.ClaimInteractiveRun(t.Context(), created.TenantID, created.ID, "interactive-worker-1", now, time.Second)
	if err != nil || !found || first.Fence != 1 {
		t.Fatalf("first claim=%+v found=%v err=%v", first, found, err)
	}
	var payloadAfterClaim []byte
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_runs WHERE run_kind='interactive' AND run_id=?`, created.ID).Scan(&payloadAfterClaim); err != nil {
		t.Fatal(err)
	}
	if string(payloadBeforeClaim) != string(payloadAfterClaim) {
		t.Fatal("Interactive Ready Queue claim rewrote the cold payload")
	}
	if _, found, err = repository.ClaimInteractiveRun(t.Context(), created.TenantID, created.ID, "interactive-worker-2", now.Add(500*time.Millisecond), time.Second); err != nil || found {
		t.Fatalf("live lease was stolen found=%v err=%v", found, err)
	}
	if renewed, heartbeatErr := repository.HeartbeatInteractiveRun(t.Context(), first.Lease(), now.Add(500*time.Millisecond), time.Second); heartbeatErr != nil || !renewed {
		t.Fatalf("heartbeat renewed=%v err=%v", renewed, heartbeatErr)
	}
	now = now.Add(2 * time.Second)
	second, found, err := repository.ClaimInteractiveRun(t.Context(), created.TenantID, created.ID, "interactive-worker-2", now, time.Minute)
	if err != nil || !found || second.Fence != first.Fence+1 {
		t.Fatalf("takeover claim=%+v found=%v err=%v", second, found, err)
	}
	if renewed, heartbeatErr := repository.HeartbeatInteractiveRun(t.Context(), first.Lease(), now, time.Second); heartbeatErr != nil || renewed {
		t.Fatalf("stale heartbeat renewed=%v err=%v", renewed, heartbeatErr)
	}
	lease := store.leaseRuntime.snapshot().Interactive
	if lease.Takeovers != 1 || lease.Recovery.Samples != 1 || lease.Recovery.P50Milliseconds != 500 || lease.Heartbeats != 2 || lease.LeaseLost != 1 {
		t.Fatalf("physical Interactive lease recovery=%+v", lease)
	}
	if _, err = service.Complete(agentapplication.ContextWithInteractiveRunClaim(t.Context(), first), created, agentmodel.AgentInteractiveRunCompleted, map[string]any{"owner": "stale"}, ""); err == nil {
		t.Fatal("stale Interactive worker committed after takeover")
	}
	completed, err := service.Complete(agentapplication.ContextWithInteractiveRunClaim(t.Context(), second), created, agentmodel.AgentInteractiveRunCompleted, map[string]any{"owner": "current"}, "")
	if err != nil || completed.Status != agentmodel.AgentInteractiveRunCompleted {
		t.Fatalf("current worker completed=%+v err=%v", completed, err)
	}
}

func TestInteractiveRecoveryReusesSettledModelEffectAfterTerminalCommitFailure(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestAgentTaskRunStore(t, store)
	now := time.Date(2026, 12, 3, 13, 0, 0, 0, time.UTC)
	state := agentapplication.NewInteractiveStateServiceWithClock(repository, func() time.Time { return now })
	principal := modulehost.Principal{Known: true, TenantID: "tenant-interactive-recovery", UserID: "user-recovery", RoleKey: "operator", AuthorizationRevision: "auth-recovery", AuthorizedActionKey: "agent.interactive.run"}
	global := agentsdk.GlobalContext{ContractVersion: "1", ContextRevision: "context-recovery", EntrypointKey: "assistant", AgentKey: "assistant", RouteKey: "tenant", Principal: principal.Reference()}
	model := harness.SnapshotRef{Key: "interactive-model", Version: "1", Digest: harness.NewDigest([]byte("interactive-model-recovery"))}
	runner := &interactiveEffectRunner{model: model}
	host := interactiveEffectHost{authorization: modulehost.InteractiveAuthorization{
		Principal: principal, Context: global, Agent: agentsdk.AgentSchema{Key: "assistant", Version: "1", ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 4, MaxToolCalls: 2, TimeoutSeconds: 30}},
	}}
	service := agentapplication.NewInteractiveExecutionService(agentapplication.InteractiveExecutionDependencies{
		State: state, Runner: runner, Host: host, Now: func() time.Time { return now }, WorkerID: "interactive-recovery-worker", LeaseTTL: time.Second,
	})
	if _, err := database.ExecContext(t.Context(), `CREATE TRIGGER fail_interactive_recovery_terminal BEFORE UPDATE ON _agent_runs WHEN NEW.run_kind = 'interactive' AND NEW.status = 'completed' BEGIN SELECT RAISE(ABORT, 'injected Interactive recovery projection failure'); END`); err != nil {
		t.Fatal(err)
	}
	request := agentapplication.InteractiveExecutionRequest{SessionID: "session-recovery", IdempotencyKey: "interactive-recovery-command", Message: "recover", Context: global, Principal: principal}
	failed, err := service.Execute(t.Context(), request)
	if err == nil || failed.Run.Status == agentmodel.AgentInteractiveRunCompleted || runner.calls != 1 {
		t.Fatalf("first result=%+v provider_calls=%d err=%v", failed, runner.calls, err)
	}
	if _, err = database.ExecContext(t.Context(), `DROP TRIGGER fail_interactive_recovery_terminal`); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	tick, err := agentapplication.NewInteractiveRunExecutionSource(service).Recover(t.Context())
	if err != nil || !tick.Worked || tick.ProcessedCount != 1 {
		t.Fatalf("recovery tick=%+v err=%v", tick, err)
	}
	if runner.calls != 1 {
		t.Fatalf("settled Model Effect called Provider again: %d", runner.calls)
	}
	stored, found, err := repository.getInteractiveByIdempotency(t.Context(), principal.TenantID, request.IdempotencyKey)
	if err != nil || !found || stored.Status != agentmodel.AgentInteractiveRunCompleted {
		t.Fatalf("recovered run=%+v found=%v err=%v", stored, found, err)
	}
}

func assertInteractivePhysicalState(t *testing.T, database interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, runID string, productStatus agentmodel.AgentInteractiveRunStatus, kernelStatus harness.RunState) {
	t.Helper()
	var storedProduct, storedKernel, productOwner, kernelOwner string
	var productFence, kernelFence int64
	if err := database.QueryRowContext(t.Context(), `SELECT status, kernel_status, lease_owner, kernel_lease_owner, fencing_token, kernel_fencing_token FROM _agent_runs WHERE run_kind = 'interactive' AND run_id = ?`, runID).
		Scan(&storedProduct, &storedKernel, &productOwner, &kernelOwner, &productFence, &kernelFence); err != nil {
		t.Fatal(err)
	}
	if storedProduct != string(productStatus) || storedKernel != string(kernelStatus) || productOwner == "" || kernelOwner != productOwner || productFence <= 0 || kernelFence != productFence {
		t.Fatalf("Interactive physical state product=%s kernel=%s product_fence=%s/%d kernel_fence=%s/%d", storedProduct, storedKernel, productOwner, productFence, kernelOwner, kernelFence)
	}
}
