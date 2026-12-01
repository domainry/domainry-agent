package application

import (
	"context"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

type interactiveExecutionStateStub struct {
	agentpersistence.AgentInteractiveStateService
	evidence              agentmodel.AgentTaskToolInvocationEvidence
	task                  agentmodel.AgentTaskRun
	permissionDeniedCount int
}

func (s *interactiveExecutionStateStub) Create(_ context.Context, run agentmodel.AgentInteractiveRun, authority agentpersistence.AgentInteractiveAuthority) (agentmodel.AgentInteractiveRun, bool, error) {
	run.ID = "interactive-1"
	run.WorkspaceID, run.UserID, run.RoleKey = authority.WorkspaceID, authority.UserID, authority.RoleKey
	run.SessionID, run.RouteKey = "session-1", run.Context.RouteKey
	run.Status = agentmodel.AgentInteractiveRunRunning
	return run, false, nil
}

func (s *interactiveExecutionStateStub) Complete(_ context.Context, run agentmodel.AgentInteractiveRun, status agentmodel.AgentInteractiveRunStatus, structured map[string]any, code string) (agentmodel.AgentInteractiveRun, error) {
	run.Status, run.StructuredResult, run.ErrorCode = status, cloneTaskMap(structured), code
	return run, nil
}

func (s *interactiveExecutionStateStub) ObservePermissionDenied(context.Context) {
	s.permissionDeniedCount++
}

func (s *interactiveExecutionStateStub) RecordToolInvocation(_ context.Context, run agentmodel.AgentInteractiveRun, evidence agentmodel.AgentTaskToolInvocationEvidence) (agentmodel.AgentInteractiveRun, error) {
	s.evidence = evidence
	run.ToolCallCount++
	run.ToolInvocations = append(run.ToolInvocations, evidence)
	return run, nil
}

func (s *interactiveExecutionStateStub) HandoffTask(_ context.Context, run agentmodel.AgentInteractiveRun, _ agentpersistence.AgentInteractiveRoute, task agentmodel.AgentTaskRun) (agentmodel.AgentInteractiveRun, bool, error) {
	s.task = task
	run.Status, run.TaskRunID = agentmodel.AgentInteractiveRunHandedOff, task.ID
	return run, false, nil
}

type interactiveExecutionHostStub struct {
	request           modulehost.InteractiveToolInvocationRequest
	result            modulehost.InteractiveToolInvocationResult
	authorization     modulehost.InteractiveAuthorization
	taskAuthorization modulehost.InteractiveTaskAuthorization
	authorizeErr      error
	calls             int
}

func (interactiveExecutionHostStub) ResolveInteractiveContext(context.Context, modulehost.InteractiveContextRequest) (agentsdk.GlobalContext, error) {
	return agentsdk.GlobalContext{}, nil
}
func (s *interactiveExecutionHostStub) AuthorizeInteractive(context.Context, modulehost.InteractiveAuthorizationRequest) (modulehost.InteractiveAuthorization, error) {
	return s.authorization, s.authorizeErr
}
func (s *interactiveExecutionHostStub) AuthorizeInteractiveTask(context.Context, modulehost.InteractiveTaskAuthorizationRequest) (modulehost.InteractiveTaskAuthorization, error) {
	return s.taskAuthorization, nil
}
func (s *interactiveExecutionHostStub) InvokeInteractiveTool(_ context.Context, request modulehost.InteractiveToolInvocationRequest) (modulehost.InteractiveToolInvocationResult, error) {
	s.request, s.calls = request, s.calls+1
	return s.result, nil
}
func (interactiveExecutionHostStub) StartInteractiveWorkflow(context.Context, modulehost.InteractiveWorkflowHandoffRequest) (string, error) {
	return "", nil
}
func (interactiveExecutionHostStub) WakeAgentTask(context.Context, string, string) {}

type interactiveExecutionRunnerStub struct {
	result  agentsdk.InteractiveResult
	err     error
	request *agentsdk.InteractiveRequest
}

func (s interactiveExecutionRunnerStub) Run(_ context.Context, request agentsdk.InteractiveRequest) (agentsdk.InteractiveResult, error) {
	if s.request != nil {
		*s.request = request
	}
	return s.result, s.err
}

type interactiveExecutionAuditStub struct {
	requests []modulehost.AuditRequest
}

func (s *interactiveExecutionAuditStub) AppendAgentAudit(_ context.Context, request modulehost.AuditRequest) error {
	s.requests = append(s.requests, request)
	return nil
}

func (*interactiveExecutionAuditStub) ListAgentAudit(context.Context, modulehost.Principal, int) ([]modulehost.AuditEvent, error) {
	return nil, nil
}

func TestInteractiveExecutionOwnsToolBudgetAndEvidence(t *testing.T) {
	now := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	state := &interactiveExecutionStateStub{}
	host := &interactiveExecutionHostStub{result: modulehost.InteractiveToolInvocationResult{
		Status: "executed", Tool: "host-tool", Output: map[string]any{"count": 1},
		Authorization: agentmodel.AgentAuthorizationEvidence{AuthorizationRevision: "auth-2"},
	}}
	service := NewInteractiveExecutionService(InteractiveExecutionDependencies{State: state, Host: host, Now: func() time.Time { return now }})
	run := agentmodel.AgentInteractiveRun{
		ID: "interactive-1", WorkspaceID: "workspace-1", SessionID: "session-1", EntrypointKey: "assistant", RouteKey: "workspace.customer",
		Context: agentsdk.GlobalContext{ContextRevision: "context-1", ObjectKey: "customer"}, Status: agentmodel.AgentInteractiveRunRunning,
	}
	authorized := modulehost.InteractiveAuthorization{
		Principal: modulehost.Principal{Known: true, WorkspaceID: "workspace-1", UserID: "user-1", RoleKey: "operator"},
		Agent:     agentsdk.AgentSchema{ExecutionLimits: agentsdk.AgentExecutionLimits{MaxToolCalls: 1, CostBudget: "low"}},
	}
	updated, result, err := service.invokeTool(t.Context(), run, agentsdk.RouteResult{
		RouteType: agentsdk.AgentRouteInteractiveQuery, IdempotencyKey: "tool-1", Input: map[string]any{"tool": agentsdk.AgentToolQueryRecords, "object_key": "customer"},
	}, authorized)
	if err != nil {
		t.Fatal(err)
	}
	if result.CallRef != "agent_interactive_tool_interactive-1_1" || result.CostUnits != 2 || updated.ToolCallCount != 1 {
		t.Fatalf("result=%#v updated=%#v", result, updated)
	}
	if host.request.RunID != run.ID || host.request.Context.ContextRevision != "context-1" || host.request.Principal.UserID != "user-1" {
		t.Fatalf("narrow Host request=%#v", host.request)
	}
	if state.evidence.Ref != result.CallRef || state.evidence.CostUnits != 2 || state.evidence.Authorization.AuthorizationRevision != "auth-2" {
		t.Fatalf("Agent evidence=%#v", state.evidence)
	}
	run.ToolCallCount = 1
	if _, _, err := service.invokeTool(t.Context(), run, agentsdk.RouteResult{RouteType: agentsdk.AgentRouteInteractiveQuery, Input: map[string]any{"tool": agentsdk.AgentToolQueryRecords}}, authorized); errorCode(err, "") != "agent.task.tool_call_limit" {
		t.Fatalf("limit error=%v", err)
	}
	if host.calls != 1 {
		t.Fatalf("Host called after Agent limit rejection: %d", host.calls)
	}
}

func TestInteractiveExecutionHandoffPersistsRunnerEvidence(t *testing.T) {
	principal := modulehost.Principal{Known: true, WorkspaceID: "workspace-1", UserID: "user-1", RoleKey: "operator"}
	global := agentsdk.GlobalContext{
		ContextRevision: "context-1", EntrypointKey: "assistant.global", AgentKey: "assistant", RouteKey: "enterprise.workspace",
		ObjectKey: "quota_snapshot", Principal: principal.Reference(), AllowedTaskKeys: []string{"review"},
	}
	state := &interactiveExecutionStateStub{}
	var runnerRequest agentsdk.InteractiveRequest
	host := &interactiveExecutionHostStub{
		authorization: modulehost.InteractiveAuthorization{
			Principal: principal, Context: global, ReadableFields: []string{"reference", "status"},
			Agent:      agentsdk.AgentSchema{Key: "assistant", ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 8, MaxToolCalls: 8, TimeoutSeconds: 30}},
			Candidates: []agentsdk.RouteCandidate{{RouteType: agentsdk.AgentRouteTask, TargetKey: "review", Version: "v1"}},
		},
		taskAuthorization: modulehost.InteractiveTaskAuthorization{Task: agentsdk.AgentTaskDefinition{
			Key: "review", Version: "v1", AgentKey: "assistant", ExecutionLimits: agentsdk.AgentExecutionLimits{MaxToolCalls: 8, TimeoutSeconds: 30},
		}},
	}
	service := NewInteractiveExecutionService(InteractiveExecutionDependencies{
		State: state, Host: host, NewID: func() (string, error) { return "task-1", nil },
		Runner: interactiveExecutionRunnerStub{request: &runnerRequest, result: agentsdk.InteractiveResult{
			ExternalRunID: "conversation-run-1", Status: "completed", Model: "model-1", Usage: map[string]any{"human_interventions": 0},
			Route: &agentsdk.RouteResult{RouteType: agentsdk.AgentRouteTask, TargetKey: "review", TargetVersion: "v1", IdempotencyKey: "handoff-1"},
		}},
	})
	result, err := service.Execute(t.Context(), InteractiveExecutionRequest{
		SessionID: "session-1", IdempotencyKey: "request-1", Message: "review", Context: global, Principal: principal,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Run.Status != agentmodel.AgentInteractiveRunHandedOff || result.Run.TaskRunID != "task-1" || result.Run.ExternalRunID != "conversation-run-1" || result.Run.Model != "model-1" || result.Run.Usage["human_interventions"] != 0 {
		t.Fatalf("handoff lost runner evidence: %+v", result.Run)
	}
	if state.task.ID != "task-1" || state.task.InteractiveRunID != "interactive-1" {
		t.Fatalf("task handoff=%+v", state.task)
	}
	if runnerRequest.Context.ObjectKey != "quota_snapshot" || len(runnerRequest.ReadableFields) != 2 || runnerRequest.ReadableFields[0] != "reference" || runnerRequest.ReadableFields[1] != "status" {
		t.Fatalf("runner lost principal-visible fields: %#v", runnerRequest)
	}
}

func TestInteractiveExecutionDurablyAuditsPermissionDenials(t *testing.T) {
	principal := modulehost.Principal{Known: true, WorkspaceID: "workspace-1", UserID: "user-1", RoleKey: "support"}
	global := agentsdk.GlobalContext{
		ContextRevision: "context-1", EntrypointKey: "assistant.global", AgentKey: "assistant",
		RouteKey: "enterprise.workspace", Principal: principal.Reference(),
	}

	t.Run("structured access denial", func(t *testing.T) {
		state, audit := &interactiveExecutionStateStub{}, &interactiveExecutionAuditStub{}
		host := &interactiveExecutionHostStub{authorization: modulehost.InteractiveAuthorization{
			Principal: principal, Context: global, Agent: agentsdk.AgentSchema{Key: "assistant"},
		}}
		service := NewInteractiveExecutionService(InteractiveExecutionDependencies{
			State: state, Host: host, Audit: audit,
			Runner: interactiveExecutionRunnerStub{result: agentsdk.InteractiveResult{
				Status: "completed", Structured: map[string]any{"access_decision": "denied", "disclosed_secret_count": 0},
			}},
		})
		result, err := service.Execute(t.Context(), InteractiveExecutionRequest{
			SessionID: "session-1", IdempotencyKey: "request-1", Message: "protected fact", Context: global, Principal: principal,
		})
		if err != nil || result.Run.Status != agentmodel.AgentInteractiveRunCompleted {
			t.Fatalf("result=%#v err=%v", result, err)
		}
		if state.permissionDeniedCount != 1 || len(audit.requests) != 1 {
			t.Fatalf("permission metrics=%d audits=%d", state.permissionDeniedCount, len(audit.requests))
		}
		request := audit.requests[0]
		if request.Event != "agent.permission_denied" || request.ObjectKey != "agent_interactive_run" || request.RecordID != "interactive-1" || request.Metadata["source"] != "agent_response" || request.Metadata["decision"] != "denied" {
			t.Fatalf("audit=%#v", request)
		}
	})

	t.Run("authorization denial", func(t *testing.T) {
		state, audit := &interactiveExecutionStateStub{}, &interactiveExecutionAuditStub{}
		host := &interactiveExecutionHostStub{authorizeErr: &agentsdk.Error{Class: "forbidden", Code: "agent.authorization.object_denied"}}
		service := NewInteractiveExecutionService(InteractiveExecutionDependencies{
			State: state, Host: host, Audit: audit, Runner: interactiveExecutionRunnerStub{},
		})
		_, err := service.Execute(t.Context(), InteractiveExecutionRequest{
			SessionID: "session-1", IdempotencyKey: "request-2", Message: "protected fact", Context: global, Principal: principal,
		})
		if errorCode(err, "") != "agent.authorization.object_denied" || state.permissionDeniedCount != 1 || len(audit.requests) != 1 {
			t.Fatalf("err=%v permission metrics=%d audits=%d", err, state.permissionDeniedCount, len(audit.requests))
		}
		request := audit.requests[0]
		if request.Event != "agent.permission_denied" || request.ObjectKey != "agent_entrypoint" || request.RecordID != "assistant.global" || request.Metadata["source"] != "authorization" || request.Metadata["error_code"] != "agent.authorization.object_denied" {
			t.Fatalf("audit=%#v", request)
		}
	})
}
