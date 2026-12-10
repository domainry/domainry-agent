package agent

import (
	"context"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
)

func (s *AgentTaskRunStore) commitAgentTaskAdmissionAtomically(ctx context.Context, run agentmodel.AgentTaskRun, runColumns []string, runValues []any) (agentdriver.AgentTaskAtomicAdmissionResult, error) {
	engine := s.store.DatabaseEngine()
	if engine == nil || !agentTaskUsesReadyQueue(run.Status) {
		return agentdriver.AgentTaskAtomicAdmissionResult{}, nil
	}
	updatedAt := run.UpdatedAt.UTC().UnixMilli()
	physicalRunColumns := append([]string{"tenant_id"}, runColumns...)
	physicalRunValues := append([]any{run.TenantID}, runValues...)
	plan := agentdriver.AgentTaskAtomicAdmissionPlan{
		Run: agentdriver.HarnessAtomicInsert{Table: agentRunTable, Columns: physicalRunColumns, Values: physicalRunValues},
		Clock: agentdriver.AtomicUpsert{
			HarnessAtomicInsert: agentdriver.HarnessAtomicInsert{Table: agentRunSchedulerClockTable, Columns: []string{"queue_key", "next_sequence", "last_recovery_at", "updated_at"}, Values: []any{runReadyQueueKey(agentRunKindTask, ""), int64(0), int64(0), updatedAt}},
			ConflictColumns:     []string{"queue_key"},
		},
		ReadyQueue: agentdriver.AtomicUpsert{
			HarnessAtomicInsert: agentdriver.HarnessAtomicInsert{Table: agentTaskReadyQueueTable, Columns: []string{"tenant_id", "run_id", "ready_at", "created_at", "updated_at"}, Values: []any{run.TenantID, run.ID, timeMillis(run.NextAttemptAt), run.CreatedAt.UTC().UnixMilli(), updatedAt}},
			ConflictColumns:     []string{"tenant_id", "run_id"},
			UpdateColumns:       []string{"ready_at", "created_at", "updated_at"},
		},
		WorkerScope: agentdriver.AtomicUpsert{
			HarnessAtomicInsert: agentdriver.HarnessAtomicInsert{Table: sharedworkerscope.TableName, Columns: []string{"owner", "scope_key", "last_error", "updated_at"}, Values: []any{agentTaskWorkerQueueKind, run.TenantID, "", updatedAt}},
			ConflictColumns:     []string{"owner", "scope_key"},
			UpdateColumns:       []string{"updated_at"},
		},
	}
	return engine.CommitAgentTaskAdmission(ctx, s.db, s.store.Renderer(), plan)
}
