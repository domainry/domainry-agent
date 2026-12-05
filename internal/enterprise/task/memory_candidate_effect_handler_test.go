package task

import (
	"context"
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/harness"
)

type taskMemoryCandidateSubmitterStub struct {
	calls    int
	err      error
	receipts []agentsdk.AgentMemoryCandidateReceipt
}

func (submitter *taskMemoryCandidateSubmitterStub) SubmitTaskMemoryCandidates(_ context.Context, _ ProviderEffectReference, _ modulehost.TaskAuthorization, _ []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	submitter.calls++
	return append([]agentsdk.AgentMemoryCandidateReceipt(nil), submitter.receipts...), submitter.err
}

func TestTaskMemoryCandidateEffectOwnsSubmissionAndReceipt(t *testing.T) {
	reference, authorization, _ := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization}
	candidate := agentsdk.AgentMemoryCandidate{
		ID: "candidate-1", Kind: agentsdk.ConversationMemoryKindUserPreference, Scope: agentsdk.ConversationMemoryScopeTenant,
		Title: "Response style", Content: "Lead with the conclusion", Confidence: 0.95,
		Source: agentsdk.AgentMemorySource{ProviderKey: "agent_task", SourceID: reference.TaskRunID, CapturedAt: time.Now().UTC()},
	}
	submitter := &taskMemoryCandidateSubmitterStub{receipts: []agentsdk.AgentMemoryCandidateReceipt{{
		CandidateID: candidate.ID, Disposition: agentsdk.AgentMemoryCandidateAutoApproved, MemoryID: "memory-1", Revision: "1",
	}}}
	handlerValue, err := NewMemoryCandidateEffectHandler(host, submitter)
	if err != nil {
		t.Fatal(err)
	}
	handler := handlerValue.(*memoryCandidateEffectHandler)
	effect, err := NewMemoryCandidateEffectRequest("task-memory-candidates", "task-memory-candidates:1", MemoryCandidateEffectRequest{Reference: reference, Candidates: []agentsdk.AgentMemoryCandidate{candidate}})
	if err != nil {
		t.Fatal(err)
	}
	if effect.Operation == nil || effect.Operation.Scope() != memoryCandidateOperationScope || effect.Operation.Kind() != memoryCandidateOperationKind {
		t.Fatalf("operation=%+v", effect.Operation)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	result, err := handler.Execute(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	receipts, err := DecodeMemoryCandidateEffectResult(result)
	if err != nil || len(receipts) != 1 || receipts[0].CandidateID != candidate.ID || submitter.calls != 1 || host.authorizeCalls != 2 {
		t.Fatalf("receipts=%+v submit calls=%d auth calls=%d err=%v", receipts, submitter.calls, host.authorizeCalls, err)
	}
}

func TestTaskMemoryCandidateEffectReconcilesUncertainSubmission(t *testing.T) {
	reference, authorization, _ := providerEffectFixture()
	host := &providerEffectHostStub{authorization: authorization}
	cause := errors.New("candidate transport response lost")
	candidate := agentsdk.AgentMemoryCandidate{
		ID: "candidate-uncertain", Kind: agentsdk.ConversationMemoryKindUserPreference, Scope: agentsdk.ConversationMemoryScopeTenant,
		Title: "Response style", Content: "Be concise", Confidence: 0.95,
		Source: agentsdk.AgentMemorySource{ProviderKey: "agent_task", SourceID: reference.TaskRunID, CapturedAt: time.Now().UTC()},
	}
	submitter := &taskMemoryCandidateSubmitterStub{err: cause}
	handlerValue, err := NewMemoryCandidateEffectHandler(host, submitter)
	if err != nil {
		t.Fatal(err)
	}
	handler := handlerValue.(*memoryCandidateEffectHandler)
	effect, err := NewMemoryCandidateEffectRequest("task-memory-candidates-uncertain", "task-memory-candidates:uncertain", MemoryCandidateEffectRequest{Reference: reference, Candidates: []agentsdk.AgentMemoryCandidate{candidate}})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := handler.Prepare(t.Context(), effect)
	if err != nil {
		t.Fatal(err)
	}
	if result, executeErr := handler.Execute(t.Context(), prepared); executeErr == nil || !errors.Is(executeErr, cause) || result.Valid() {
		t.Fatalf("uncertain result=%+v err=%v", result, executeErr)
	}
	submitter.err = nil
	submitter.receipts = []agentsdk.AgentMemoryCandidateReceipt{{CandidateID: candidate.ID, Disposition: agentsdk.AgentMemoryCandidateNotSubmitted, Reason: "policy_changed"}}
	result, err := handler.Reconcile(t.Context(), prepared)
	if err != nil || result.Outcome() != harness.EffectOutcomeSucceeded || submitter.calls != 2 {
		t.Fatalf("reconcile result=%+v calls=%d err=%v", result, submitter.calls, err)
	}
}
