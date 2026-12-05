package application

import (
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func terminalTrajectorySnapshot(status, errorCode string) (persistence.ConversationSourceSnapshot, agentsdk.ConversationRunReference) {
	now := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	ref := agentsdk.ConversationRunReference{ConversationID: "conversation-terminal", RunID: "run-terminal"}
	snapshot := persistence.ConversationSourceSnapshot{
		Run: agentsdk.ConversationRun{
			ID: ref.RunID, ConversationID: ref.ConversationID, Status: status, ErrorCode: errorCode,
			LastEventSeq: 7, CompletedAt: &now,
		},
		Input: &agentsdk.ConversationModelRequest{
			Purpose: "reply", Messages: []agentsdk.ConversationModelMessage{{Role: "system", Content: "policy"}, {Role: "user", Content: "request"}},
			ModelIdentity: agentsdk.ConversationModelIdentity{Provider: "gateway", Protocol: "chat_completions", Model: "model", Fingerprint: "fingerprint"},
		},
	}
	return snapshot, ref
}

func TestConversationTrajectoryBuilderPreservesTerminalModelFailure(t *testing.T) {
	snapshot, ref := terminalTrajectorySnapshot("failed", "model_output_truncated")
	builder, err := newConversationTrajectoryBuilder(snapshot, ref)
	if err != nil {
		t.Fatal(err)
	}
	trajectory, err := builder.Build()
	if err != nil {
		t.Fatal(err)
	}
	if trajectory.RunStatus != "failed" || trajectory.ErrorCode != "model_output_truncated" || len(trajectory.Requests) != 1 || len(trajectory.Responses) != 0 || len(trajectory.SHA256) != 64 {
		t.Fatalf("terminal failure trajectory was not preserved: %#v", trajectory)
	}

	changed, _ := terminalTrajectorySnapshot("failed", "provider_failed")
	changedBuilder, err := newConversationTrajectoryBuilder(changed, ref)
	if err != nil {
		t.Fatal(err)
	}
	changedTrajectory, err := changedBuilder.Build()
	if err != nil {
		t.Fatal(err)
	}
	if changedTrajectory.SHA256 == trajectory.SHA256 {
		t.Fatal("failure code is not bound into the trajectory digest")
	}
}

func TestConversationTrajectoryBuilderAllowsOnlyFinalRequestWithoutResponse(t *testing.T) {
	snapshot, ref := terminalTrajectorySnapshot("failed", "model_output_truncated")
	snapshot.Input = nil
	snapshot.Steps = []persistence.ConversationExecutionStep{
		{
			Number: 0,
			Input:  agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "first"}}},
			Result: &agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "continue"}, FinishReason: "stop", Usage: map[string]any{"input_tokens": 10, "output_tokens": 2}},
		},
		{Number: 1, Input: agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "second"}}}},
	}
	builder, err := newConversationTrajectoryBuilder(snapshot, ref)
	if err != nil {
		t.Fatal(err)
	}
	trajectory, err := builder.Build()
	if err != nil {
		t.Fatal(err)
	}
	if len(trajectory.Requests) != 2 || len(trajectory.Responses) != 1 || trajectory.Responses[0].RequestIndex != 0 {
		t.Fatalf("unexpected failed step boundary: %#v", trajectory)
	}

	snapshot.Steps[0].Result = nil
	if builder, err = newConversationTrajectoryBuilder(snapshot, ref); err != nil {
		t.Fatal(err)
	}
	if _, err = builder.Build(); err == nil {
		t.Fatal("a non-final request without a response was accepted")
	}
}

func TestConversationTrajectoryBuilderRejectsNonTerminalRun(t *testing.T) {
	snapshot, ref := terminalTrajectorySnapshot("running", "")
	if _, err := newConversationTrajectoryBuilder(snapshot, ref); err == nil {
		t.Fatal("running trajectory boundary was accepted")
	}
}
