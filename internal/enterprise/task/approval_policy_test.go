package task

import (
	"errors"
	"testing"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

func TestApprovalPolicyOwnsBeginResolutionAndReplay(t *testing.T) {
	now := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
	policy, err := NewApprovalPolicy(24 * time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	run := agentmodel.AgentTaskRun{
		ID: "task-approval", TenantID: "tenant-1", Status: agentmodel.AgentTaskRunRunning, Revision: 3,
		Lease:    agentmodel.AgentTaskLease{Owner: "worker-1", FencingToken: 7, ExpiresAt: now.Add(time.Minute)},
		Attempts: []agentmodel.AgentTaskAttempt{{Number: 1, StartedAt: now.Add(-time.Minute)}},
	}
	waiting, err := policy.Begin(run, "worker-1", 7, "proposal-1", agentmodel.AgentTaskExecutionEvidence{Model: "model-1"}, now)
	if err != nil || waiting.Status != agentmodel.AgentTaskRunWaitingApproval || waiting.Approval == nil || waiting.Approval.ExpiresAt != now.Add(24*time.Hour) || waiting.Revision != 4 {
		t.Fatalf("waiting=%+v err=%v", waiting, err)
	}
	result, err := policy.Resolve(waiting, ApprovalResolution{ProposalID: "proposal-1", Decision: "approved", Actor: "reviewer", Execution: map[string]any{"status": "completed"}}, now.Add(time.Minute))
	if err != nil || result.Replayed || result.Run.Status != agentmodel.AgentTaskRunSucceeded || result.Run.CompletedAt == nil || result.Run.Attempts[0].FinishedAt == nil {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if waiting.Approval.Status != "pending" || waiting.Approval.Decision != "" || waiting.Attempts[0].FinishedAt != nil {
		t.Fatalf("approval policy mutated its input aggregate: %+v", waiting)
	}
	replayed, err := policy.Resolve(result.Run, ApprovalResolution{ProposalID: "proposal-1", Decision: "approved"}, now.Add(2*time.Minute))
	if err != nil || !replayed.Replayed || replayed.Run.Revision != result.Run.Revision {
		t.Fatalf("replayed=%+v err=%v", replayed, err)
	}
}

func TestApprovalPolicyExpiresOnlyDuePendingApproval(t *testing.T) {
	now := time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC)
	policy, _ := NewApprovalPolicy(time.Hour)
	run := agentmodel.AgentTaskRun{
		ID: "task-expired", TenantID: "tenant-1", Status: agentmodel.AgentTaskRunWaitingApproval, Revision: 2,
		Approval: &agentmodel.AgentTaskApproval{ProposalID: "proposal-1", Status: "pending", RequestedAt: now.Add(-2 * time.Hour), ExpiresAt: now.Add(-time.Minute)},
	}
	result, err := policy.Expire(run, now)
	if err != nil || result.Run.Status != agentmodel.AgentTaskRunFailed || result.Run.LastErrorCode != "agent.task.approval_timeout" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	notDue := run
	notDue.Approval = &agentmodel.AgentTaskApproval{ProposalID: "proposal-2", Status: "pending", ExpiresAt: now.Add(time.Minute)}
	if _, err = policy.Expire(notDue, now); !errors.Is(err, ErrApprovalStateConflict) {
		t.Fatalf("not-due approval error=%v", err)
	}
}
