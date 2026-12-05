package conversation

import (
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func backgroundAdmissionFixture() BackgroundRunAdmissionRequest {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	brief := agentsdk.DefaultConversationTaskBrief("review")
	return BackgroundRunAdmissionRequest{
		Authority:    agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Conversation: agentsdk.Conversation{ID: "conversation", RuntimeID: "runtime", TenantID: "tenant", UserID: "user", LastSeq: 4},
		Task: agentsdk.ConversationTask{
			ID: "task", Status: agentsdk.ConversationTaskStatusQueued, Goal: "review", Input: "private", Brief: &brief, AgreementRevision: 2,
			SourceConversationID: "conversation", CompletionMode: agentsdk.ConversationTaskCompletionModeLegacyResponse,
			Budget:    agentsdk.ConversationTaskBudget{MaxSteps: 3, MaxToolCalls: 2, MaxOutputBytes: 2048, TimeoutSeconds: 60},
			ToolScope: []agentsdk.ConversationTaskToolScope{}, GoalProgress: agentsdk.ConversationGoalProgress{Revision: 1},
		},
		ObservedAt: now,
	}
}

func TestBackgroundRunAdmissionPolicyIsDeterministicAndOwnsProjectionTransitions(t *testing.T) {
	policy := NewBackgroundRunAdmissionPolicy()
	request := backgroundAdmissionFixture()
	first, err := policy.Decide(request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := policy.Decide(request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Run.ID != second.Run.ID || first.Run.RequestHash != second.Run.RequestHash || first.Message.ID != second.Message.ID {
		t.Fatal("same frozen facts produced different admission identities")
	}
	if first.Task.Status != agentsdk.ConversationTaskStatusRunning || first.Task.ExecutionRunID != first.Run.ID || first.Task.GoalProgress.Phase != "executing" {
		t.Fatalf("Task projection was not advanced by the background Run admission policy: %+v", first.Task)
	}
	if first.Conversation.LastSeq != first.Message.Seq || first.Message.Seq != request.Conversation.LastSeq+1 || first.Run.UserSeq != first.Message.Seq {
		t.Fatalf("Conversation/Message/Run sequence diverged: conversation=%d message=%d run=%d", first.Conversation.LastSeq, first.Message.Seq, first.Run.UserSeq)
	}
	if request.Task.Status != agentsdk.ConversationTaskStatusQueued || request.Conversation.LastSeq != 4 {
		t.Fatal("planner mutated its frozen input values")
	}
}

func TestBackgroundRunAdmissionPolicyFreezesDelegationTransition(t *testing.T) {
	request := backgroundAdmissionFixture()
	request.Task.DelegationID = "delegation"
	request.Task.ExecutionConversationID = "execution"
	request.Task.Agent = &agentsdk.ConversationAgentSnapshot{ID: "reviewer"}
	request.Conversation.ID = "execution"
	request.Delegation = &agentsdk.ConversationDelegation{
		ID: "delegation", TaskID: request.Task.ID, ToAgentID: "reviewer", ConversationID: "execution", Status: "accepted", Revision: 7, Brief: *request.Task.Brief,
	}
	plan, err := NewBackgroundRunAdmissionPolicy().Decide(request)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Delegation == nil || plan.PreviousDelegationRevision != 7 || plan.Delegation.Status != "running" || plan.Delegation.Revision != 8 || plan.Run.BackgroundTask.DelegationID != "delegation" {
		t.Fatalf("Delegation transition was not frozen in the plan: %+v", plan)
	}
	request.Delegation.Status = "paused"
	if _, err = NewBackgroundRunAdmissionPolicy().Decide(request); !errors.Is(err, ErrBackgroundRunAdmissionInvalid) {
		t.Fatalf("paused Delegation was accepted: %v", err)
	}
}
