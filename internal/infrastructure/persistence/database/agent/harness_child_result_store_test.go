package agent

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type childSupervisorTestClock struct{ millis int64 }

func (clock childSupervisorTestClock) Now() time.Time { return time.UnixMilli(clock.millis).UTC() }

func seedHarnessChildRelation(t *testing.T, store *Store, scope string, runID harness.RunID, parentRunID, parentEffectID string, policy harness.SupervisionPolicy, delegatedCost int64) {
	t.Helper()
	var parentRowID int64
	statement, args, err := query.NewSelectBuilder(store.Renderer(), agentRunTable).Columns("id").Where(query.And(query.Equal("run_kind", agentRunKindConversation), query.Equal("scope_key", "parent-scope"), query.Equal("run_id", parentRunID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Database().QueryRowContext(t.Context(), statement, args...).Scan(&parentRowID); err != nil {
		t.Fatal(err)
	}
	statement, args, err = query.NewUpdateBuilder(store.Renderer(), agentRunTable).
		Set("harness_relation_kind", string(harness.RunRelationSupervised)).
		Set("harness_parent_namespace", agentRunKindConversation).
		Set("harness_parent_scope_key", "parent-scope").
		Set("harness_parent_run_id", parentRunID).
		Set("harness_parent_effect_id", parentEffectID).
		Set("harness_parent_row_id", parentRowID).
		Set("harness_join_policy", string(policy.JoinPolicy())).
		Set("harness_max_depth", policy.MaxDepth()).
		Set("harness_max_fan_out", policy.MaxFanOut()).
		Set("harness_max_parallel_children", policy.MaxParallelChildren()).
		Set("harness_max_delegated_cost_units", policy.MaxDelegatedCostUnits()).
		Set("harness_delegated_cost_units", delegatedCost).
		Set("harness_lineage_depth", 1).
		Where(query.And(query.Equal("run_kind", agentRunKindConversation), query.Equal("scope_key", scope), query.Equal("run_id", string(runID)))).Build()
	if err != nil {
		t.Fatal(err)
	}
	result, err := store.Database().ExecContext(t.Context(), statement, args...)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		t.Fatalf("seed child relation rows=%d err=%v", rows, err)
	}
	statement, args, err = query.NewUpdateBuilder(store.Renderer(), agentRunTable).
		SetExpression("harness_child_admission_revision", query.Add(query.Column("harness_child_admission_revision"), query.Value(1))).
		SetExpression("harness_admitted_child_count", query.Add(query.Column("harness_admitted_child_count"), query.Value(1))).
		SetExpression("harness_delegated_cost_reserved", query.Add(query.Column("harness_delegated_cost_reserved"), query.Value(delegatedCost))).
		Where(query.And(query.Equal("run_kind", agentRunKindConversation), query.Equal("scope_key", "parent-scope"), query.Equal("run_id", parentRunID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Database().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
}

func seedHarnessSourceRelation(t *testing.T, store *Store, scope string, runID harness.RunID) {
	t.Helper()
	result, err := store.Database().ExecContext(t.Context(), `UPDATE _agent_runs SET
		harness_relation_kind=?,harness_parent_namespace=?,harness_parent_scope_key=?,harness_parent_run_id=?,harness_parent_effect_id=?
		WHERE run_kind=? AND scope_key=? AND run_id=?`,
		string(harness.RunRelationSource), agentRunKindConversation, "source-scope", "source-run", "source-effect",
		agentRunKindConversation, scope, string(runID),
	)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := result.RowsAffected()
	if err != nil || rows != 1 {
		t.Fatalf("seed source relation rows=%d err=%v", rows, err)
	}
}

func TestHarnessCommitStoreDoesNotDeliverTerminalSourceRelationAsChild(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "source-worker", Token: 1}
	state, _ := harness.NewState("source-related-run")
	seedHarnessCommitRun(t, store, "source-related-scope", state.RunID(), fence)
	seedHarnessSourceRelation(t, store, "source-related-scope", state.RunID())
	kernel := harness.NewStateMachineKernel()
	started, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("source-related-scope", fence, started)); err != nil {
		t.Fatal(err)
	}
	completed, err := kernel.Advance(started.Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("source-related-scope", fence, completed)); err != nil {
		t.Fatal(err)
	}
	var childResults int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessChildResultTable).Scan(&childResults); err != nil {
		t.Fatal(err)
	}
	if childResults != 0 {
		t.Fatalf("source relation generated %d child deliveries", childResults)
	}
}

func TestHarnessCommitStorePersistsTerminalChildResultWithPhysicalControlFields(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := harness.NewSupervisionPolicy(harness.JoinPolicyCollectAll, 8, 32, 4, 320)
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "child-worker", Token: 7}
	seedHarnessCommitRun(t, store, "parent-scope", "parent-run", harness.LeaseFence{Owner: "parent-worker", Token: 1})
	state, _ := harness.NewState("child-terminal")
	seedHarnessCommitRun(t, store, "child-scope", state.RunID(), fence)
	seedHarnessChildRelation(t, store, "child-scope", state.RunID(), "parent-run", "parent-effect", policy, 10)
	kernel := harness.NewStateMachineKernel()
	started, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("child-scope", fence, started)); err != nil {
		t.Fatal(err)
	}
	completed, err := kernel.Advance(started.Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 20})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("child-scope", fence, completed))
	if err != nil {
		t.Fatal(err)
	}
	var parentNamespace, parentScope, parentRunID, parentEffectID string
	var childNamespace, childScope, childRunID, joinPolicy, terminalState, commitDigest, deliveryStatus string
	var failureClass, failureCode sql.NullString
	var maxDepth, maxFanOut, maxParallel, maxDelegatedCost, delegatedCost, childRevision, settledAt, attempts, parentRevision, deliveredAt int64
	err = database.QueryRowContext(t.Context(), `SELECT
		parent_namespace,parent_scope_key,parent_run_id,parent_effect_id,
		child_namespace,child_scope_key,child_run_id,join_policy,max_depth,max_fan_out,max_parallel_children,max_delegated_cost_units,delegated_cost_units,
		child_terminal_state,child_failure_class,child_failure_code,child_revision,child_commit_digest,settled_at,
		delivery_status,delivery_attempts,delivered_parent_revision,delivered_at
		FROM _agent_run_child_results WHERE child_run_id=?`, state.RunID()).Scan(
		&parentNamespace, &parentScope, &parentRunID, &parentEffectID,
		&childNamespace, &childScope, &childRunID, &joinPolicy, &maxDepth, &maxFanOut, &maxParallel, &maxDelegatedCost, &delegatedCost,
		&terminalState, &failureClass, &failureCode, &childRevision, &commitDigest, &settledAt,
		&deliveryStatus, &attempts, &parentRevision, &deliveredAt,
	)
	if err != nil {
		t.Fatal(err)
	}
	if parentNamespace != agentRunKindConversation || parentScope != "parent-scope" || parentRunID != "parent-run" || parentEffectID != "parent-effect" ||
		childNamespace != agentRunKindConversation || childScope != "child-scope" || childRunID != string(state.RunID()) ||
		joinPolicy != string(harness.JoinPolicyCollectAll) || maxDepth != 8 || maxFanOut != 32 || maxParallel != 4 || maxDelegatedCost != 320 || delegatedCost != 10 ||
		terminalState != string(harness.ChildTerminalSucceeded) || failureClass.Valid || failureCode.Valid || childRevision != 2 ||
		commitDigest != string(receipt.Digest) || settledAt != 20 || deliveryStatus != "pending" || attempts != 0 || parentRevision != 0 || deliveredAt != 0 {
		t.Fatalf("unexpected child result row parent=%s/%s/%s/%s child=%s/%s/%s policy=%s/%d/%d/%d/%d allocation=%d terminal=%s failure=%v/%v revision=%d digest=%s settled=%d delivery=%s/%d/%d/%d",
			parentNamespace, parentScope, parentRunID, parentEffectID, childNamespace, childScope, childRunID,
			joinPolicy, maxDepth, maxFanOut, maxParallel, maxDelegatedCost, delegatedCost, terminalState, failureClass, failureCode, childRevision, commitDigest, settledAt,
			deliveryStatus, attempts, parentRevision, deliveredAt)
	}
	replayed, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("child-scope", fence, completed))
	if err != nil || !replayed.Duplicate {
		t.Fatalf("terminal child replay=%+v err=%v", replayed, err)
	}
	var count int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessChildResultTable).Scan(&count); err != nil || count != 1 {
		t.Fatalf("child result replay count=%d err=%v", count, err)
	}
}

func TestHarnessCommitStoreRollsBackChildResultWhenEnterpriseProjectionFails(t *testing.T) {
	store, database := openAgentStore(t)
	if _, err := database.ExecContext(t.Context(), `CREATE TABLE _harness_projection_test (id INTEGER PRIMARY KEY AUTOINCREMENT,idempotency_key TEXT NOT NULL UNIQUE,payload_digest TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	commits, err := NewHarnessCommitStore(store, harnessProjectionTestHandler{renderer: store.Renderer(), fail: true})
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 4, 8, 2, 80)
	fence := harness.LeaseFence{Owner: "child-worker", Token: 1}
	seedHarnessCommitRun(t, store, "parent-scope", "parent-rollback", harness.LeaseFence{Owner: "parent-worker", Token: 1})
	state, _ := harness.NewState("child-rollback")
	seedHarnessCommitRun(t, store, "child-rollback-scope", state.RunID(), fence)
	seedHarnessChildRelation(t, store, "child-rollback-scope", state.RunID(), "parent-rollback", "parent-effect-rollback", policy, 10)
	kernel := harness.NewStateMachineKernel()
	started, _ := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("child-rollback-scope", fence, started)); err != nil {
		t.Fatal(err)
	}
	completed, _ := kernel.Advance(started.Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 20})
	request := harnessCommitTestRequest("child-rollback-scope", fence, completed)
	payload := harnessCommitTestInput(t, "test.child-terminal", map[string]any{"status": "completed"})
	request.Projections = []harness.ProjectionMutation{{HandlerKey: "test_projection", IdempotencyKey: "child-terminal-rollback", Payload: payload}}
	if _, err = commits.CommitDecision(t.Context(), request); !errors.Is(err, errInjectedHarnessProjection) {
		t.Fatalf("projection failure was hidden: %v", err)
	}
	var childResults, revision int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessChildResultTable).Scan(&childResults); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT kernel_revision FROM "+agentRunTable+" WHERE scope_key=? AND run_id=?", "child-rollback-scope", state.RunID()).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if childResults != 0 || revision != 1 {
		t.Fatalf("failed projection leaked child result/state child_results=%d revision=%d", childResults, revision)
	}
}

func TestHarnessCommitStoreBatchesTerminalChildResultsForOneTenAndOneHundredRuns(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("children_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			commits, err := NewHarnessCommitStore(store)
			if err != nil {
				t.Fatal(err)
			}
			policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyPartialSuccess, 8, 128, 16, 1280)
			fence := harness.LeaseFence{Owner: "batch-child-worker", Token: 3}
			seedHarnessCommitRun(t, store, "parent-scope", "batch-parent", harness.LeaseFence{Owner: "parent-worker", Token: 1})
			kernel := harness.NewStateMachineKernel()
			starts := make([]harness.CommitRequest, size)
			completes := make([]harness.CommitRequest, size)
			for index := 0; index < size; index++ {
				runID := harness.RunID(fmt.Sprintf("batch-child-%03d", index))
				scope := fmt.Sprintf("batch-child-scope-%03d", index)
				state, stateErr := harness.NewState(runID)
				if stateErr != nil {
					t.Fatal(stateErr)
				}
				seedHarnessCommitRun(t, store, scope, runID, fence)
				seedHarnessChildRelation(t, store, scope, runID, "batch-parent", fmt.Sprintf("parent-effect-%03d", index), policy, 10)
				started, advanceErr := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
				if advanceErr != nil {
					t.Fatal(advanceErr)
				}
				starts[index] = harnessCommitTestRequest(scope, fence, started)
				completed, advanceErr := kernel.Advance(started.Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 20})
				if advanceErr != nil {
					t.Fatal(advanceErr)
				}
				completes[index] = harnessCommitTestRequest(scope, fence, completed)
			}
			if _, err = commits.CommitDecisionBatch(t.Context(), starts); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			receipts, err := commits.CommitDecisionBatch(t.Context(), completes)
			if err != nil || len(receipts) != size {
				t.Fatalf("batch terminal receipts=%d err=%v", len(receipts), err)
			}
			if statements := fixture.postgresql.StatementCount(); statements != 10 {
				t.Fatalf("children=%d terminal batch used %d PostgreSQL statements, want 10", size, statements)
			}
			var count int
			if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+store.Renderer().Table(harnessChildResultTable)).Scan(&count); err != nil || count != size {
				t.Fatalf("batch child result count=%d want=%d err=%v", count, size, err)
			}
			replayed, err := commits.CommitDecisionBatch(t.Context(), completes)
			if err != nil || len(replayed) != size {
				t.Fatalf("batch replay receipts=%d err=%v", len(replayed), err)
			}
			for _, receipt := range replayed {
				if !receipt.Duplicate {
					t.Fatalf("batch replay returned non-duplicate receipt: %+v", receipt)
				}
			}
			if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+store.Renderer().Table(harnessChildResultTable)).Scan(&count); err != nil || count != size {
				t.Fatalf("batch replay child result count=%d want=%d err=%v", count, size, err)
			}

			records := make([]harnessChildResultRecord, size)
			for index := range records {
				records[index] = harnessChildResultRecord{
					parentNamespace: agentRunKindConversation, parentScopeKey: "parent-scope", parentRunID: "batch-parent", parentEffectID: fmt.Sprintf("effect-%03d", index),
					childNamespace: agentRunKindConversation, childScopeKey: fmt.Sprintf("scope-%03d", index), childRunID: fmt.Sprintf("child-%03d", index),
					policy: policy, terminalState: harness.ChildTerminalSucceeded, childRevision: 2, childCommitDigest: string(receipts[index].Digest), settledAt: 20, delegatedCost: 10,
				}
			}
			statement, exists, err := newHarnessChildResultStatement(store.Renderer(), records)
			if err != nil || !exists || len(statement.args) != size*23 {
				t.Fatalf("child result statement exists=%t args=%d want=%d err=%v", exists, len(statement.args), size*23, err)
			}
		})
	}
}

func TestDurableChildSupervisorClosesAdmissionWaitsAndCompletesParentAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyCollectAll, 4, 4, 2, 40)
	kernel := harness.NewStateMachineKernel()
	parentFence := harness.LeaseFence{Owner: "parent-worker", Token: 1}
	parent, _ := harness.NewState("durable-parent")
	seedHarnessCommitRun(t, store, "parent-scope", parent.RunID(), parentFence)
	parentStarted, err := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, parentStarted)); err != nil {
		t.Fatal(err)
	}

	childFence := harness.LeaseFence{Owner: "child-worker", Token: 2}
	children := make([]harness.State, 2)
	started := make([]harness.Decision, 2)
	for index := range children {
		children[index], _ = harness.NewState(harness.RunID(fmt.Sprintf("durable-child-%d", index)))
		scope := fmt.Sprintf("durable-child-scope-%d", index)
		seedHarnessCommitRun(t, store, scope, children[index].RunID(), childFence)
		seedHarnessChildRelation(t, store, scope, children[index].RunID(), string(parent.RunID()), fmt.Sprintf("durable-effect-%d", index), policy, 10)
		started[index], err = kernel.Advance(children[index], harness.StartSignal{Sequence: 1, OccurredAt: 20})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest(scope, childFence, started[index])); err != nil {
			t.Fatal(err)
		}
	}
	firstComplete, err := kernel.Advance(started[0].Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 30})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("durable-child-scope-0", childFence, firstComplete)); err != nil {
		t.Fatal(err)
	}
	runtimeClock := childSupervisorTestClock{millis: 1000}
	runtime, err := execution.NewRunRuntime(kernel, agentTestRunStores(t, commits, commits), runtimeClock)
	if err != nil {
		t.Fatal(err)
	}
	supervisor, err := execution.NewChildSupervisor(commits, runtime, runtimeClock)
	if err != nil {
		t.Fatal(err)
	}
	worked, err := supervisor.ProcessNext(t.Context())
	if err != nil || !worked {
		t.Fatalf("first supervision worked=%t err=%v", worked, err)
	}
	parentCommitted, found, err := commits.LoadCommittedState(t.Context(), agentRunKindConversation, "parent-scope", parent.RunID())
	if err != nil || !found || parentCommitted.State.Status() != harness.RunStateWaiting || parentCommitted.State.Wait() != harness.WaitStateChildren {
		t.Fatalf("waiting parent=%+v found=%t err=%v", parentCommitted, found, err)
	}
	var closed bool
	var pending, delivered int
	if err = database.QueryRowContext(t.Context(), "SELECT harness_child_admission_closed FROM "+agentRunTable+" WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindConversation, "parent-scope", parent.RunID()).Scan(&closed); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessChildResultTable+" WHERE delivery_status='delivered'").Scan(&delivered); err != nil {
		t.Fatal(err)
	}
	if !closed || delivered != 1 {
		t.Fatalf("admission_closed=%t delivered=%d", closed, delivered)
	}
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	record := harnessAdmissionRecord{
		relationKind:    string(harness.RunRelationSupervised),
		parentNamespace: agentRunKindConversation, parentScopeKey: "parent-scope", parentRunID: string(parent.RunID()), parentEffectID: "late-effect",
		joinPolicy: string(policy.JoinPolicy()), maxDepth: int64(policy.MaxDepth()), maxFanOut: int64(policy.MaxFanOut()), maxParallelChildren: int64(policy.MaxParallelChildren()), maxDelegatedCost: policy.MaxDelegatedCostUnits(), delegatedCost: 10,
	}
	lateErr := store.prepareHarnessChildAdmission(t.Context(), tx, agentRunKindConversation, "late-child-scope", "parent-scope", "late-child", &record)
	if rollbackErr := tx.Rollback(); rollbackErr != nil && rollbackErr != sql.ErrTxDone {
		t.Fatal(rollbackErr)
	}
	if agentErrorCode(lateErr) != "agent.run.child_admission_closed" {
		t.Fatalf("late child admission error=%v code=%s", lateErr, agentErrorCode(lateErr))
	}

	secondComplete, err := kernel.Advance(started[1].Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 40})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("durable-child-scope-1", childFence, secondComplete)); err != nil {
		t.Fatal(err)
	}
	worked, err = supervisor.ProcessNext(t.Context())
	if err != nil || !worked {
		t.Fatalf("second supervision worked=%t err=%v", worked, err)
	}
	parentCommitted, found, err = commits.LoadCommittedState(t.Context(), agentRunKindConversation, "parent-scope", parent.RunID())
	if err != nil || !found || parentCommitted.State.Status() != harness.RunStateCompleted || parentCommitted.State.Wait() != harness.WaitStateNone {
		t.Fatalf("completed parent=%+v found=%t err=%v", parentCommitted, found, err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessChildResultTable+" WHERE delivery_status='pending'").Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessChildResultTable+" WHERE delivery_status='delivered'").Scan(&delivered); err != nil {
		t.Fatal(err)
	}
	if pending != 0 || delivered != 2 {
		t.Fatalf("child deliveries pending=%d delivered=%d", pending, delivered)
	}
	var joinSignals int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessRunJournalTable+" WHERE run_namespace=? AND scope_key=? AND run_id=? AND signal_kind=?", agentRunKindConversation, "parent-scope", parent.RunID(), harness.SignalKindChildJoin).Scan(&joinSignals); err != nil || joinSignals != 2 {
		t.Fatalf("parent child-join journals=%d err=%v", joinSignals, err)
	}
}
