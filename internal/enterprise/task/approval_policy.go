package task

import (
	"errors"
	"fmt"
	"strings"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

var (
	ErrApprovalPolicyInvalid   = errors.New("task approval policy invalid")
	ErrApprovalStateConflict   = errors.New("task approval state conflict")
	ErrApprovalDecisionInvalid = errors.New("task approval decision invalid")
)

type ApprovalResolution struct {
	ProposalID string
	Decision   string
	Actor      string
	Reason     string
	Execution  map[string]any
}

type ApprovalResolutionResult struct {
	Run      agentmodel.AgentTaskRun
	Replayed bool
}

// ApprovalPolicy is the pure Enterprise owner of Task approval state. It has
// no Store, Provider, clock or logger; observed time is always supplied by the
// Application boundary and the resulting projection is committed separately.
type ApprovalPolicy struct {
	ttl time.Duration
}

func NewApprovalPolicy(ttl time.Duration) (*ApprovalPolicy, error) {
	if ttl <= 0 || ttl > 30*24*time.Hour {
		return nil, ErrApprovalPolicyInvalid
	}
	return &ApprovalPolicy{ttl: ttl}, nil
}

func (policy *ApprovalPolicy) Begin(run agentmodel.AgentTaskRun, owner string, fence int64, proposalID string, evidence agentmodel.AgentTaskExecutionEvidence, observedAt time.Time) (agentmodel.AgentTaskRun, error) {
	owner, proposalID = strings.TrimSpace(owner), strings.TrimSpace(proposalID)
	observedAt = observedAt.UTC()
	if policy == nil || policy.ttl <= 0 || observedAt.IsZero() || run.Status != agentmodel.AgentTaskRunRunning || !run.Lease.Matches(owner, fence) || proposalID == "" {
		return agentmodel.AgentTaskRun{}, ErrApprovalStateConflict
	}
	run.Status, run.Evidence, run.UpdatedAt, run.Revision = agentmodel.AgentTaskRunWaitingApproval, evidence, observedAt, run.Revision+1
	run.Approval = &agentmodel.AgentTaskApproval{
		ProposalID: proposalID, Status: "pending", RequestedAt: observedAt, ExpiresAt: observedAt.Add(policy.ttl),
	}
	return run, nil
}

func (policy *ApprovalPolicy) Resolve(run agentmodel.AgentTaskRun, resolution ApprovalResolution, observedAt time.Time) (ApprovalResolutionResult, error) {
	resolution.ProposalID, resolution.Decision = strings.TrimSpace(resolution.ProposalID), strings.TrimSpace(resolution.Decision)
	resolution.Actor, resolution.Reason = strings.TrimSpace(resolution.Actor), strings.TrimSpace(resolution.Reason)
	observedAt = observedAt.UTC()
	if policy == nil || policy.ttl <= 0 || observedAt.IsZero() || resolution.ProposalID == "" {
		return ApprovalResolutionResult{}, ErrApprovalPolicyInvalid
	}
	if run.Status.Terminal() && run.Approval != nil && run.Approval.ProposalID == resolution.ProposalID && run.Approval.Decision == resolution.Decision {
		return ApprovalResolutionResult{Run: run, Replayed: true}, nil
	}
	if run.Status != agentmodel.AgentTaskRunWaitingApproval || run.Approval == nil || run.Approval.ProposalID != resolution.ProposalID || run.Approval.Status != "pending" {
		return ApprovalResolutionResult{Run: run}, ErrApprovalStateConflict
	}

	// The policy returns a new aggregate value. Copy the mutable children that
	// are changed below so callers cannot observe a half-applied decision when
	// validation fails or persistence rejects the resulting projection.
	approval := *run.Approval
	approval.Execution = cloneApprovalMap(run.Approval.Execution)
	run.Approval = &approval
	run.Attempts = append([]agentmodel.AgentTaskAttempt(nil), run.Attempts...)
	run.Approval.Status, run.Approval.Decision = "resolved", resolution.Decision
	run.Approval.Actor, run.Approval.Reason = resolution.Actor, resolution.Reason
	run.Approval.Execution, run.Approval.ResolvedAt = cloneApprovalMap(resolution.Execution), &observedAt
	run.Output = map[string]any{
		"proposal_id": resolution.ProposalID,
		"decision":    resolution.Decision,
		"execution":   cloneApprovalMap(resolution.Execution),
	}
	switch resolution.Decision {
	case "approved":
		if strings.TrimSpace(fmt.Sprint(resolution.Execution["status"])) == "failed" {
			run.Status, run.Outcome, run.LastErrorCode = agentmodel.AgentTaskRunFailed, "error", "agent.task.approval_execution_failed"
		} else {
			run.Status, run.Outcome, run.LastErrorCode = agentmodel.AgentTaskRunSucceeded, "success", ""
		}
	case "rejected", "returned":
		run.Status, run.Outcome, run.LastErrorCode = agentmodel.AgentTaskRunRejected, "rejected", ""
	case "timed_out":
		run.Status, run.Outcome, run.LastErrorCode = agentmodel.AgentTaskRunFailed, "error", "agent.task.approval_timeout"
	case "cancelled":
		run.Status, run.Outcome, run.LastErrorCode = agentmodel.AgentTaskRunCancelled, "error", "agent.task.approval_cancelled"
	default:
		return ApprovalResolutionResult{Run: run}, ErrApprovalDecisionInvalid
	}
	run.UpdatedAt, run.CompletedAt, run.Revision = observedAt, &observedAt, run.Revision+1
	if run.ProcessID != "" {
		run.Reconciliation = agentmodel.AgentTaskReconciliation{Required: true, State: "workflow_callback_pending", Reason: "workflow completion callback has not been acknowledged"}
	}
	if len(run.Attempts) > 0 && run.Attempts[len(run.Attempts)-1].FinishedAt == nil {
		run.Attempts[len(run.Attempts)-1].FinishedAt = &observedAt
	}
	return ApprovalResolutionResult{Run: run}, nil
}

func (policy *ApprovalPolicy) Expire(run agentmodel.AgentTaskRun, observedAt time.Time) (ApprovalResolutionResult, error) {
	if run.Approval == nil || run.Approval.ExpiresAt.IsZero() || run.Approval.ExpiresAt.After(observedAt) {
		return ApprovalResolutionResult{Run: run}, ErrApprovalStateConflict
	}
	return policy.Resolve(run, ApprovalResolution{
		ProposalID: run.Approval.ProposalID, Decision: "timed_out", Actor: "system", Reason: "approval deadline exceeded",
	}, observedAt)
}

func cloneApprovalMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	cloned := make(map[string]any, len(value))
	for key, item := range value {
		switch typed := item.(type) {
		case map[string]any:
			cloned[key] = cloneApprovalMap(typed)
		case []any:
			items := make([]any, len(typed))
			for index, child := range typed {
				if nested, ok := child.(map[string]any); ok {
					items[index] = cloneApprovalMap(nested)
				} else {
					items[index] = child
				}
			}
			cloned[key] = items
		default:
			cloned[key] = item
		}
	}
	return cloned
}
