package definition

import (
	"strconv"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func validTaskRequest() agentsdk.TaskRequest {
	return agentsdk.TaskRequest{TaskRunID: "run", WorkspaceID: "workspace", IdempotencyKey: "operation-key", Task: agentsdk.AgentTaskDefinition{ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "review", InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"}, SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true}}
}

func TestValidateTaskRequest(t *testing.T) {
	if err := ValidateTaskRequest(validTaskRequest()); err != nil {
		t.Fatal(err)
	}
	invalid := validTaskRequest()
	invalid.Task.SideEffectMode = "direct_write"
	if err := ValidateTaskRequest(invalid); err == nil {
		t.Fatal("unsupported side effect accepted")
	}
}

func TestValidateTaskMemoryRetrievalModeCanOnlyBeNarrowed(t *testing.T) {
	request := validTaskRequest()
	request.Task.Memory = agentsdk.AgentMemoryPolicy{
		ContractVersion: agentsdk.AgentMemoryPolicyVersion,
		Enabled:         true, ReferenceHistory: true, RetrievalMode: agentsdk.AgentMemoryRetrievalHybrid,
		CandidateMode: agentsdk.AgentMemoryCandidateDisabled,
	}
	request.MemoryPreference.RetrievalMode = agentsdk.AgentMemoryRetrievalLexical
	if err := ValidateTaskRequest(request); err != nil {
		t.Fatalf("hybrid policy did not allow lexical preference: %v", err)
	}
	request.Task.Memory.RetrievalMode = agentsdk.AgentMemoryRetrievalLexical
	request.MemoryPreference.RetrievalMode = agentsdk.AgentMemoryRetrievalHybrid
	if err := ValidateTaskRequest(request); err == nil {
		t.Fatal("lexical policy allowed semantic retrieval preference")
	}
	request.MemoryPreference.RetrievalMode = ""
	request.Task.Memory.RetrievalMode = ""
	if err := ValidateTaskRequest(request); err == nil {
		t.Fatal("enabled memory policy accepted an unspecified retrieval mode")
	}
}

func TestValidateInteractiveRequest(t *testing.T) {
	request := agentsdk.InteractiveRequest{RunID: "run", SessionID: "session", IdempotencyKey: "key", Message: "hello", Context: agentsdk.GlobalContext{ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "revision", EntrypointKey: "assistant", AgentKey: "assistant", ObjectKey: "quota_snapshot", Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user"}}, ReadableFields: []string{"reference", "status"}, Candidates: []agentsdk.RouteCandidate{{RouteType: agentsdk.AgentRouteTask, TargetKey: "review"}}, OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"enum": []any{"approved"}}}, "required": []any{"status"}, "additionalProperties": false}}
	if err := ValidateInteractiveRequest(request); err != nil {
		t.Fatal(err)
	}
	request.Candidates[0].RouteType = "root"
	if err := ValidateInteractiveRequest(request); err == nil {
		t.Fatal("unsupported route accepted")
	}
	request.Candidates[0].RouteType = agentsdk.AgentRouteTask
	request.OutputSchema = map[string]any{"type": "not-a-json-schema-type"}
	if err := ValidateInteractiveRequest(request); err == nil {
		t.Fatal("invalid interactive output schema accepted")
	}
}

func TestValidateInteractiveRequestRejectsInvalidReadableFields(t *testing.T) {
	oversizedFields := make([]string, 0, 200)
	for index := 0; index < cap(oversizedFields); index++ {
		oversizedFields = append(oversizedFields, "field_"+strconv.Itoa(index)+"_"+strings.Repeat("x", 96))
	}
	base := agentsdk.InteractiveRequest{
		RunID: "run", SessionID: "session", IdempotencyKey: "key", Message: "hello",
		Context: agentsdk.GlobalContext{
			ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "revision",
			EntrypointKey: "assistant", AgentKey: "assistant", ObjectKey: "quota_snapshot",
			Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user"},
		},
	}
	for _, test := range []struct {
		name      string
		objectKey string
		fields    []string
	}{
		{name: "missing object", fields: []string{"reference"}},
		{name: "duplicate", objectKey: "quota_snapshot", fields: []string{"reference", "reference"}},
		{name: "oversized field", objectKey: "quota_snapshot", fields: []string{strings.Repeat("x", agentsdk.AgentRouteCandidateKeyMaxBytes+1)}},
		{name: "oversized list", objectKey: "quota_snapshot", fields: oversizedFields},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := base
			request.Context.ObjectKey = test.objectKey
			request.ReadableFields = test.fields
			if err := ValidateInteractiveRequest(request); err == nil {
				t.Fatalf("invalid readable fields accepted: %#v", request)
			}
		})
	}
}

func TestValidateInteractiveRequestChecksRouteSchemaHints(t *testing.T) {
	oversizedFields := make([]string, 0, 200)
	for index := 0; index < cap(oversizedFields); index++ {
		oversizedFields = append(oversizedFields, "field_"+strconv.Itoa(index)+"_"+strings.Repeat("x", 96))
	}
	base := agentsdk.InteractiveRequest{
		RunID: "run", SessionID: "session", IdempotencyKey: "key", Message: "top up quota",
		Context: agentsdk.GlobalContext{
			ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "revision",
			EntrypointKey: "assistant", AgentKey: "assistant",
			Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user"},
		},
		Candidates: []agentsdk.RouteCandidate{{
			RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account",
			ReadableFields: []string{"account", "limit"},
			InputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"amount": map[string]any{"type": "integer"}},
				"required": []any{"amount"}, "additionalProperties": false,
			},
		}},
	}
	if err := ValidateInteractiveRequest(base); err != nil {
		t.Fatal(err)
	}
	task := base
	task.Candidates = []agentsdk.RouteCandidate{{
		RouteType: agentsdk.AgentRouteTask, TargetKey: "quota.review",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{"reference": map[string]any{"type": "string"}}, "required": []any{"reference"}, "additionalProperties": false},
	}}
	if err := ValidateInteractiveRequest(task); err != nil {
		t.Fatalf("task input schema was rejected: %v", err)
	}

	tests := []struct {
		name      string
		candidate agentsdk.RouteCandidate
	}{
		{name: "business metadata on task route", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteTask, TargetKey: "quota.review", ObjectKey: "quota_account"}},
		{name: "schema on interactive query", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteInteractiveQuery, TargetKey: "assistant", InputSchema: map[string]any{"type": "object"}}},
		{name: "missing object", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ReadableFields: []string{"limit"}}},
		{name: "duplicate field", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", ReadableFields: []string{"limit", "limit"}}},
		{name: "oversized field", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", ReadableFields: []string{strings.Repeat("x", agentsdk.AgentRouteCandidateKeyMaxBytes+1)}}},
		{name: "oversized candidate", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", ReadableFields: oversizedFields}},
		{name: "invalid schema", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", InputSchema: map[string]any{"type": "string"}}},
		{name: "oversized schema", candidate: agentsdk.RouteCandidate{RouteType: agentsdk.AgentRouteProposal, TargetKey: "quota.topup", ObjectKey: "quota_account", InputSchema: map[string]any{"type": "object", "description": strings.Repeat("x", agentsdk.AgentRouteCandidateMaxBytes)}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := base
			request.Candidates = []agentsdk.RouteCandidate{test.candidate}
			if err := ValidateInteractiveRequest(request); err == nil {
				t.Fatalf("invalid route candidate accepted: %#v", test.candidate)
			}
		})
	}
}

func TestValidateAgentDefinitionChecksInteractiveOutputSchema(t *testing.T) {
	agent := agentsdk.AgentSchema{Key: "assistant", Name: "Assistant", InteractiveOutputSchema: map[string]any{
		"type": "object", "properties": map[string]any{"answer_value": map[string]any{"enum": []any{"approved"}}},
		"required": []any{"answer_value"}, "additionalProperties": false,
	}}
	if err := ValidateAgentDefinition(agent); err != nil {
		t.Fatal(err)
	}
	agent.InteractiveOutputSchema = map[string]any{"type": "string"}
	if err := ValidateAgentDefinition(agent); err == nil {
		t.Fatal("non-object interactive output schema accepted")
	}
}
