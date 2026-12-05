package task

import (
	"context"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// ChildControlCandidate binds one claimed durable parent request to the exact
// Task and Kernel snapshots that a batch decision must fence.
type ChildControlCandidate struct {
	ClaimToken string
	Control    harness.ChildControlRequest
	Run        agentmodel.AgentTaskRun
	Committed  harness.CommittedState
}

func (candidate ChildControlCandidate) Valid() bool {
	return candidate.ClaimToken != "" && candidate.Control.Validate() == nil && candidate.Run.ID == string(candidate.Control.ChildRunID) &&
		candidate.Run.TenantID == candidate.Control.ChildScopeKey && candidate.Committed.Valid() &&
		candidate.Committed.RunNamespace == RunNamespace && candidate.Committed.ScopeKey == candidate.Control.ChildScopeKey &&
		candidate.Committed.State.RunID() == candidate.Control.ChildRunID
}

// ChildControlRepository owns the Task namespace's set-based claim/read and
// release operations plus the atomic Harness batch commit. Implementations
// must not loop singular Get, RequestCancel or CommitDecision methods.
type ChildControlRepository interface {
	harnessports.CommitDecisionBatchStore
	ClaimPendingTaskChildControls(context.Context, time.Time, time.Duration, int) ([]ChildControlCandidate, bool, error)
	ReleaseTaskChildControls(context.Context, string, time.Time, string) error
}
