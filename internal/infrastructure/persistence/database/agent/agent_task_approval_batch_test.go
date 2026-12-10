package agent

import (
	"context"
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
)

type approvalBatchRepositorySpy struct {
	*AgentTaskRunStore
	reads, commits int
}

func (repository *approvalBatchRepositorySpy) LoadExpiredTaskApprovals(ctx context.Context, tenantID string, before time.Time, limit int) ([]enterprisetask.ApprovalExpiryCandidate, error) {
	repository.reads++
	return repository.AgentTaskRunStore.LoadExpiredTaskApprovals(ctx, tenantID, before, limit)
}

func (repository *approvalBatchRepositorySpy) CommitDecisionBatch(ctx context.Context, requests []harness.CommitRequest) ([]harness.CommitReceipt, error) {
	repository.commits++
	return repository.AgentTaskRunStore.CommitDecisionBatch(ctx, requests)
}

func TestExpireTaskApprovalsUsesOneReadAndOneCommitBatch(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("approvals_%d", size), func(t *testing.T) {
			fixture := newPostgresAgentTaskFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestAgentTaskRunStore(t, store)
			now := time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC)
			setup := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
			tenantID := fmt.Sprintf("tenant-approval-batch-%d", size)
			for index := 0; index < size; index++ {
				id := fmt.Sprintf("task-approval-%03d", index)
				request := agentsdk.TaskRequest{
					TaskRunID: id, TenantID: tenantID, IdempotencyKey: id, MaxAttempts: 1,
					Task: agentsdk.AgentTaskDefinition{
						ContractVersion: agentsdk.AgentTaskContractVersion, Key: "review", Version: "1", AgentKey: "reviewer", Instruction: "Review",
						InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
						SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
					},
				}
				created, replayed, err := setup.CreateTaskRun(t.Context(), newApprovalBatchRun(request), compileHarnessTaskRun(t, request))
				if err != nil || replayed {
					t.Fatalf("create %s replayed=%v err=%v", id, replayed, err)
				}
				claim, found, err := setup.ClaimTask(t.Context(), tenantID, created.ID, "approval-worker", time.Minute)
				if err != nil || !found {
					t.Fatalf("claim %s found=%v err=%v", id, found, err)
				}
				if _, err = setup.WaitForApproval(t.Context(), claim.Run, claim.Lease.Owner, claim.Lease.FencingToken, "proposal-"+id, claim.Run.Evidence); err != nil {
					t.Fatalf("wait %s: %v", id, err)
				}
			}

			now = now.Add(25 * time.Hour)
			spy := &approvalBatchRepositorySpy{AgentTaskRunStore: repository}
			service := agentapplication.NewTaskStateServiceWithClock(spy, func() time.Time { return now })
			fixture.postgresql.ResetStatementCount()
			count, err := service.ExpireApprovals(t.Context(), tenantID, now)
			if err != nil || count != size || spy.reads != 1 || spy.commits != 1 {
				t.Fatalf("expired=%d/%d reads=%d commits=%d err=%v", count, size, spy.reads, spy.commits, err)
			}
			if statements := fixture.postgresql.StatementCount(); statements != 18 {
				t.Logf("approval statement classes: %+v", fixture.postgresql.QueryTraceSnapshot().StatementCounts)
				t.Fatalf("approval expiry batch size=%d PostgreSQL statements=%d want=18", size, statements)
			}
			var failed, timeouts int
			if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(agentRunTable)+` WHERE run_kind = 'task' AND scope_key = $1 AND status = 'failed' AND task_last_error_code = 'agent.task.approval_timeout'`, tenantID).Scan(&failed); err != nil || failed != size {
				t.Fatalf("failed=%d/%d err=%v", failed, size, err)
			}
			if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(harnessRunJournalTable)+` WHERE run_namespace = 'task' AND scope_key = $1 AND signal_kind = 'timeout'`, tenantID).Scan(&timeouts); err != nil || timeouts != size {
				t.Fatalf("timeouts=%d/%d err=%v", timeouts, size, err)
			}
		})
	}
}

func newApprovalBatchRun(request agentsdk.TaskRequest) agentmodel.AgentTaskRun {
	return agentmodel.AgentTaskRun{
		ID: request.TaskRunID, TenantID: request.TenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
		MaxAttempts: request.MaxAttempts, IdempotencyKey: request.IdempotencyKey,
	}
}
