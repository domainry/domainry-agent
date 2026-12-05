package task

import (
	"context"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
)

type ApprovalExpiryCandidate struct {
	Run       agentmodel.AgentTaskRun
	Committed harness.CommittedState
}

// ApprovalExpiryRepository performs a bounded, physically-indexed read of due
// approvals and their Kernel states. Implementations use fixed SQL stages and
// must not loop Get/LoadCommittedState for individual Runs.
type ApprovalExpiryRepository interface {
	LoadExpiredTaskApprovals(context.Context, string, time.Time, int) ([]ApprovalExpiryCandidate, error)
}
