package application

import (
	"context"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
)

type taskProviderInputState struct {
	agentpersistence.AgentTaskStateService
	run agentmodel.AgentTaskRun
	err error
}

func (s *taskProviderInputState) Get(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error) {
	if s.err != nil {
		return agentmodel.AgentTaskRun{}, false, s.err
	}
	return s.run, true, nil
}

func (s *taskProviderInputState) loadTaskExecutionProjection(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error) {
	if s.err != nil {
		return agentmodel.AgentTaskRun{}, false, s.err
	}
	return s.run, true, nil
}

func TestTaskProviderInputUsesOnlyCurrentProductAttemptBudget(t *testing.T) {
	run := agentmodel.AgentTaskRun{
		ID: "task-budget", TenantID: "tenant", ProcessID: "process", NodeInstanceID: "node",
		TaskKey: "review", TaskVersion: "1", IdempotencyKey: "stable-business-intent",
		Status: agentmodel.AgentTaskRunRunning, Attempt: 2, MaxToolCalls: 4, MaxCostUnits: 5,
		Input: map[string]any{"record_id": "record-1"},
		Evidence: agentmodel.AgentTaskExecutionEvidence{ToolInvocations: []agentmodel.AgentTaskToolInvocationEvidence{
			{Ref: "attempt-1-a", Attempt: 1, CostUnits: 50},
			{Ref: "attempt-1-b", Attempt: 1, CostUnits: 50},
			{Ref: "attempt-2-a", Attempt: 2, CostUnits: 2},
		}},
	}
	state := &taskProviderInputState{run: run}
	source := &taskRunExecutionSourceAdapter{state: state, memory: newTaskMemoryCoordinator(state), attachments: &taskAttachmentCoordinator{}}
	input, err := source.LoadTaskProviderEffectInput(t.Context(), enterprisetask.ProviderEffectReference{
		TaskRunID: run.ID, TenantID: run.TenantID, ProcessID: run.ProcessID, NodeInstanceID: run.NodeInstanceID,
		TaskKey: run.TaskKey, TaskVersion: run.TaskVersion, BusinessIdempotencyKey: run.IdempotencyKey,
	}, modulehost.TaskAuthorization{})
	if err != nil {
		t.Fatal(err)
	}
	if input.MaxToolCalls != 4 || input.MaxCostUnits != 5 || input.UsedToolCalls != 1 || input.UsedCostUnits != 2 {
		t.Fatalf("provider budget input=%+v", input)
	}
	if input.Input["record_id"] != "record-1" {
		t.Fatalf("provider input=%+v", input.Input)
	}
}

func TestTaskProviderAttemptIdentityUsesKernelAttempt(t *testing.T) {
	run := agentmodel.AgentTaskRun{ID: "task", IdempotencyKey: "business", Attempt: 9}
	first := taskProviderAttemptKey(run, 1)
	run.Attempt = 10
	if replay := taskProviderAttemptKey(run, 1); replay != first {
		t.Fatalf("lease recovery changed provider attempt identity: first=%q replay=%q", first, replay)
	}
	if next := taskProviderAttemptKey(run, 2); next == first {
		t.Fatal("new Kernel attempt reused the previous provider attempt identity")
	}
}

func TestTaskCompletionKeepsReceiptReferenceAndUsage(t *testing.T) {
	authorization := taskAuthorizationForCompletion()
	completion, err := newTaskResultProjector().Project(authorization, agentsdk.TaskResult{
		Status: agentsdk.ProviderRunCompleted, Outcome: "success", Output: map[string]any{"summary": "done"},
		Model: "task-model", Usage: map[string]any{"prompt_tokens": 60, "completion_tokens": 6},
	}, "provider-run", "sha256:receipt", agentmodel.AgentTaskExecutionEvidence{})
	if err != nil {
		t.Fatal(err)
	}
	if completion.Status != agentmodel.AgentTaskRunSucceeded || completion.RawEvidenceRef != "sha256:receipt" ||
		completion.Evidence.Model != "task-model" || completion.Evidence.Usage["prompt_tokens"] != 60 {
		t.Fatalf("completion=%+v", completion)
	}
}

func TestTaskCompletionRejectsInvalidOutputWithoutAcceptingBusinessEvidence(t *testing.T) {
	authorization := taskAuthorizationForCompletion()
	completion, err := newTaskResultProjector().Project(authorization, agentsdk.TaskResult{
		Status: agentsdk.ProviderRunCompleted, Outcome: "success", Output: map[string]any{"summary": 42},
		Model: "task-model", Usage: map[string]any{"prompt_tokens": 60},
	}, "provider-run", "sha256:invalid", agentmodel.AgentTaskExecutionEvidence{})
	if err == nil {
		t.Fatal("invalid provider output was accepted")
	}
	if completion.Status != "" || completion.Output != nil || completion.RawEvidenceRef != "" {
		t.Fatalf("invalid business evidence escaped validation: %+v", completion)
	}
}

func taskAuthorizationForCompletion() modulehost.TaskAuthorization {
	return modulehost.TaskAuthorization{
		Task: agentsdk.AgentTaskDefinition{
			Key: "summarize", Version: "1", AgentKey: "enterprise-summarizer",
			OutputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"summary": map[string]any{"type": "string"}},
				"required":   []string{"summary"},
			},
		},
		Evidence: agentmodel.AgentAuthorizationEvidence{AllowedOutcomes: []string{"success"}},
	}
}
