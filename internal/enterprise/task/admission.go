package task

import (
	"context"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/harness"
)

// AdmissionRepository is the Task compiler's atomic persistence port. The
// mutable Task projection must never become claimable without its frozen Run.
type AdmissionRepository interface {
	agentpersistence.AgentTaskRunRepository
	CreateTaskRun(context.Context, agentmodel.AgentTaskRun, harness.RunEnvelope) (agentmodel.AgentTaskRun, bool, error)
}

// ModelSnapshotProvider is implemented by the selected Task runner adapter.
// It returns only non-secret, immutable execution identity; credentials and
// raw endpoints must not enter a Run snapshot.
type ModelSnapshotProvider interface {
	TaskModelSnapshot(context.Context) (harness.SnapshotRef, error)
}
