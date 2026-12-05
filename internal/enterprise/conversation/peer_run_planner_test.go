package conversation

import (
	"errors"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func peerAdmissionFixture() PeerRunAdmissionRequest {
	now := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)
	return PeerRunAdmissionRequest{
		Authority:    agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Conversation: agentsdk.Conversation{ID: "source", RuntimeID: "runtime", TenantID: "tenant", UserID: "user", LastSeq: 3},
		Delegation:   agentsdk.ConversationDelegation{ID: "delegation", SourceConversationID: "source", ConversationID: "execution", TaskID: "task", Status: "running", Revision: 4},
		Peer:         agentsdk.ConversationAgentMessage{ID: "peer", DelegationID: "delegation", ConversationID: "source", FromAgentID: "reviewer", ToAgentID: "default", Kind: "task_completed"},
		Agent:        &agentsdk.ConversationAgentSnapshot{ID: "default"},
		ObservedAt:   now,
	}
}

func TestPeerRunAdmissionPolicyIsDeterministicForSourceCallback(t *testing.T) {
	request := peerAdmissionFixture()
	first, err := NewPeerRunAdmissionPolicy().Decide(request)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewPeerRunAdmissionPolicy().Decide(request)
	if err != nil {
		t.Fatal(err)
	}
	if first.Run.ID != second.Run.ID || first.Message.ID != second.Message.ID || first.Run.RequestHash != second.Run.RequestHash {
		t.Fatal("same Peer fact produced different Run identities")
	}
	if first.Conversation.ActiveRunID != first.Run.ID || first.Conversation.LastSeq != first.Message.Seq || first.Task != nil {
		t.Fatalf("source callback projection invalid: %+v", first)
	}
	if request.Conversation.ActiveRunID != "" || request.Conversation.LastSeq != 3 {
		t.Fatal("planner mutated the source Conversation")
	}
}

func TestPeerRunAdmissionPolicyResumesDelegatedTaskWithRemainingBudget(t *testing.T) {
	request := peerAdmissionFixture()
	request.Conversation.ID = "execution"
	request.Peer.ConversationID = "execution"
	request.Delegation.Status = "accepted"
	request.Delegation.Brief = agentsdk.DefaultConversationTaskBrief("review")
	request.Task = &agentsdk.ConversationTask{
		ID: "task", DelegationID: "delegation", Status: agentsdk.ConversationTaskStatusAwaitingReview, Agent: &agentsdk.ConversationAgentSnapshot{ID: "reviewer"},
		Brief: &request.Delegation.Brief, AgreementRevision: 2, ToolScope: []agentsdk.ConversationTaskToolScope{}, GoalProgress: agentsdk.ConversationGoalProgress{Revision: 2},
	}
	request.RemainingBudget = agentsdk.ConversationTaskBudget{MaxSteps: 2, MaxToolCalls: 1, MaxOutputBytes: 1024, TimeoutSeconds: 30}
	plan, err := NewPeerRunAdmissionPolicy().Decide(request)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Task == nil || plan.Task.Status != agentsdk.ConversationTaskStatusRunning || plan.PreviousTaskStatus != agentsdk.ConversationTaskStatusAwaitingReview || plan.Run.BackgroundTask == nil || plan.Run.BackgroundTask.Budget != request.RemainingBudget {
		t.Fatalf("delegated Task resume was not planned: %+v", plan)
	}
	if plan.Conversation.ActiveRunID != "" || plan.Delegation.Status != "running" || plan.Delegation.Revision != request.Delegation.Revision+1 {
		t.Fatalf("delegated projections diverged: %+v", plan)
	}
	request.RemainingBudget.MaxToolCalls = 0
	if _, err = NewPeerRunAdmissionPolicy().Decide(request); !errors.Is(err, ErrPeerRunAdmissionInvalid) {
		t.Fatalf("exhausted budget was accepted: %v", err)
	}
}
