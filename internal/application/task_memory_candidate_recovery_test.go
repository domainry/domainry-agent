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
	"github.com/domainry/domainry-agent/internal/harness"
)

type taskMemoryCandidateEffectProbe struct {
	executeReceipts []agentsdk.AgentMemoryCandidateReceipt
	executeErr      error
	restoreReceipts []agentsdk.AgentMemoryCandidateReceipt
	restoreErr      error
	executeCalls    int
	restoreCalls    int
}

func (probe *taskMemoryCandidateEffectProbe) ExecuteMemoryCandidates(context.Context, agentmodel.AgentTaskRun, agentmodel.AgentTaskLease, []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	probe.executeCalls++
	return append([]agentsdk.AgentMemoryCandidateReceipt(nil), probe.executeReceipts...), probe.executeErr
}

func (probe *taskMemoryCandidateEffectProbe) RestoreMemoryCandidateReceipts(context.Context, agentmodel.AgentTaskRun) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	probe.restoreCalls++
	return append([]agentsdk.AgentMemoryCandidateReceipt(nil), probe.restoreReceipts...), probe.restoreErr
}

type taskMemoryCandidateOutcomeState struct {
	agentpersistence.AgentTaskStateService
	run              agentmodel.AgentTaskRun
	completeCalls    int
	receiptCalls     int
	lastCompletion   agentpersistence.AgentTaskRunCompletion
	recordedReceipts []agentsdk.AgentMemoryCandidateReceipt
}

func (state *taskMemoryCandidateOutcomeState) Get(context.Context, string, string) (agentmodel.AgentTaskRun, bool, error) {
	return state.run, true, nil
}

func (state *taskMemoryCandidateOutcomeState) Complete(_ context.Context, run agentmodel.AgentTaskRun, _ string, _ int64, completion agentpersistence.AgentTaskRunCompletion) (agentmodel.AgentTaskRun, error) {
	state.completeCalls++
	state.lastCompletion = completion
	run.Status = completion.Status
	run.Evidence = completion.Evidence
	state.run = run
	return run, nil
}

func (state *taskMemoryCandidateOutcomeState) FreezeMemoryContext(context.Context, agentmodel.AgentTaskRun, string, int64, agentsdk.MemoryContextSnapshot) (agentmodel.AgentTaskRun, error) {
	panic("unexpected Memory snapshot freeze")
}

func (state *taskMemoryCandidateOutcomeState) RecordMemoryCandidateReceipts(_ context.Context, run agentmodel.AgentTaskRun, receipts []agentsdk.AgentMemoryCandidateReceipt) (agentmodel.AgentTaskRun, error) {
	state.receiptCalls++
	state.recordedReceipts = append([]agentsdk.AgentMemoryCandidateReceipt(nil), receipts...)
	if run.Evidence.Memory == nil {
		run.Evidence.Memory = &agentsdk.AgentMemoryEvidence{}
	}
	run.Evidence.Memory.CandidateReceipts = append([]agentsdk.AgentMemoryCandidateReceipt(nil), receipts...)
	state.run = run
	return run, nil
}

func TestTaskMemoryCandidateUncertaintyPreventsTerminalAnswerCommit(t *testing.T) {
	run, authorization, result := taskMemoryCandidateOutcomeFixture()
	state := &taskMemoryCandidateOutcomeState{run: run}
	uncertain := errors.New("candidate receipt lost")
	effects := &taskMemoryCandidateEffectProbe{executeErr: uncertain}
	coordinator := newTaskClaimOutcomeCoordinator(state, nil)
	if err := coordinator.BindEffects(effects); err != nil {
		t.Fatal(err)
	}
	_, err := coordinator.Settle(t.Context(), agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease}, taskProviderExecution{
		Result: result, Authorization: authorization, RawEvidenceRef: "receipt", FailureClass: harness.FailureClass(""),
	})
	if !errors.Is(err, uncertain) {
		t.Fatalf("uncertain candidate delivery error=%v", err)
	}
	if effects.executeCalls != 1 || state.completeCalls != 0 || state.receiptCalls != 0 {
		t.Fatalf("execute=%d complete=%d receipts=%d", effects.executeCalls, state.completeCalls, state.receiptCalls)
	}
}

func TestTaskMemoryCandidateReceiptRecoveryDoesNotCallSinkAgain(t *testing.T) {
	run, _, result := taskMemoryCandidateOutcomeFixture()
	run.Status = agentmodel.AgentTaskRunSucceeded
	run.Evidence.Memory = &agentsdk.AgentMemoryEvidence{Candidates: append([]agentsdk.AgentMemoryCandidate(nil), result.MemoryCandidates...)}
	receipt := agentsdk.AgentMemoryCandidateReceipt{CandidateID: result.MemoryCandidates[0].ID, Disposition: agentsdk.AgentMemoryCandidateNotSubmitted, Reason: "memory_candidate_delivery_failed"}
	state := &taskMemoryCandidateOutcomeState{run: run}
	effects := &taskMemoryCandidateEffectProbe{restoreReceipts: []agentsdk.AgentMemoryCandidateReceipt{receipt}}
	coordinator := newTaskClaimOutcomeCoordinator(state, nil)
	if err := coordinator.BindEffects(effects); err != nil {
		t.Fatal(err)
	}
	if err := coordinator.DeliverMemoryCandidates(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if effects.executeCalls != 0 || effects.restoreCalls != 1 || state.receiptCalls != 1 || len(state.recordedReceipts) != 1 || state.recordedReceipts[0] != receipt {
		t.Fatalf("execute=%d restore=%d receiptCalls=%d receipts=%+v", effects.executeCalls, effects.restoreCalls, state.receiptCalls, state.recordedReceipts)
	}
}

func TestTaskMemoryCandidateTerminalRejectionKeepsAnswerAndReceipt(t *testing.T) {
	run, authorization, result := taskMemoryCandidateOutcomeFixture()
	rejection := errors.New("candidate authorization changed")
	receipt := agentsdk.AgentMemoryCandidateReceipt{CandidateID: result.MemoryCandidates[0].ID, Disposition: agentsdk.AgentMemoryCandidateNotSubmitted, Reason: "task_memory_candidate_authorization_changed"}
	state := &taskMemoryCandidateOutcomeState{run: run}
	effects := &taskMemoryCandidateEffectProbe{executeReceipts: []agentsdk.AgentMemoryCandidateReceipt{receipt}, executeErr: rejection}
	coordinator := newTaskClaimOutcomeCoordinator(state, nil)
	if err := coordinator.BindEffects(effects); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Settle(t.Context(), agentpersistence.AgentTaskClaim{Run: run, Lease: run.Lease}, taskProviderExecution{
		Result: result, Authorization: authorization, RawEvidenceRef: "receipt", FailureClass: harness.FailureClass(""),
	}); err != nil {
		t.Fatal(err)
	}
	if effects.executeCalls != 1 || state.completeCalls != 1 || state.receiptCalls != 1 || state.lastCompletion.Status != agentmodel.AgentTaskRunSucceeded || len(state.recordedReceipts) != 1 || state.recordedReceipts[0] != receipt {
		t.Fatalf("execute=%d complete=%d receiptCalls=%d completion=%+v receipts=%+v", effects.executeCalls, state.completeCalls, state.receiptCalls, state.lastCompletion, state.recordedReceipts)
	}
}

func taskMemoryCandidateOutcomeFixture() (agentmodel.AgentTaskRun, modulehost.TaskAuthorization, agentsdk.TaskResult) {
	now := time.Now().UTC()
	run := agentmodel.AgentTaskRun{
		ID: "task-memory-candidate", TenantID: "tenant", TaskKey: "summarize", TaskVersion: "1",
		Status: agentmodel.AgentTaskRunRunning, Attempt: 1, MaxAttempts: 2,
		Lease: agentmodel.AgentTaskLease{Owner: "worker", FencingToken: 7, ExpiresAt: now.Add(time.Hour)},
	}
	authorization := modulehost.TaskAuthorization{
		Task: agentsdk.AgentTaskDefinition{
			Key: "summarize", Version: "1", AgentKey: "enterprise-summarizer",
			OutputSchema: map[string]any{
				"type": "object", "properties": map[string]any{"summary": map[string]any{"type": "string"}}, "required": []string{"summary"},
			},
			Memory: agentsdk.AgentMemoryPolicy{Enabled: true, CandidateMode: agentsdk.AgentMemoryCandidatePersonal},
		},
		Evidence: agentmodel.AgentAuthorizationEvidence{AllowedOutcomes: []string{"success"}},
	}
	result := agentsdk.TaskResult{
		Status: agentsdk.ProviderRunCompleted, Outcome: "success", Output: map[string]any{"summary": "done"},
		MemoryCandidates: []agentsdk.AgentMemoryCandidate{{
			ID: "candidate-style", Kind: agentsdk.ConversationMemoryKindUserPreference, Scope: agentsdk.ConversationMemoryScopeTenant,
			Title: "Response style", Content: "Be concise", Confidence: 0.9,
			Source: agentsdk.AgentMemorySource{ProviderKey: "agent_task", SourceID: run.ID, CapturedAt: now},
		}},
	}
	return run, authorization, result
}
