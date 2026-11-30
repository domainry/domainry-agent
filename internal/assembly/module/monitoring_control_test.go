package moduleassembly

import (
	"context"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodulehost "github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	identitysdk "github.com/domainry/domainry-identity-sdk"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
)

type monitoringControlTaskState struct {
	agentpersistence.AgentTaskStateService
	calls          int
	workspaceID    string
	runID          string
	kind           string
	idempotencyKey string
	reason         string
	actor          agentpersistence.AgentTaskActor
}

func (state *monitoringControlTaskState) Operate(_ context.Context, workspaceID, runID, kind, idempotencyKey, reason string, actor agentpersistence.AgentTaskActor, _ agentpersistence.AgentTaskAuditAppender) (agentmodel.AgentTaskRun, bool, error) {
	state.calls++
	state.workspaceID, state.runID, state.kind, state.idempotencyKey, state.reason, state.actor = workspaceID, runID, kind, idempotencyKey, reason, actor
	return agentmodel.AgentTaskRun{ID: runID, WorkspaceID: workspaceID, Status: agentmodel.AgentTaskRunRetryScheduled, Revision: 4, UpdatedAt: time.Now().UTC()}, state.calls > 1, nil
}

type monitoringControlAudit struct{ agentmodulehost.AuditHost }

func (monitoringControlAudit) AppendAgentAudit(context.Context, agentmodulehost.AuditRequest) error {
	return nil
}

func TestMonitoringControlUsesAuthenticatedAgentApplicationService(t *testing.T) {
	state := &monitoringControlTaskState{}
	binding := &binding{monitoringControls: agentapplication.NewTaskOperationsService(state, monitoringControlAudit{}, nil)}
	identity := identitysdk.RequestIdentity{Principal: identitysdk.Principal{Known: true, WorkspaceID: "workspace", UserID: "operator", RoleKey: "operator", AuthorizationRevision: "revision-1"}}
	ctx := identitysdk.WithRequestIdentity(t.Context(), identity)
	request := monitoringcontract.ControlRequest{
		ContractVersion: monitoringcontract.ControlContractVersion, Owner: "agent", Control: "agent.retry",
		ResourceType: "agent_task", ResourceID: "task-1", Reason: "Recover failed task",
	}
	principal := monitoringcontract.ControlPrincipal{WorkspaceID: "workspace", SubjectID: "operator", RoleKey: "operator", AuthorizationRevision: "revision-1", RequestID: "request-1"}
	receipt, err := binding.ExecuteControl(ctx, request, principal, "control-1")
	if err != nil {
		t.Fatal(err)
	}
	if state.calls != 1 || state.workspaceID != "workspace" || state.runID != "task-1" || state.kind != "retry" || state.idempotencyKey != "control-1" || state.reason != "Recover failed task" || !state.actor.Known || state.actor.UserID != "operator" {
		t.Fatalf("state=%+v", state)
	}
	if receipt.ResourceState != string(agentmodel.AgentTaskRunRetryScheduled) || receipt.Revision == nil || *receipt.Revision != 4 || receipt.Replayed || receipt.ValidateExecutionFor(request) != nil {
		t.Fatalf("receipt=%+v", receipt)
	}
	replayed, err := binding.ExecuteControl(ctx, request, principal, "control-1")
	if err != nil || !replayed.Replayed || state.calls != 2 {
		t.Fatalf("replayed=%+v calls=%d err=%v", replayed, state.calls, err)
	}
	denied := principal
	denied.SubjectID = "other"
	if _, err := binding.ExecuteControl(ctx, request, denied, "control-2"); monitoringcontract.ControlErrorCodeOf(err) != monitoringcontract.ControlErrorDenied || state.calls != 2 {
		t.Fatalf("denied err=%v calls=%d", err, state.calls)
	}
}

func TestMonitoringRecoveryPermissionIsPublishedBeforeApplicationHostBinding(t *testing.T) {
	definitions, err := (&binding{}).AuthorizationActions()
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, definition := range definitions {
		found[definition.Key] = true
	}
	if !found[agentsdk.ActionAgentTaskRunsStart] || !found[agentsdk.ActionAgentTasksRetry] {
		t.Fatalf("pre-bind actions=%v", found)
	}
	if found[agentsdk.ActionAgentTasksResolve] || found[agentsdk.ActionAgentTasksReconcile] {
		t.Fatalf("unmounted sibling task actions leaked before Host binding: %v", found)
	}
}

var _ agentsdk.Binding = (*binding)(nil)
