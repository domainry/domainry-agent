package application

import (
	"context"
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/execution"
)

type taskFailureUsageState struct {
	agentpersistence.AgentTaskStateService
	failed agentmodel.AgentTaskRun
	code   string
}

func (s *taskFailureUsageState) FailAttempt(_ context.Context, run agentmodel.AgentTaskRun, owner string, token int64, _, code string, retryable bool, _ time.Time) (agentmodel.AgentTaskRun, error) {
	if owner != run.Lease.Owner || token != run.Lease.FencingToken || retryable {
		return agentmodel.AgentTaskRun{}, errors.New("failure changed the task fence or retried invalid output")
	}
	s.failed, s.code = run, code
	run.Status = agentmodel.AgentTaskRunDeadLetter
	return run, nil
}

type taskFailureUsageProvider struct {
	agentsdk.TaskRunner
	result agentsdk.TaskResult
	err    error
}

type taskBudgetCaptureProvider struct {
	agentsdk.TaskRunner
	budget  execution.TaskBudget
	request agentsdk.TaskRequest
	found   bool
}

type taskReconciliationProvider struct {
	agentsdk.TaskRunner
	startResult agentsdk.TaskResult
	startErr    error
	pollResults []agentsdk.TaskResult
	pollErrors  []error
	starts      int
	polls       int
	startKeys   []string
	pollKeys    []string
}

func (p *taskReconciliationProvider) Start(_ context.Context, request agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	p.starts++
	p.startKeys = append(p.startKeys, request.ProviderAttemptIdempotencyKey)
	return p.startResult, p.startErr
}

func (p *taskReconciliationProvider) Poll(_ context.Context, _ string, key string) (agentsdk.TaskResult, error) {
	index := p.polls
	p.polls++
	p.pollKeys = append(p.pollKeys, key)
	var result agentsdk.TaskResult
	var err error
	if index < len(p.pollResults) {
		result = p.pollResults[index]
	}
	if index < len(p.pollErrors) {
		err = p.pollErrors[index]
	}
	return result, err
}

type taskReconciliationState struct {
	agentpersistence.AgentTaskStateService
	failed     agentmodel.AgentTaskRun
	completed  agentmodel.AgentTaskRun
	completion agentpersistence.AgentTaskRunCompletion
}

func (s *taskReconciliationState) FailAttempt(_ context.Context, run agentmodel.AgentTaskRun, owner string, token int64, _, code string, retryable bool, _ time.Time) (agentmodel.AgentTaskRun, error) {
	if !run.Lease.Matches(owner, token) || retryable {
		return agentmodel.AgentTaskRun{}, errors.New("reconciliation failure changed the task fence or retried an uncertain outcome")
	}
	run.Status, run.LastErrorCode = agentmodel.AgentTaskRunDeadLetter, code
	s.failed = run
	return run, nil
}

func (s *taskReconciliationState) Complete(_ context.Context, run agentmodel.AgentTaskRun, owner string, token int64, completion agentpersistence.AgentTaskRunCompletion) (agentmodel.AgentTaskRun, error) {
	if !run.Lease.Matches(owner, token) {
		return agentmodel.AgentTaskRun{}, errors.New("reconciliation completion changed the task fence")
	}
	run.Status, run.Reconciliation = completion.Status, completion.Reconciliation
	s.completed, s.completion = run, completion
	return run, nil
}

func (p *taskBudgetCaptureProvider) Start(ctx context.Context, request agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	p.budget, p.found = execution.TaskBudgetFromContext(ctx)
	p.request = request
	return agentsdk.TaskResult{Status: agentsdk.ProviderRunCompleted}, nil
}

type taskWaitingApprovalState struct {
	agentpersistence.AgentTaskStateService
	waited    agentmodel.AgentTaskRun
	proposal  string
	completed bool
	failed    bool
}

func (s *taskWaitingApprovalState) WaitForApproval(_ context.Context, run agentmodel.AgentTaskRun, owner string, token int64, proposalID string, evidence agentmodel.AgentTaskExecutionEvidence) (agentmodel.AgentTaskRun, error) {
	if owner != run.Lease.Owner || token != run.Lease.FencingToken {
		return agentmodel.AgentTaskRun{}, errors.New("approval wait changed the task fence")
	}
	run.Status, run.Evidence = agentmodel.AgentTaskRunWaitingApproval, evidence
	s.waited, s.proposal = run, proposalID
	return run, nil
}

func (s *taskWaitingApprovalState) Complete(context.Context, agentmodel.AgentTaskRun, string, int64, agentpersistence.AgentTaskRunCompletion) (agentmodel.AgentTaskRun, error) {
	s.completed = true
	return agentmodel.AgentTaskRun{}, errors.New("waiting approval task was completed")
}

func (s *taskWaitingApprovalState) FailAttempt(context.Context, agentmodel.AgentTaskRun, string, int64, string, string, bool, time.Time) (agentmodel.AgentTaskRun, error) {
	s.failed = true
	return agentmodel.AgentTaskRun{}, errors.New("waiting approval task was failed")
}

func (p taskFailureUsageProvider) Start(context.Context, agentsdk.TaskRequest) (agentsdk.TaskResult, error) {
	return p.result, p.err
}

func TestTaskProviderReceivesOnlyCurrentAttemptBudgetUsage(t *testing.T) {
	provider := &taskBudgetCaptureProvider{}
	service := NewTaskExecutionService(nil, provider, "worker")
	run := agentmodel.AgentTaskRun{
		ID: "task-budget", WorkspaceID: "workspace", IdempotencyKey: "stable-business-intent", Attempt: 2, MaxToolCalls: 4, MaxCostUnits: 5,
		Evidence: agentmodel.AgentTaskExecutionEvidence{ToolInvocations: []agentmodel.AgentTaskToolInvocationEvidence{
			{Ref: "attempt-1-a", Attempt: 1, CostUnits: 50},
			{Ref: "attempt-1-b", Attempt: 1, CostUnits: 50},
			{Ref: "attempt-2-a", Attempt: 2, CostUnits: 2},
		}},
	}
	if _, _, _, err := service.runProvider(t.Context(), run, modulehost.TaskAuthorization{}, "credential"); err != nil {
		t.Fatal(err)
	}
	if !provider.found || provider.budget.Limit.Calls != 4 || provider.budget.Limit.Cost != 5 || provider.budget.Used.Calls != 1 || provider.budget.Used.Cost != 2 {
		t.Fatalf("provider budget=%+v found=%v", provider.budget, provider.found)
	}
	if provider.request.ProviderAttemptIdempotencyKey != taskProviderAttemptKey(run) {
		t.Fatalf("provider attempt key=%q want=%q", provider.request.ProviderAttemptIdempotencyKey, taskProviderAttemptKey(run))
	}
	if provider.request.IdempotencyKey != run.IdempotencyKey {
		t.Fatalf("provider operation key=%q want=%q", provider.request.IdempotencyKey, run.IdempotencyKey)
	}
	previous := run
	previous.Attempt--
	if taskProviderAttemptKey(previous) == provider.request.ProviderAttemptIdempotencyKey {
		t.Fatal("distinct task attempts reused the same provider idempotency key")
	}
}

func TestTaskWorkerRequiresReconciliationAfterAcceptedProviderPollFailure(t *testing.T) {
	provider := &taskReconciliationProvider{
		startResult: agentsdk.TaskResult{ExternalRunID: "provider-run-1", Status: agentsdk.ProviderRunAccepted},
		pollErrors:  []error{errors.New("provider transport interrupted")},
	}
	state := &taskReconciliationState{}
	service := NewTaskExecutionService(state, provider, "worker")
	service.pollInterval = time.Millisecond
	authorization := modulehost.TaskAuthorization{
		Principal: modulehost.Principal{Known: true, UserID: "user", WorkspaceID: "workspace"},
		Task:      agentsdk.AgentTaskDefinition{Key: "review", Version: "1", OutputSchema: map[string]any{"type": "object"}},
	}
	if err := service.BindHost(&taskToolHostStub{authorization: &authorization}); err != nil {
		t.Fatal(err)
	}
	run := agentmodel.AgentTaskRun{
		ID: "task-reconcile", WorkspaceID: "workspace", TaskKey: "review", TaskVersion: "1", IdempotencyKey: "task-reconcile",
		Status: agentmodel.AgentTaskRunRunning, Attempt: 1, MaxAttempts: 1,
		Lease:    agentmodel.AgentTaskLease{Owner: "worker", FencingToken: 3, ExpiresAt: time.Now().Add(time.Minute)},
		Attempts: []agentmodel.AgentTaskAttempt{{Number: 1}},
	}
	err := service.executeClaim(t.Context(), agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease})
	if err == nil || provider.starts != 1 || provider.polls != 1 {
		t.Fatalf("provider starts=%d polls=%d err=%v", provider.starts, provider.polls, err)
	}
	wantAttemptKey := taskProviderAttemptKey(run)
	if len(provider.startKeys) != 1 || provider.startKeys[0] != wantAttemptKey || len(provider.pollKeys) != 1 || provider.pollKeys[0] != wantAttemptKey {
		t.Fatalf("provider attempt identity start=%v poll=%v want=%q", provider.startKeys, provider.pollKeys, wantAttemptKey)
	}
	if state.failed.Status != agentmodel.AgentTaskRunDeadLetter || state.failed.LastErrorCode != "agent.task.provider_outcome_uncertain" || !state.failed.Reconciliation.Required || state.failed.Reconciliation.ExternalRunID != "provider-run-1" || state.failed.Reconciliation.State != "provider_outcome_uncertain" {
		t.Fatalf("uncertain provider state was not preserved for reconciliation: %+v", state.failed)
	}
	if len(state.failed.Attempts) != 1 || state.failed.Attempts[0].ExternalRunID != "provider-run-1" {
		t.Fatalf("attempt lost provider identity: %+v", state.failed.Attempts)
	}
}

func TestTaskWorkerReconcilesByPollingWithoutRestartingProvider(t *testing.T) {
	provider := &taskReconciliationProvider{pollResults: []agentsdk.TaskResult{{
		ExternalRunID: "provider-run-1", Status: agentsdk.ProviderRunCompleted, Outcome: "success",
		Output: map[string]any{"summary": "reconciled"}, Model: "provider-model",
	}}}
	state := &taskReconciliationState{}
	service := NewTaskExecutionService(state, provider, "worker")
	authorization := modulehost.TaskAuthorization{
		Principal: modulehost.Principal{Known: true, UserID: "user", WorkspaceID: "workspace"},
		Task: agentsdk.AgentTaskDefinition{
			Key: "review", Version: "1", OutputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"summary": map[string]any{"type": "string"}}, "required": []string{"summary"},
			},
		},
		Evidence: agentmodel.AgentAuthorizationEvidence{AllowedOutcomes: []string{"success"}},
	}
	if err := service.BindHost(&taskToolHostStub{authorization: &authorization}); err != nil {
		t.Fatal(err)
	}
	run := agentmodel.AgentTaskRun{
		ID: "task-reconcile", WorkspaceID: "workspace", TaskKey: "review", TaskVersion: "1", IdempotencyKey: "task-reconcile",
		Status: agentmodel.AgentTaskRunRunning, Attempt: 2, MaxAttempts: 2,
		Lease:          agentmodel.AgentTaskLease{Owner: "worker", FencingToken: 4, ExpiresAt: time.Now().Add(time.Minute)},
		Attempts:       []agentmodel.AgentTaskAttempt{{Number: 1, ExternalRunID: "provider-run-1"}, {Number: 2}},
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, ExternalRunID: "provider-run-1", State: "poll_required"},
	}
	if err := service.executeClaim(t.Context(), agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease}); err != nil {
		t.Fatal(err)
	}
	if provider.starts != 0 || provider.polls != 1 {
		t.Fatalf("reconciliation starts=%d polls=%d", provider.starts, provider.polls)
	}
	if len(provider.pollKeys) != 1 || provider.pollKeys[0] != taskProviderAttemptKey(run) {
		t.Fatalf("reconciliation key=%v want=%q", provider.pollKeys, taskProviderAttemptKey(run))
	}
	if state.completion.Status != agentmodel.AgentTaskRunSucceeded || state.completion.Output["summary"] != "reconciled" || state.completion.Reconciliation.Required || state.completion.Reconciliation.State != "provider_reconciled" || state.completion.Reconciliation.ExternalRunID != "provider-run-1" {
		t.Fatalf("reconciled completion=%+v", state.completion)
	}
}

func TestTaskWorkerKeepsModelUsageWhenGenerationOrOutputValidationFails(t *testing.T) {
	for _, schemaFailure := range []bool{false, true} {
		state := &taskFailureUsageState{}
		result := agentsdk.TaskResult{Status: agentsdk.ProviderRunFailed, ErrorCode: "agent.task.model_output_invalid", Model: "format-test", Usage: map[string]any{"prompt_tokens": 60, "completion_tokens": 6, "task_format_recovery_attempts": 1}}
		providerErr := errors.New("invalid final JSON")
		if schemaFailure {
			result.Status, result.Outcome, result.ErrorCode = agentsdk.ProviderRunCompleted, "success", ""
			result.Output, providerErr = map[string]any{"summary": 42}, nil
		}
		service := NewTaskExecutionService(state, taskFailureUsageProvider{result: result, err: providerErr}, "worker")
		authorization := modulehost.TaskAuthorization{Principal: modulehost.Principal{Known: true, UserID: "user", WorkspaceID: "workspace"}, Task: agentsdk.AgentTaskDefinition{Key: "summarize", Version: "1", OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"summary": map[string]any{"type": "string"}}, "required": []string{"summary"}}}, Evidence: agentmodel.AgentAuthorizationEvidence{AllowedOutcomes: []string{"success"}}}
		if err := service.BindHost(&taskToolHostStub{authorization: &authorization}); err != nil {
			t.Fatal(err)
		}
		run := agentmodel.AgentTaskRun{ID: "task", WorkspaceID: "workspace", TaskKey: "summarize", TaskVersion: "1", Status: agentmodel.AgentTaskRunRunning, Attempt: 1, MaxAttempts: 1, Lease: agentmodel.AgentTaskLease{Owner: "worker", FencingToken: 3}}
		err := service.executeClaim(t.Context(), agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease})
		if err == nil || state.failed.ID != run.ID || state.failed.Evidence.Model != "format-test" || state.failed.Evidence.Usage["prompt_tokens"] != 60 || state.failed.Evidence.Usage["task_format_recovery_attempts"] != 1 {
			t.Fatalf("failure lost billed model steps: state=%+v err=%v", state, err)
		}
		if schemaFailure && state.code != "agent.task.output_invalid" {
			t.Fatal("format recovery bypassed output schema validation")
		}
		if !schemaFailure && state.code != result.ErrorCode {
			t.Fatal("model failure code changed")
		}
		if state.failed.Output != nil || state.failed.RawEvidenceRef != "" {
			t.Fatal("invalid output was accepted as durable business evidence")
		}
	}
}

func TestTaskWorkerPersistsProviderApprovalWaitWithExecutionEvidence(t *testing.T) {
	state := &taskWaitingApprovalState{}
	result := agentsdk.TaskResult{
		ExternalRunID: "model-task-vendor", Status: agentsdk.ProviderRunWaitingApproval,
		ApprovalProposalID: "proposal-vendor-318", Model: "task-model",
		Usage: map[string]any{"prompt_tokens": 20, "completion_tokens": 4},
	}
	service := NewTaskExecutionService(state, taskFailureUsageProvider{result: result}, "worker")
	authorization := modulehost.TaskAuthorization{
		Principal: modulehost.Principal{Known: true, UserID: "user", WorkspaceID: "workspace"},
		Task:      agentsdk.AgentTaskDefinition{Key: "vendor.review", Version: "v01", AgentKey: "enterprise-evaluator", OutputSchema: map[string]any{"type": "object"}},
		Evidence:  agentmodel.AgentAuthorizationEvidence{AuthorizationRevision: "auth-v2", AllowedOutcomes: []string{"success"}},
	}
	if err := service.BindHost(&taskToolHostStub{authorization: &authorization}); err != nil {
		t.Fatal(err)
	}
	run := agentmodel.AgentTaskRun{
		ID: "task-vendor", WorkspaceID: "workspace", TaskKey: "vendor.review", TaskVersion: "v01",
		Status: agentmodel.AgentTaskRunRunning, Attempt: 1, MaxAttempts: 1,
		Lease:    agentmodel.AgentTaskLease{Owner: "worker", FencingToken: 7},
		Attempts: []agentmodel.AgentTaskAttempt{{Number: 1}},
	}
	if err := service.executeClaim(t.Context(), agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease}); err != nil {
		t.Fatal(err)
	}
	if state.completed || state.failed || state.proposal != "proposal-vendor-318" || state.waited.Status != agentmodel.AgentTaskRunWaitingApproval {
		t.Fatalf("approval wait transition=%+v", state)
	}
	if state.waited.Evidence.Model != "task-model" || state.waited.Evidence.Usage["prompt_tokens"] != 20 || state.waited.Evidence.TaskVersion != "v01" || state.waited.Evidence.AgentKey != "enterprise-evaluator" || len(state.waited.Evidence.Authorization) != 1 {
		t.Fatalf("approval wait lost execution evidence: %+v", state.waited.Evidence)
	}
	if state.waited.Attempts[0].ExternalRunID != "model-task-vendor" || state.waited.Attempts[0].FinishedAt != nil {
		t.Fatalf("approval wait attempt=%+v", state.waited.Attempts[0])
	}
}
