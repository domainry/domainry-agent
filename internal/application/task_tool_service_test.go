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
)

func TestTaskToolIdempotencySeparatesProviderAttemptsFromBusinessOperations(t *testing.T) {
	first := agentsdk.TaskRequest{
		TenantID: "tenant-1", TaskRunID: "task-1",
		IdempotencyKey: "vendor-review-VND-318", ProviderAttemptIdempotencyKey: "provider-attempt-1",
	}
	second := first
	second.ProviderAttemptIdempotencyKey = "provider-attempt-2"
	input := map[string]any{"object_key": "vendor_onboarding", "record_id": "vendor-318", "data": map[string]any{"status": "waiting_approval"}}
	firstKey, err := DeriveTaskToolIdempotencyKey(first, agentsdk.AgentToolInvokeAction, input)
	if err != nil {
		t.Fatal(err)
	}
	secondKey, err := DeriveTaskToolIdempotencyKey(second, agentsdk.AgentToolInvokeAction, input)
	if err != nil {
		t.Fatal(err)
	}
	if firstKey != secondKey {
		t.Fatalf("provider retry changed business operation identity: first=%q second=%q", firstKey, secondKey)
	}
	changedKey, err := DeriveTaskToolIdempotencyKey(second, agentsdk.AgentToolInvokeAction, map[string]any{"object_key": "vendor_onboarding", "record_id": "vendor-319"})
	if err != nil {
		t.Fatal(err)
	}
	if changedKey == firstKey {
		t.Fatal("different business inputs reused one operation identity")
	}
}

type taskToolStateStub struct {
	agentpersistence.AgentTaskStateService
	run        agentmodel.AgentTaskRun
	marked     bool
	markCalls  int
	markErr    error
	waited     bool
	proposalID string
	getCalls   int
}

func (s *taskToolStateStub) Get(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error) {
	s.getCalls++
	return s.run, true, nil
}

func (s *taskToolStateStub) MarkWorkflowCompletionDelivered(context.Context, string, string) (agentmodel.AgentTaskRun, error) {
	s.marked = true
	s.markCalls++
	return s.run, s.markErr
}

func (s *taskToolStateStub) claimWorkflowCompletionDelivery(_ context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, bool, error) {
	run.Reconciliation.Required = true
	run.Reconciliation.State = "workflow_callback_delivering"
	s.run = run
	return run, true, nil
}

func (s *taskToolStateStub) releaseWorkflowCompletionDelivery(_ context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error) {
	run.Reconciliation.Required = true
	run.Reconciliation.State = "workflow_callback_pending"
	s.run = run
	return run, nil
}

func (s *taskToolStateStub) markWorkflowCompletionDelivered(_ context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error) {
	s.marked = true
	s.markCalls++
	run.Reconciliation.Required = false
	run.Reconciliation.State = "workflow_callback_delivered"
	s.run = run
	return run, s.markErr
}

func (s *taskToolStateStub) WaitForApproval(_ context.Context, run agentmodel.AgentTaskRun, owner string, token int64, proposalID string, evidence agentmodel.AgentTaskExecutionEvidence) (agentmodel.AgentTaskRun, error) {
	if !run.Lease.Matches(owner, token) {
		return agentmodel.AgentTaskRun{}, errors.New("approval wait changed the task fence")
	}
	s.waited, s.proposalID = true, proposalID
	run.Status, run.Evidence = agentmodel.AgentTaskRunWaitingApproval, evidence
	return run, nil
}

type taskProposalDialogState struct {
	agentsdk.AgentDialogStateService
	stored agentsdk.AgentProposal
}

func (s *taskProposalDialogState) StoreProposal(_ context.Context, proposal agentsdk.AgentProposal) (agentsdk.AgentProposal, error) {
	proposal.CreatedAt, proposal.UpdatedAt = 1, 1
	s.stored = proposal
	return proposal, nil
}

type taskToolLedgerStub struct {
	start            agentpersistence.AgentToolCallStart
	finish           agentpersistence.AgentToolCallFinish
	finishContextErr error
}

func (s *taskToolLedgerStub) BeginAgentToolCall(_ context.Context, start agentpersistence.AgentToolCallStart) (string, int, error) {
	s.start = start
	return "agent_tool_task-1_1", 1, nil
}

func (s *taskToolLedgerStub) FinishAgentToolCall(ctx context.Context, finish agentpersistence.AgentToolCallFinish) error {
	s.finish = finish
	s.finishContextErr = ctx.Err()
	return nil
}

type taskToolHostStub struct {
	request                     modulehost.TaskToolRequest
	result                      modulehost.TaskToolResult
	err                         error
	completion                  modulehost.WorkflowTaskCompletion
	completionErr               error
	authorization               *modulehost.TaskAuthorization
	authorizationErr            error
	invoke                      func(context.Context, modulehost.TaskToolRequest) (modulehost.TaskToolResult, error)
	authorizationCalls, invokes int
}

func (h *taskToolHostStub) AuthorizeTask(_ context.Context, in modulehost.TaskAuthorizationRequest) (modulehost.TaskAuthorization, error) {
	h.authorizationCalls++
	if h.authorizationErr != nil {
		return modulehost.TaskAuthorization{}, h.authorizationErr
	}
	if h.authorization != nil {
		return *h.authorization, nil
	}
	return modulehost.TaskAuthorization{Principal: modulehost.Principal{Known: true, UserID: "user", TenantID: in.TenantID}, Identity: in.Identity, Task: agentsdk.AgentTaskDefinition{Key: in.TaskKey, Version: in.TaskVersion}, AllowedTools: []string{agentsdk.AgentToolQueryRecords}, Evidence: agentmodel.AgentAuthorizationEvidence{AuthorizationRevision: "fresh-auth", AllowedTools: []string{agentsdk.AgentToolQueryRecords}}}, nil
}
func (taskToolHostStub) IssueTaskCredential(context.Context, modulehost.TaskCredentialRequest) (string, error) {
	return "", nil
}
func (s *taskToolHostStub) InvokeTaskTool(ctx context.Context, request modulehost.TaskToolRequest) (modulehost.TaskToolResult, error) {
	s.request = request
	s.invokes++
	if s.invoke != nil {
		return s.invoke(ctx, request)
	}
	return s.result, s.err
}
func (s *taskToolHostStub) CompleteWorkflowTask(_ context.Context, completion modulehost.WorkflowTaskCompletion) error {
	s.completion = completion
	return s.completionErr
}

func TestTaskToolServiceOwnsFencedLedgerAndBudget(t *testing.T) {
	previous := agentmodel.AgentAuthorizationEvidence{AuthorizationRevision: "auth-1", AllowedTools: []string{agentsdk.AgentToolQueryRecords}}
	current := agentmodel.AgentAuthorizationEvidence{AuthorizationRevision: "auth-2", AllowedTools: []string{agentsdk.AgentToolQueryRecords}}
	state := &taskToolStateStub{run: agentmodel.AgentTaskRun{
		ID: "task-1", TenantID: "tenant-1", ProcessID: "process-1", TaskKey: "review", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunRunning, MaxToolCalls: 7, MaxCostUnits: 9,
		Lease: agentmodel.AgentTaskLease{Owner: "worker-1", FencingToken: 3}, Evidence: agentmodel.AgentTaskExecutionEvidence{Authorization: []agentmodel.AgentAuthorizationEvidence{previous}},
	}}
	ledger := &taskToolLedgerStub{}
	host := &taskToolHostStub{result: modulehost.TaskToolResult{Status: "executed", Tool: agentsdk.AgentToolQueryRecords, Output: map[string]any{"count": 1}, Authorization: current}}
	service := NewTaskToolService(state, ledger, host)
	result, err := service.Invoke(t.Context(), TaskToolInvocation{Credential: "credential", TenantID: "tenant-1", TaskRunID: "task-1", Tool: agentsdk.AgentToolQueryRecords, Input: map[string]any{"object_key": "customer"}})
	if err != nil {
		t.Fatal(err)
	}
	if result.CallRef != "agent_tool_task-1_1" || host.request.Owner != "worker-1" || host.request.FencingToken != 3 {
		t.Fatalf("result=%#v host request=%#v", result, host.request)
	}
	if ledger.start.MaxToolCalls != 7 || ledger.start.MaxCostUnits != 9 || ledger.start.CostUnits != 2 || ledger.start.Authorization.AuthorizationRevision != "fresh-auth" || ledger.start.InputHash == "" {
		t.Fatalf("ledger start=%#v", ledger.start)
	}
	if ledger.finish.CallRef != result.CallRef || ledger.finish.Status != "executed" || ledger.finish.Authorization.AuthorizationRevision != "auth-2" || ledger.finish.Evidence["output_hash"] == "" {
		t.Fatalf("ledger finish=%#v", ledger.finish)
	}
}

func TestTaskToolServiceCanDeferApprovalTransitionToExecutionOwner(t *testing.T) {
	for _, test := range []struct {
		name            string
		deferTransition bool
		wantWait        bool
	}{
		{name: "local task runner defers", deferTransition: true, wantWait: false},
		{name: "external tool request transitions", deferTransition: false, wantWait: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := &taskToolStateStub{run: agentmodel.AgentTaskRun{
				ID: "task-approval", TenantID: "tenant-1", TaskKey: "vendor.review", TaskVersion: "v01",
				Status: agentmodel.AgentTaskRunRunning, Lease: agentmodel.AgentTaskLease{Owner: "worker-1", FencingToken: 3, ExpiresAt: time.Now().Add(time.Minute)},
			}}
			current := agentmodel.AgentAuthorizationEvidence{AuthorizationRevision: "auth-2", AllowedTools: []string{agentsdk.AgentToolInvokeAction}}
			host := &taskToolHostStub{
				authorization: &modulehost.TaskAuthorization{
					Principal: modulehost.Principal{Known: true, UserID: "reviewer", RoleKey: "risk", TenantID: "tenant-1"},
					Task:      agentsdk.AgentTaskDefinition{Key: "vendor.review", Version: "v01"}, AllowedTools: []string{agentsdk.AgentToolInvokeAction}, Evidence: current,
				},
				result: modulehost.TaskToolResult{Status: "proposal_required", Tool: agentsdk.AgentToolInvokeAction, Proposal: map[string]any{
					"title": "Review vendor", "reference": "VND-318",
					"proposed": map[string]any{"action_binding": map[string]any{"object_key": "vendor_onboarding", "record_id": "vendor-318", "action_key": "vendor_onboarding.submit_review", "data": map[string]any{"status": "waiting_approval"}}},
					"metadata": map[string]any{"idempotency_key": "vendor-review:call-proposal", "task_run_id": "task-approval"},
				}, Authorization: current},
			}
			dialogs := &taskProposalDialogState{}
			proposals := NewProposalService(dialogs, nil, nil, nil)
			service := NewTaskToolService(state, &taskToolLedgerStub{}, host, proposals)
			request := TaskToolInvocation{TenantID: "tenant-1", TaskRunID: "task-approval", Tool: agentsdk.AgentToolInvokeAction, IdempotencyKey: "vendor-review:call-proposal", Input: map[string]any{"object_key": "vendor_onboarding"}}
			var result TaskToolResult
			var err error
			if test.deferTransition {
				result, err = service.InvokeForTaskRunner(t.Context(), request)
			} else {
				result, err = service.Invoke(t.Context(), request)
			}
			proposal, ok := result.Proposal.(agentsdk.AgentProposal)
			if err != nil || !ok || proposal.ProposalID == "" || proposal.Status != "draft" || dialogs.stored.ProposalID != proposal.ProposalID {
				t.Fatalf("proposal result=%+v stored=%+v err=%v", result, dialogs.stored, err)
			}
			if state.waited != test.wantWait || state.proposalID != map[bool]string{true: proposal.ProposalID, false: ""}[test.wantWait] {
				t.Fatalf("approval transition waited=%t proposal=%q want_wait=%t", state.waited, state.proposalID, test.wantWait)
			}
		})
	}
}

func TestTaskToolServiceRequiresAgentOwnedLedger(t *testing.T) {
	service := NewTaskToolService(&taskToolStateStub{}, nil, &taskToolHostStub{})
	if _, err := service.Invoke(t.Context(), TaskToolInvocation{}); errorCode(err, "") != "agent.tool.gateway_unavailable" {
		t.Fatalf("error=%v", err)
	}
}

func TestTaskToolServicePersistsFailedReceiptAfterInvocationContextCancellation(t *testing.T) {
	state := &taskToolStateStub{run: agentmodel.AgentTaskRun{
		ID: "task-1", TenantID: "tenant-1", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunRunning,
		Lease: agentmodel.AgentTaskLease{Owner: "worker-1", FencingToken: 3},
	}}
	ledger := &taskToolLedgerStub{}
	ctx, cancel := context.WithCancel(t.Context())
	host := &taskToolHostStub{invoke: func(context.Context, modulehost.TaskToolRequest) (modulehost.TaskToolResult, error) {
		cancel()
		return modulehost.TaskToolResult{}, context.Canceled
	}}
	_, err := NewTaskToolService(state, ledger, host).Invoke(ctx, TaskToolInvocation{
		TenantID: "tenant-1", TaskRunID: "task-1", Tool: agentsdk.AgentToolQueryRecords,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error=%v", err)
	}
	if ledger.finish.CallRef == "" || ledger.finish.Status != "failed" || ledger.finishContextErr != nil {
		t.Fatalf("terminal receipt=%#v context_error=%v", ledger.finish, ledger.finishContextErr)
	}
}

func TestProviderRetryableUsesExplicitProviderReceipt(t *testing.T) {
	projector := newTaskResultProjector()
	if !projector.ProviderRetryable(agentsdk.TaskResult{Retryable: true}) {
		t.Fatal("explicit retryable provider receipt was treated as terminal")
	}
	if projector.ProviderRetryable(agentsdk.TaskResult{}) {
		t.Fatal("ambiguous deadline bypassed Effect reconciliation")
	}
}

func TestTaskExecutionNotifiesWorkflowAfterAgentTerminalState(t *testing.T) {
	state := &taskToolStateStub{}
	host := &taskToolHostStub{}
	service := NewTaskExecutionService(state, nil, "worker-1")
	if err := service.BindHost(host); err != nil {
		t.Fatal(err)
	}
	run := agentmodel.AgentTaskRun{
		ID: "task-1", TenantID: "tenant-1", ProcessID: "process-1", NodeInstanceID: "node-1",
		TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunSucceeded, Outcome: "success",
		Identity:       agentsdk.ExecutionIdentity{Execution: agentsdk.PrincipalReference{UserID: "agent-user", RoleKey: "agent-role"}},
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending"},
	}
	state.run = run
	// The worker's local run predates fenced tool writes; the persisted run is
	// the completion ledger. Database SaveRunning merges those writes at commit.
	state.run.Evidence = agentmodel.AgentTaskExecutionEvidence{Model: "actual-model", ToolInvocationRefs: []string{"tool-1"}, ToolInvocations: []agentmodel.AgentTaskToolInvocationEvidence{{Ref: "tool-1", Tool: agentsdk.AgentToolKnowledgeSearch, Status: "executed", InputHash: "input", OutputHash: "output", Knowledge: taskKnowledgeFixture()}}}
	state.run.ToolCallCount = 1
	run.ToolCallCount = 1
	if err := service.runSource.outcomes.NotifyWorkflow(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if host.completion.TaskRunID != "task-1" || host.completion.ProcessID != "process-1" || host.completion.NodeInstanceID != "node-1" {
		t.Fatalf("completion=%#v", host.completion)
	}
	if !state.marked {
		t.Fatal("Agent callback delivery was not recorded after Runtime acknowledgement")
	}
	if state.markCalls != 1 {
		t.Fatalf("workflow delivery was recorded %d times", state.markCalls)
	}
	if state.getCalls != 1 {
		t.Fatalf("tool-bearing workflow delivery read state %d times", state.getCalls)
	}
	if len(host.completion.Evidence.ToolInvocations) != 1 || host.completion.Evidence.ToolInvocations[0].OutputHash != "output" || host.completion.Evidence.Model != "actual-model" || host.completion.Evidence.ToolInvocations[0].Knowledge == nil || host.completion.Evidence.ToolInvocations[0].Knowledge.Citations[0].DocumentID != "doc-a" {
		t.Fatal("callback lost committed ledger", host.completion.Evidence)
	}
}

type taskWorkflowCommittedStateStub struct {
	taskToolStateStub
	committed agentmodel.AgentTaskRun
}

func (s *taskWorkflowCommittedStateStub) markWorkflowCompletionDelivered(_ context.Context, run agentmodel.AgentTaskRun) (agentmodel.AgentTaskRun, error) {
	s.marked = true
	s.markCalls++
	s.committed = run
	return run, s.markErr
}

func TestTaskWorkflowNotifierUsesCommittedNoToolProjectionWithoutReload(t *testing.T) {
	run := agentmodel.AgentTaskRun{
		ID: "task-no-tool", TenantID: "tenant-1", ProcessID: "process-1", NodeInstanceID: "node-1",
		TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunSucceeded,
		Reconciliation: agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending"},
	}
	state := &taskWorkflowCommittedStateStub{taskToolStateStub: taskToolStateStub{run: run}}
	host := &taskToolHostStub{}
	service := NewTaskExecutionService(state, nil, "worker-1")
	if err := service.BindHost(host); err != nil {
		t.Fatal(err)
	}
	if err := service.runSource.outcomes.NotifyWorkflow(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if state.getCalls != 0 || state.markCalls != 1 || state.committed.ID != run.ID || host.completion.TaskRunID != run.ID {
		t.Fatalf("get_calls=%d mark_calls=%d committed=%+v completion=%+v", state.getCalls, state.markCalls, state.committed, host.completion)
	}
}

func TestTaskWorkflowNotifierPreservesAcknowledgementFailure(t *testing.T) {
	cause := errors.New("delivery ledger unavailable")
	run := agentmodel.AgentTaskRun{
		ID: "task-ack-failure", TenantID: "tenant-1", ProcessID: "process-1", NodeInstanceID: "node-1",
		TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunSucceeded,
	}
	state := &taskToolStateStub{run: run, markErr: cause}
	host := &taskToolHostStub{}
	service := NewTaskExecutionService(state, nil, "worker-1")
	if err := service.BindHost(host); err != nil {
		t.Fatal(err)
	}
	err := service.runSource.outcomes.NotifyWorkflow(t.Context(), run)
	if !errors.Is(err, cause) || state.markCalls != 1 || host.completion.TaskRunID != run.ID {
		t.Fatalf("error=%v mark_calls=%d completion=%+v", err, state.markCalls, host.completion)
	}
}

type taskCallbackReadState struct {
	taskToolStateStub
	err   error
	found bool
}

func (s *taskCallbackReadState) Get(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error) {
	return s.run, s.found, s.err
}

func TestTaskWorkflowCallbackDoesNotAcknowledgeMissingOrForeignCommittedState(t *testing.T) {
	for _, mode := range []string{"missing", "read error", "running", "foreign tenant", "foreign process", "foreign node", "foreign task"} {
		t.Run(mode, func(t *testing.T) {
			run := agentmodel.AgentTaskRun{ID: "run", TenantID: "tenant", ProcessID: "process", NodeInstanceID: "node", TaskKey: "task", TaskVersion: "1", Status: agentmodel.AgentTaskRunFailed, ToolCallCount: 1}
			s := &taskCallbackReadState{taskToolStateStub: taskToolStateStub{run: run}, found: true}
			switch mode {
			case "missing":
				s.found = false
			case "read error":
				s.err = errors.New("storage unavailable")
			case "running":
				s.run.Status = agentmodel.AgentTaskRunRunning
			case "foreign tenant":
				s.run.TenantID = "other"
			case "foreign process":
				s.run.ProcessID = "other"
			case "foreign node":
				s.run.NodeInstanceID = "other"
			case "foreign task":
				s.run.TaskKey = "other"
			}
			h := &taskToolHostStub{}
			service := NewTaskExecutionService(s, nil, "worker")
			if err := service.BindHost(h); err != nil {
				t.Fatal(err)
			}
			if err := service.runSource.outcomes.NotifyWorkflow(t.Context(), run); err == nil || s.marked || h.completion.TaskRunID != "" {
				t.Fatal("invalid ledger delivered or acknowledged", err)
			}
		})
	}
}

func TestTaskToolChecksLiveScopeBeforeReservingOrInvoking(t *testing.T) {
	for _, mode := range []string{"revoked", "wrong tenant", "wrong version", "unknown principal", "cancel requested", "cancelled context"} {
		t.Run(mode, func(t *testing.T) {
			current := modulehost.TaskAuthorization{Principal: modulehost.Principal{Known: true, UserID: "user", TenantID: "tenant"}, Task: agentsdk.AgentTaskDefinition{Key: "review", Version: "1"}, AllowedTools: []string{agentsdk.AgentToolQueryRecords}}
			state := &taskToolStateStub{run: agentmodel.AgentTaskRun{ID: "run", TenantID: "tenant", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunRunning, Lease: agentmodel.AgentTaskLease{Owner: "worker", FencingToken: 1}, Evidence: agentmodel.AgentTaskExecutionEvidence{Authorization: []agentmodel.AgentAuthorizationEvidence{{AllowedTools: []string{agentsdk.AgentToolQueryRecords}}}}}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch mode {
			case "revoked":
				current.AllowedTools = nil
			case "wrong tenant":
				current.Principal.TenantID = "other"
			case "wrong version":
				current.Task.Version = "2"
			case "unknown principal":
				current.Principal.Known = false
			case "cancel requested":
				now := time.Now()
				state.run.CancelRequestedAt = &now
			case "cancelled context":
				cancel()
			}
			host := &taskToolHostStub{authorization: &current}
			ledger := &taskToolLedgerStub{}
			_, err := NewTaskToolService(state, ledger, host).Invoke(ctx, TaskToolInvocation{TenantID: "tenant", TaskRunID: "run", Tool: agentsdk.AgentToolQueryRecords})
			if err == nil || ledger.start.TaskRunID != "" || host.invokes != 0 {
				t.Fatalf("invalid scope reached budget/effect: err=%v invokes=%d", err, host.invokes)
			}
		})
	}
}
