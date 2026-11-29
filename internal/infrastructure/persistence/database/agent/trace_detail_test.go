package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	monitoringcontract "github.com/domainry/domainry-monitoring-sdk/contract"
)

func TestAgentTraceDetailIsWorkspaceScopedRedactedAndBounded(t *testing.T) {
	store, _ := openAgentStore(t)
	runs := NewAgentTaskRunStore(store)
	now := time.Now().UTC()
	run := agentmodel.AgentTaskRun{
		ID: "trace-task", WorkspaceID: "workspace-a", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending,
		Input:  map[string]any{"question": "inspect", "api_key": "top-secret", "nested": map[string]any{"password": "hidden"}},
		Output: map[string]any{"summary": "token=must-not-leak"}, IdempotencyKey: "trace-task", MaxAttempts: 2,
		CreatedAt: now, UpdatedAt: now,
	}
	if _, _, err := runs.Create(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	resolver := NewConversationStore(store)
	request := monitoringcontract.TraceDetailRequest{
		ContractVersion: monitoringcontract.TraceDetailContractVersion, Owner: "agent", OwnerExecutionID: run.ID,
		ContentReference: monitoringmodel.ContentReference("run", run.ID), SpanKind: "agent", OperationKey: "agent.task.run",
	}
	principal := monitoringcontract.TraceDetailPrincipal{WorkspaceID: run.WorkspaceID, SubjectID: "operator", RequestID: strings.Repeat("a", 32)}
	detail, err := resolver.AgentTraceDetail(t.Context(), request, principal)
	if err != nil || detail.ValidateFor(request) != nil || len(detail.Sections) != 3 {
		t.Fatalf("detail=%+v err=%v validate=%v", detail, err, detail.ValidateFor(request))
	}
	encoded, _ := json.Marshal(detail)
	for _, secret := range []string{"top-secret", "hidden", "must-not-leak"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("trace detail leaked %q: %s", secret, encoded)
		}
	}
	if !strings.Contains(string(encoded), "[REDACTED]") {
		t.Fatalf("trace detail has no redaction evidence: %s", encoded)
	}

	principal.WorkspaceID = "workspace-b"
	if _, err = resolver.AgentTraceDetail(t.Context(), request, principal); monitoringcontract.TraceDetailErrorCodeOf(err) != monitoringcontract.TraceDetailErrorNotFound {
		t.Fatalf("cross-workspace detail err=%v", err)
	}
}

func TestAgentTraceDetailRejectsInventedContentReference(t *testing.T) {
	store, _ := openAgentStore(t)
	runs := NewAgentTaskRunStore(store)
	now := time.Now().UTC()
	run := agentmodel.AgentTaskRun{ID: "trace-reference", WorkspaceID: "workspace-a", TaskKey: "review", TaskVersion: "1", Status: agentmodel.AgentTaskRunPending, IdempotencyKey: "trace-reference", MaxAttempts: 1, CreatedAt: now, UpdatedAt: now}
	if _, _, err := runs.Create(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	request := monitoringcontract.TraceDetailRequest{ContractVersion: monitoringcontract.TraceDetailContractVersion, Owner: "agent", OwnerExecutionID: run.ID, ContentReference: "run:" + strings.Repeat("0", 64), SpanKind: "agent", OperationKey: "agent.task.run"}
	principal := monitoringcontract.TraceDetailPrincipal{WorkspaceID: run.WorkspaceID, SubjectID: "operator", RequestID: strings.Repeat("a", 32)}
	if _, err := NewConversationStore(store).AgentTraceDetail(t.Context(), request, principal); monitoringcontract.TraceDetailErrorCodeOf(err) != monitoringcontract.TraceDetailErrorNotFound {
		t.Fatalf("invented content reference err=%v", err)
	}
}
