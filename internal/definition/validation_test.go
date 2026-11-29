package definition

import (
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
	request := agentsdk.InteractiveRequest{RunID: "run", SessionID: "session", IdempotencyKey: "key", Message: "hello", Context: agentsdk.GlobalContext{ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "revision", EntrypointKey: "assistant", AgentKey: "assistant", Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user"}}, Candidates: []agentsdk.RouteCandidate{{RouteType: agentsdk.AgentRouteTask, TargetKey: "review"}}, OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"status": map[string]any{"enum": []any{"approved"}}}, "required": []any{"status"}, "additionalProperties": false}}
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
