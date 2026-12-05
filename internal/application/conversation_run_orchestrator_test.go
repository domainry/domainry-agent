package application

import (
	"context"
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
)

type conversationRunEffectExecutionStub struct {
	result agentsdk.ConversationModelResult
	err    error
}

func (stub *conversationRunEffectExecutionStub) generateConversationExecution(context.Context, *execution.RunSession, persistence.ConversationClaim, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return stub.result, stub.err
}

func (stub *conversationRunEffectExecutionStub) generateConversationReply(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return stub.result, stub.err
}

type conversationRunEffectAuthorityStub struct{ err error }

func (stub *conversationRunEffectAuthorityStub) authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error {
	return stub.err
}

type conversationRunMemoryEffectsStub struct {
	updates int
	runs    int
}

func (stub *conversationRunMemoryEffectsStub) updateConversationMemory(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest, *agentsdk.ConversationModelResult) error {
	stub.updates++
	return nil
}

func (stub *conversationRunMemoryEffectsStub) runConversationMemoryEffect(context.Context, persistence.ConversationClaim, []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidate, []agentsdk.AgentMemoryCandidateReceipt, error) {
	stub.runs++
	return nil, nil, nil
}

func TestConversationRunEffectSettlementReturnsGenerationCauseForBoundaryLogging(t *testing.T) {
	generationErr := errors.New("provider unavailable")
	executionStub := &conversationRunEffectExecutionStub{err: generationErr}
	memoryStub := &conversationRunMemoryEffectsStub{}
	settlement, err := newConversationRunEffectSettlement(executionStub, &conversationRunEffectAuthorityStub{}, memoryStub, false)
	if err != nil {
		t.Fatal(err)
	}
	result, err := settlement.Settle(conversationRunAdmissionResult{
		ctx: context.Background(), claim: persistence.ConversationClaim{}, maxOutputBytes: 1024,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.code != "provider_failed" || !errors.Is(result.cause, generationErr) || !errors.Is(result.diagnostics.executionFailure, generationErr) {
		t.Fatalf("settlement = code %q cause %v diagnostics %+v", result.code, result.cause, result.diagnostics)
	}
	if memoryStub.updates != 0 || memoryStub.runs != 0 {
		t.Fatalf("memory effects ran after provider failure: updates=%d runs=%d", memoryStub.updates, memoryStub.runs)
	}
}

type conversationRunTerminalStub struct {
	finalizeErr error
	commitErr   error
	committed   int
	code        string
	cause       error
}

func (stub *conversationRunTerminalStub) finalizeConversationRunPlan(context.Context, persistence.ConversationClaim, string) (string, error) {
	return "", stub.finalizeErr
}

func (stub *conversationRunTerminalStub) commitConversationTerminal(_ context.Context, _ *execution.RunSession, _ persistence.ConversationClaim, _ agentsdk.ConversationModelResult, code string, cause error) error {
	stub.committed++
	stub.code, stub.cause = code, cause
	return stub.commitErr
}

type conversationRunCodingScopeStub struct {
	err    error
	closed int
}

func (stub *conversationRunCodingScopeStub) closeConversationCodingScope(context.Context, agentsdk.ConversationAuthority, string, string) error {
	stub.closed++
	return stub.err
}

type conversationRunDeliverySignalsStub struct{ tasks, followUps int }

func (stub *conversationRunDeliverySignalsStub) signalConversationTasks()     { stub.tasks++ }
func (stub *conversationRunDeliverySignalsStub) signalConversationFollowUps() { stub.followUps++ }

type conversationRunTerminalLifecycleStub struct{ calls int }

func (stub *conversationRunTerminalLifecycleStub) dispatchConversationTerminalLifecycle(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) {
	stub.calls++
}

func TestConversationRunDeliveryReturnsFinalizationAndCleanupErrors(t *testing.T) {
	finalizeErr := errors.New("plan write failed")
	closeErr := errors.New("scope close failed")
	terminal := &conversationRunTerminalStub{finalizeErr: finalizeErr}
	coding := &conversationRunCodingScopeStub{err: closeErr}
	signals := &conversationRunDeliverySignalsStub{}
	lifecycle := &conversationRunTerminalLifecycleStub{}
	coordinator, err := newConversationRunDeliveryCoordinator(terminal, coding, signals, lifecycle)
	if err != nil {
		t.Fatal(err)
	}
	result, err := coordinator.Complete(context.Background(), conversationRunAdmissionResult{claim: persistence.ConversationClaim{Run: agentsdk.ConversationRun{ID: "run", ConversationID: "conversation"}}}, conversationRunEffectResult{})
	if !errors.Is(err, finalizeErr) || !errors.Is(err, closeErr) {
		t.Fatalf("delivery error = %v", err)
	}
	if result.code != "run_plan_finalize_failed" || result.outcome != "failed" {
		t.Fatalf("delivery result = %+v", result)
	}
	if terminal.committed != 1 || terminal.code != "run_plan_finalize_failed" || !errors.Is(terminal.cause, finalizeErr) {
		t.Fatalf("terminal commit = calls %d code %q cause %v", terminal.committed, terminal.code, terminal.cause)
	}
	if coding.closed != 1 || signals.tasks != 1 || signals.followUps != 1 || lifecycle.calls != 1 {
		t.Fatalf("post-commit delivery = close %d tasks %d follow-ups %d lifecycle %d", coding.closed, signals.tasks, signals.followUps, lifecycle.calls)
	}
}
