package task

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

func validCompileRequest(t *testing.T) RunCompileRequest {
	t.Helper()
	model, err := FreezeSnapshotReference("task-model", "model-v1", map[string]any{"provider": "test", "model": "reasoner"})
	if err != nil {
		t.Fatal(err)
	}
	return RunCompileRequest{Task: agentsdk.TaskRequest{
		TaskRunID: "task-1", TenantID: "tenant-1", ProcessID: "process-1", NodeInstanceID: "node-1", IdempotencyKey: "task-command-1",
		Task: agentsdk.AgentTaskDefinition{
			ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "3", AgentKey: "reviewer", Instruction: "Review the input",
			InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"},
			AllowedOutcomes: []string{"success"}, SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
		},
		Input: map[string]any{"document": strings.Repeat("x", 4096)}, AllowedTools: []string{"records.query", "knowledge.search"},
		AllowedObjects: []string{"document"}, AllowedOutcomes: []string{"success"}, MaxAttempts: 2,
		Deadline: time.Unix(1_800_000_000, 0).UTC(),
	}, Model: model, HandlerDigest: harness.NewDigest([]byte("test-handler")), ReleaseDigest: harness.NewDigest([]byte("test-release"))}
}

func TestRunCompilerFreezesTaskWithoutDuplicatingLargeInput(t *testing.T) {
	request := validCompileRequest(t)
	envelope, err := NewRunCompiler().Compile(request)
	if err != nil {
		t.Fatal(err)
	}
	if envelope.ID() != "task-1" || envelope.Mode() != harness.RunModeTask {
		t.Fatalf("unexpected Task envelope: id=%q mode=%q", envelope.ID(), envelope.Mode())
	}
	if strings.Contains(string(envelope.Input().Payload()), strings.Repeat("x", 256)) {
		t.Fatal("Task Run input duplicated the large business payload")
	}
	before := envelope.Spec().Digest()
	request.Task.Input["document"] = "changed"
	request.Task.AllowedTools[0] = "changed.tool"
	if envelope.Spec().Digest() != before || strings.Contains(string(envelope.Input().Payload()), "changed") {
		t.Fatal("caller mutation changed the frozen Task Run")
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var restored harness.RunEnvelope
	if err := json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if !envelope.Equal(restored) {
		t.Fatal("Task Run JSON round trip changed the envelope")
	}
}

func TestRunCompilerRejectsInvalidTaskAndModel(t *testing.T) {
	request := validCompileRequest(t)
	request.Task.TaskRunID = ""
	if _, err := NewRunCompiler().Compile(request); !errors.Is(err, ErrRunCompileInvalid) {
		t.Fatalf("invalid Task error = %v", err)
	}
	request = validCompileRequest(t)
	request.Model = harness.SnapshotRef{}
	if _, err := NewRunCompiler().Compile(request); !errors.Is(err, ErrRunCompileInvalid) {
		t.Fatalf("invalid Model error = %v", err)
	}
}

func TestRunCompilerCanonicalizesToolPolicy(t *testing.T) {
	request := validCompileRequest(t)
	first, err := NewRunCompiler().Compile(request)
	if err != nil {
		t.Fatal(err)
	}
	request.Task.AllowedTools = []string{"knowledge.search", "records.query", "records.query"}
	second, err := NewRunCompiler().Compile(request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Spec().ToolCatalog() != second.Spec().ToolCatalog() || first.Policy().Digest() != second.Policy().Digest() {
		t.Fatal("equivalent Tool sets produced different frozen Task specs")
	}
}

func TestTaskEffectRuntimeManifestDigestIsStable(t *testing.T) {
	first, err := EffectRuntimeSpecDigest()
	if err != nil || !first.Valid() {
		t.Fatalf("first Task Handler manifest digest=%q err=%v", first, err)
	}
	second, err := EffectRuntimeSpecDigest()
	if err != nil || second != first {
		t.Fatalf("Task Handler manifest changed between compiles: first=%q second=%q err=%v", first, second, err)
	}
}
