package interactive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
)

const (
	RunNamespace              = "interactive"
	StateProjectionHandlerKey = "enterprise.interactive.state"
	StateProjectionContract   = "enterprise.interactive.state-projection"
	TaskHandoffHandlerKey     = "enterprise.interactive.task-handoff"
	TaskHandoffContract       = "enterprise.interactive.task-handoff-projection"
)

func RunScopeKey(tenantID string) string { return strings.TrimSpace(tenantID) }

func ProjectionIdempotencyKey(runID string, revision int64) string {
	digest := sha256.Sum256([]byte("interactive-state\x00" + strings.TrimSpace(runID) + "\x00" + strconv.FormatInt(revision, 10)))
	return "interactive-state:" + hex.EncodeToString(digest[:])
}

type StateProjection struct {
	Run              agentmodel.AgentInteractiveRun       `json:"run"`
	ExpectedStatus   agentmodel.AgentInteractiveRunStatus `json:"expected_status"`
	ExpectedRevision int64                                `json:"expected_revision"`
	LeaseOwner       string                               `json:"lease_owner"`
	Fence            int64                                `json:"fence"`
}

type TaskHandoffProjection struct {
	Run              agentmodel.AgentInteractiveRun `json:"run"`
	ExpectedRevision int64                          `json:"expected_revision"`
	LeaseOwner       string                         `json:"lease_owner"`
	Fence            int64                          `json:"fence"`
	Task             agentmodel.AgentTaskRun        `json:"task"`
	TaskEnvelope     harness.RunEnvelope            `json:"task_envelope"`
}

func (projection TaskHandoffProjection) Valid() bool {
	run, task := projection.Run, projection.Task
	parent := projection.TaskEnvelope.Parent()
	return stableInteractiveText(run.ID, 255) && stableInteractiveText(run.TenantID, 255) && run.TenantID == RunScopeKey(run.TenantID) &&
		run.Status == agentmodel.AgentInteractiveRunHandedOff && run.Revision == projection.ExpectedRevision+1 && projection.ExpectedRevision > 0 && run.TaskRunID == task.ID &&
		task.Status == agentmodel.AgentTaskRunPending && task.TenantID == run.TenantID && task.InteractiveRunID == run.ID && task.ValidForCreate() &&
		projection.TaskEnvelope.Validate() == nil && projection.TaskEnvelope.ID() == harness.RunID(task.ID) && projection.TaskEnvelope.Mode() == harness.RunModeTask &&
		parent != nil && parent.Kind == harness.RunRelationSupervised && parent.Namespace == RunNamespace && parent.ScopeKey == RunScopeKey(run.TenantID) && parent.RunID == harness.RunID(run.ID) &&
		parent.Supervision != nil && parent.Supervision.JoinPolicy() == harness.JoinPolicyFailFast && parent.Supervision.MaxFanOut() == 1 && parent.Supervision.MaxParallelChildren() == 1 &&
		stableInteractiveText(projection.LeaseOwner, 255) && projection.Fence > 0 &&
		parent.DelegatedCostUnits == int64(task.MaxCostUnits) && parent.Supervision.MaxDelegatedCostUnits() == int64(task.MaxCostUnits)
}

func (projection StateProjection) Valid() bool {
	run := projection.Run
	return stableInteractiveText(run.ID, 255) && stableInteractiveText(run.TenantID, 255) && run.TenantID == RunScopeKey(run.TenantID) &&
		projection.ExpectedStatus != "" && projection.ExpectedRevision > 0 && run.Revision == projection.ExpectedRevision+1 && run.Status.Terminal() && !run.UpdatedAt.IsZero() &&
		stableInteractiveText(projection.LeaseOwner, 255) && projection.Fence > 0
}

// RunClaim is the only execution authority for a mutable Interactive Run.
// The product row and Harness Kernel share Owner/Fence, so a takeover rejects
// every stale projection and Effect commit from the previous worker.
type RunClaim struct {
	Run       agentmodel.AgentInteractiveRun `json:"run"`
	Envelope  harness.RunEnvelope            `json:"envelope"`
	Owner     string                         `json:"owner"`
	Fence     int64                          `json:"fence"`
	ExpiresAt time.Time                      `json:"expires_at"`
}

type RunLease struct {
	TenantID string `json:"tenant_id"`
	RunID       string `json:"run_id"`
	Owner       string `json:"owner"`
	Fence       int64  `json:"fence"`
}

func (lease RunLease) Valid() bool {
	return stableInteractiveText(lease.TenantID, 255) && stableInteractiveText(lease.RunID, 255) && stableInteractiveText(lease.Owner, 255) && lease.Fence > 0
}

func (claim RunClaim) Lease() RunLease {
	return RunLease{TenantID: claim.Run.TenantID, RunID: claim.Run.ID, Owner: claim.Owner, Fence: claim.Fence}
}

func (claim RunClaim) Valid() bool {
	return stableInteractiveText(claim.Run.ID, 255) && stableInteractiveText(claim.Run.TenantID, 255) &&
		claim.Run.Status == agentmodel.AgentInteractiveRunRunning && stableInteractiveText(claim.Owner, 255) && claim.Fence > 0 && !claim.ExpiresAt.IsZero() &&
		claim.Envelope.Validate() == nil && claim.Envelope.ID() == harness.RunID(claim.Run.ID) && claim.Envelope.Mode() == harness.RunModeInteractive
}

// ExecutionRepository owns the physical claim/heartbeat CAS. These methods
// intentionally live outside the public SDK read model: lease state is an
// internal execution concern, not caller-controlled Interactive Run JSON.
type ExecutionRepository interface {
	ClaimInteractiveRun(context.Context, string, string, string, time.Time, time.Duration) (RunClaim, bool, error)
	ClaimNextInteractiveRun(context.Context, string, time.Time, time.Duration) (RunClaim, bool, error)
	HeartbeatInteractiveRun(context.Context, RunLease, time.Time, time.Duration) (bool, error)
	SaveClaimedInteractiveRun(context.Context, agentmodel.AgentInteractiveRun, int64, string, int64) (bool, error)
}

func stableInteractiveText(value string, limit int) bool {
	return value != "" && len(value) <= limit && strings.TrimSpace(value) == value
}
