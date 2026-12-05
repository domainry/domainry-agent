package task

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
)

const (
	RunNamespace              = "task"
	StateProjectionHandlerKey = "enterprise.task.state"
	StateProjectionContract   = "enterprise.task.state-projection"
)

// RunScopeKey is the physical Task partition shared by admission, claim,
// Runtime and persistence. Task Runs are already tenant-scoped, so this
// key deliberately contains no mutable product state.
func RunScopeKey(tenantID string) string { return strings.TrimSpace(tenantID) }

func RunLeaseOwner(runID string) string {
	digest := sha256.Sum256([]byte("task-run\x00" + strings.TrimSpace(runID)))
	return "task:" + hex.EncodeToString(digest[:])
}

// StateProjection is the Enterprise-owned side of one Kernel transition. The
// complete Task aggregate remains a typed value snapshot, while every field
// used for discovery, scheduling, fencing or CAS is projected to physical
// columns by the persistence handler in the same transaction.
type StateProjection struct {
	Run            agentmodel.AgentTaskRun       `json:"run"`
	ExpectedStatus agentmodel.AgentTaskRunStatus `json:"expected_status"`
	LeaseOwner     string                        `json:"lease_owner"`
	Fence          int64                         `json:"fence"`
}

func (projection StateProjection) Valid() bool {
	run := projection.Run
	return stableTaskText(run.ID, 255) && stableTaskText(run.TenantID, 255) &&
		RunScopeKey(run.TenantID) == run.TenantID && stableTaskText(projection.LeaseOwner, 255) && projection.Fence > 0 &&
		projection.ExpectedStatus != "" && run.Status != "" && run.Revision > 0 && !run.UpdatedAt.IsZero()
}

func stableTaskText(value string, limit int) bool {
	return value != "" && len(value) <= limit && strings.TrimSpace(value) == value
}
