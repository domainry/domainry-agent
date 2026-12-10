package agent

import (
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

func TestTaskChildControlProcessorClaimsAndCommitsTenChildrenAsOneDurableBatch(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestAgentTaskRunStore(t, store)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	parentFence := harness.LeaseFence{Owner: "parent-control-worker", Token: 1}
	parent, err := harness.NewState("task-control-parent")
	if err != nil {
		t.Fatal(err)
	}
	seedHarnessCommitRun(t, store, "parent-scope", parent.RunID(), parentFence)
	kernel := harness.NewStateMachineKernel()
	started, err := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, started)); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 3, 11, 0, 0, 0, time.UTC)
	service := agentapplication.NewTaskStateServiceWithClock(repository, func() time.Time { return now })
	const childCount = 10
	policy, err := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 8, 128, 16, 1280)
	if err != nil {
		t.Fatal(err)
	}
	var parentRowID int64
	if err = database.QueryRowContext(t.Context(), `SELECT id FROM `+store.Renderer().Table(agentRunTable)+` WHERE run_kind=$1 AND scope_key=$2 AND run_id=$3`, agentRunKindConversation, "parent-scope", parent.RunID()).Scan(&parentRowID); err != nil {
		t.Fatal(err)
	}
	for index := 0; index < childCount; index++ {
		runID := fmt.Sprintf("controlled-task-%03d", index)
		tenantID := fmt.Sprintf("controlled-tenant-%03d", index)
		request := agentsdk.TaskRequest{
			TaskRunID: runID, TenantID: tenantID, IdempotencyKey: "command:" + runID, MaxAttempts: 2,
			Task: agentsdk.AgentTaskDefinition{
				ContractVersion: agentsdk.AgentTaskContractVersion, Key: "controlled", Version: "1", AgentKey: "controller", Instruction: "Stop when the parent stops",
				InputSchema: map[string]any{"type": "object"}, OutputSchema: map[string]any{"type": "object"}, AllowedOutcomes: []string{"success"},
				SideEffectMode: agentsdk.AgentTaskSideEffectAnalysisOnly, Enabled: true,
			},
		}
		created, replayed, createErr := service.CreateTaskRun(t.Context(), agentmodel.AgentTaskRun{
			ID: runID, TenantID: tenantID, TaskKey: request.Task.Key, TaskVersion: request.Task.Version,
			MaxAttempts: request.MaxAttempts, IdempotencyKey: request.IdempotencyKey,
		}, compileHarnessTaskRun(t, request))
		if createErr != nil || replayed {
			t.Fatalf("create child %d replayed=%t err=%v", index, replayed, createErr)
		}
		statement, args, buildErr := query.NewUpdateBuilder(store.Renderer(), agentRunTable).
			Set("harness_relation_kind", string(harness.RunRelationSupervised)).
			Set("harness_parent_namespace", agentRunKindConversation).
			Set("harness_parent_scope_key", "parent-scope").
			Set("harness_parent_run_id", string(parent.RunID())).
			Set("harness_parent_effect_id", fmt.Sprintf("task-effect-%03d", index)).
			Set("harness_parent_row_id", parentRowID).
			Set("harness_join_policy", string(policy.JoinPolicy())).
			Set("harness_max_depth", policy.MaxDepth()).
			Set("harness_max_fan_out", policy.MaxFanOut()).
			Set("harness_max_parallel_children", policy.MaxParallelChildren()).
			Set("harness_max_delegated_cost_units", policy.MaxDelegatedCostUnits()).
			Set("harness_delegated_cost_units", 1).
			Set("harness_lineage_depth", 1).
			Where(query.And(query.Equal("run_kind", agentRunKindTask), query.Equal("scope_key", created.TenantID), query.Equal("run_id", created.ID))).Build()
		if buildErr != nil {
			t.Fatal(buildErr)
		}
		result, updateErr := database.ExecContext(t.Context(), statement, args...)
		if updateErr != nil {
			t.Fatal(updateErr)
		}
		if rows, rowsErr := result.RowsAffected(); rowsErr != nil || rows != 1 {
			t.Fatalf("bind child %d rows=%d err=%v", index, rows, rowsErr)
		}
	}

	cause, err := harness.NewEffectFailure(harness.FailureClassCanceled, "operator_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	cancelled, err := kernel.Advance(started.Transition.After, harness.CancelSignal{Sequence: 2, OccurredAt: 20, Cause: cause, Cancellation: harnessTestCancellation(t, harness.CancellationKindParentCancelled, 20)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, cancelled)); err != nil {
		t.Fatal(err)
	}

	fixture.postgresql.ResetStatementCount()
	worked, err := service.ProcessNextChildControls(t.Context())
	if err != nil || !worked {
		t.Fatalf("worked=%t err=%v", worked, err)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 25 {
		t.Logf("child-control statement classes: %+v", fixture.postgresql.QueryTraceSnapshot().StatementCounts)
		t.Fatalf("Task child control batch used %d PostgreSQL statements, want 25", statements)
	}
	var delivered, attempts, deliveredResults int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*),SUM(delivery_attempts) FROM `+store.Renderer().Table(harnessChildControlTable)+` WHERE parent_run_id=$1 AND delivery_status='delivered'`, parent.RunID()).Scan(&delivered, &attempts); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(harnessChildResultTable)+` WHERE parent_run_id=$1 AND delivery_status='delivered'`, parent.RunID()).Scan(&deliveredResults); err != nil {
		t.Fatal(err)
	}
	if delivered != childCount || attempts != childCount || deliveredResults != childCount {
		t.Fatalf("delivered=%d attempts=%d delivered_results=%d want=%d", delivered, attempts, deliveredResults, childCount)
	}
	var cancelledCount int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(agentRunTable)+` WHERE run_kind=$1 AND harness_parent_run_id=$2 AND status=$3 AND task_cancellation_reason=$4`, agentRunKindTask, parent.RunID(), string(agentmodel.AgentTaskRunCancelled), "parent_cancelled").Scan(&cancelledCount); err != nil {
		t.Fatal(err)
	}
	if cancelledCount != childCount {
		t.Fatalf("cancelled child Runs=%d want=%d", cancelledCount, childCount)
	}
	var cancelJournals int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(harnessRunJournalTable)+` WHERE run_namespace='task' AND signal_kind='cancel'`).Scan(&cancelJournals); err != nil {
		t.Fatal(err)
	}
	if cancelJournals != childCount {
		t.Fatalf("cancel journals=%d want=%d", cancelJournals, childCount)
	}
}
