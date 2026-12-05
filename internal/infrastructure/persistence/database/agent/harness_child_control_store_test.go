package agent

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"

	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

func TestHarnessCommitStorePersistsParentCancellationControlsForOneTenAndOneHundredChildren(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("children_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			commits, err := NewHarnessCommitStore(store)
			if err != nil {
				t.Fatal(err)
			}
			policy, err := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 8, 128, 16, 1280)
			if err != nil {
				t.Fatal(err)
			}
			parentFence := harness.LeaseFence{Owner: "parent-control-worker", Token: 1}
			parent, _ := harness.NewState(harness.RunID(fmt.Sprintf("control-parent-%d", size)))
			seedHarnessCommitRun(t, store, "parent-scope", parent.RunID(), parentFence)
			kernel := harness.NewStateMachineKernel()
			started, err := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, started)); err != nil {
				t.Fatal(err)
			}
			for index := 0; index < size; index++ {
				childID := harness.RunID(fmt.Sprintf("control-child-%03d", index))
				childScope := fmt.Sprintf("control-child-scope-%03d", index)
				seedHarnessCommitRun(t, store, childScope, childID, harness.LeaseFence{Owner: "child-control-worker", Token: 2})
				seedHarnessChildRelation(t, store, childScope, childID, string(parent.RunID()), fmt.Sprintf("control-effect-%03d", index), policy, 10)
			}
			cause, _ := harness.NewEffectFailure(harness.FailureClassCanceled, "operator_cancelled")
			cancelled, err := kernel.Advance(started.Transition.After, harness.CancelSignal{Sequence: 2, OccurredAt: 20, Cause: cause, Cancellation: harnessTestCancellation(t, harness.CancellationKindUserRequest, 20)})
			if err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			receipt, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, cancelled))
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); statements != 9 {
				t.Fatalf("Harness child control batch size=%d used %d PostgreSQL statements, want 9", size, statements)
			}
			var count, pending, minRevision, maxRevision int
			var digest, kind, failureClass, failureCode string
			err = database.QueryRowContext(t.Context(), `SELECT
				COUNT(*),
				SUM(CASE WHEN delivery_status='pending' THEN 1 ELSE 0 END),
				MIN(parent_revision),MAX(parent_revision),MIN(parent_commit_digest),MIN(control_kind),MIN(cause_class),MIN(cause_code)
				FROM `+store.Renderer().Table(harnessChildControlTable)+` WHERE parent_run_id=$1`, parent.RunID()).Scan(
				&count, &pending, &minRevision, &maxRevision, &digest, &kind, &failureClass, &failureCode,
			)
			if err != nil {
				t.Fatal(err)
			}
			if count != size || pending != size || minRevision != 2 || maxRevision != 2 || digest != string(receipt.Digest) ||
				kind != string(harness.ChildControlCancel) || failureClass != string(harness.FailureClassCanceled) || failureCode != "parent_cancelled" {
				t.Fatalf("controls count=%d pending=%d revision=%d/%d digest=%s kind=%s cause=%s/%s", count, pending, minRevision, maxRevision, digest, kind, failureClass, failureCode)
			}
			replayed, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, cancelled))
			if err != nil || !replayed.Duplicate {
				t.Fatalf("replay=%+v err=%v", replayed, err)
			}
			if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+store.Renderer().Table(harnessChildControlTable)+` WHERE parent_run_id=$1`, parent.RunID()).Scan(&count); err != nil || count != size {
				t.Fatalf("replayed control count=%d want=%d err=%v", count, size, err)
			}
			statement, exists, err := newHarnessChildControlStatement(store.Renderer(), makeChildControlRecords(t, size, receipt.Digest))
			if err != nil || !exists || len(statement.args) != size*21 {
				t.Fatalf("control statement exists=%t args=%d want=%d err=%v", exists, len(statement.args), size*21, err)
			}
		})
	}
}

func makeChildControlRecords(t *testing.T, size int, digest harness.Digest) []harnessChildControlRecord {
	t.Helper()
	cause, err := harness.NewEffectFailure(harness.FailureClassCanceled, "parent_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	records := make([]harnessChildControlRecord, size)
	for index := range records {
		records[index] = harnessChildControlRecord{
			request: harness.ChildControlRequest{
				ParentNamespace: agentRunKindConversation, ParentScopeKey: "parent-scope", ParentRunID: "parent", ParentEffectID: harness.EffectID(fmt.Sprintf("effect-%03d", index)),
				ParentRevision: 2, ParentCommitDigest: digest,
				ChildNamespace: agentRunKindConversation, ChildScopeKey: fmt.Sprintf("child-scope-%03d", index), ChildRunID: harness.RunID(fmt.Sprintf("child-%03d", index)),
				Kind: harness.ChildControlCancel, Cause: cause, RequestedAt: 20,
			},
			requestedChildStatus: string(harness.RunStateQueued),
		}
	}
	return records
}

func TestHarnessCommitStoreRejectsCompletedParentWithActiveChild(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyCollectAll, 4, 4, 2, 40)
	parentFence := harness.LeaseFence{Owner: "parent-control-worker", Token: 1}
	parent, _ := harness.NewState("completed-parent-with-child")
	seedHarnessCommitRun(t, store, "parent-scope", parent.RunID(), parentFence)
	kernel := harness.NewStateMachineKernel()
	started, _ := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, started)); err != nil {
		t.Fatal(err)
	}
	childID := harness.RunID("still-active-child")
	seedHarnessCommitRun(t, store, "child-scope", childID, harness.LeaseFence{Owner: "child-control-worker", Token: 2})
	seedHarnessChildRelation(t, store, "child-scope", childID, string(parent.RunID()), "active-effect", policy, 10)
	completed, _ := kernel.Advance(started.Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 20})
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, completed)); err == nil {
		t.Fatal("completed parent committed while a supervised child was active")
	}
	var revision, controls int
	if err = database.QueryRowContext(t.Context(), `SELECT kernel_revision FROM _agent_runs WHERE run_kind=? AND scope_key=? AND run_id=?`, agentRunKindConversation, "parent-scope", parent.RunID()).Scan(&revision); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_child_controls`).Scan(&controls); err != nil {
		t.Fatal(err)
	}
	if revision != 1 || controls != 0 {
		t.Fatalf("invalid completion leaked state revision=%d controls=%d", revision, controls)
	}
}

func TestHarnessTerminalParentClosesChildAdmissionGate(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "terminal-parent-worker", Token: 1}
	parent, err := harness.NewState("terminal-parent-gate")
	if err != nil {
		t.Fatal(err)
	}
	seedHarnessCommitRun(t, store, "parent-gate-scope", parent.RunID(), fence)
	kernel := harness.NewStateMachineKernel()
	started, err := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-gate-scope", fence, started)); err != nil {
		t.Fatal(err)
	}
	completed, err := kernel.Advance(started.Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 20})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-gate-scope", fence, completed)); err != nil {
		t.Fatal(err)
	}
	var closed bool
	if err = database.QueryRowContext(t.Context(), `SELECT harness_child_admission_closed FROM _agent_runs WHERE run_kind=? AND scope_key=? AND run_id=?`, agentRunKindConversation, "parent-gate-scope", parent.RunID()).Scan(&closed); err != nil {
		t.Fatal(err)
	}
	if !closed {
		t.Fatal("terminal parent left child admission open")
	}
	policy, err := harness.NewSupervisionPolicy(harness.JoinPolicyCollectAll, 4, 4, 4, 10)
	if err != nil {
		t.Fatal(err)
	}
	record := harnessAdmissionRecord{
		relationKind: string(harness.RunRelationSupervised), parentNamespace: agentRunKindConversation, parentScopeKey: "parent-gate-scope", parentRunID: string(parent.RunID()), parentEffectID: "late-child-effect",
		joinPolicy: string(policy.JoinPolicy()), maxDepth: int64(policy.MaxDepth()), maxFanOut: int64(policy.MaxFanOut()), maxParallelChildren: int64(policy.MaxParallelChildren()), maxDelegatedCost: policy.MaxDelegatedCostUnits(), delegatedCost: 1,
	}
	tx, err := database.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	err = store.prepareHarnessChildAdmission(t.Context(), tx, agentRunKindConversation, "late-child-scope", "parent-gate-scope", "late-child", &record)
	if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
		t.Fatal(rollbackErr)
	}
	if agentErrorCode(err) != "agent.run.parent_terminal" {
		t.Fatalf("late child admission error=%v code=%q", err, agentErrorCode(err))
	}
}

func TestHarnessCommitStorePersistsParentTimeoutControl(t *testing.T) {
	store, database := openAgentStore(t)
	commits, _ := NewHarnessCommitStore(store)
	policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 4, 4, 2, 40)
	parentFence := harness.LeaseFence{Owner: "parent-control-worker", Token: 1}
	parent, _ := harness.NewState("timed-out-parent")
	seedHarnessCommitRun(t, store, "parent-scope", parent.RunID(), parentFence)
	kernel := harness.NewStateMachineKernel()
	started, _ := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if _, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, started)); err != nil {
		t.Fatal(err)
	}
	childID := harness.RunID("timeout-child")
	seedHarnessCommitRun(t, store, "child-scope", childID, harness.LeaseFence{Owner: "child-control-worker", Token: 2})
	seedHarnessChildRelation(t, store, "child-scope", childID, string(parent.RunID()), "timeout-effect", policy, 10)
	cause, _ := harness.NewEffectFailure(harness.FailureClassDeadline, "parent_deadline")
	timedOut, _ := kernel.Advance(started.Transition.After, harness.TimeoutSignal{Sequence: 2, OccurredAt: 20, Cause: cause, Cancellation: harnessTestCancellation(t, harness.CancellationKindTimeout, 20)})
	if _, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, timedOut)); err != nil {
		t.Fatal(err)
	}
	var kind, failureClass, failureCode string
	if err := database.QueryRowContext(t.Context(), `SELECT control_kind,cause_class,cause_code FROM _agent_run_child_controls WHERE child_run_id=?`, childID).Scan(&kind, &failureClass, &failureCode); err != nil {
		t.Fatal(err)
	}
	if kind != string(harness.ChildControlTimeout) || failureClass != string(harness.FailureClassDeadline) || failureCode != "parent_timed_out" {
		t.Fatalf("timeout control=%s cause=%s/%s", kind, failureClass, failureCode)
	}
}

func TestHarnessCommitStoreSettlesChildControlWithTerminalChildCommit(t *testing.T) {
	store, database := openAgentStore(t)
	commits, _ := NewHarnessCommitStore(store)
	policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 4, 4, 2, 40)
	kernel := harness.NewStateMachineKernel()
	parentFence := harness.LeaseFence{Owner: "parent-control-worker", Token: 1}
	parent, _ := harness.NewState("settlement-parent")
	seedHarnessCommitRun(t, store, "parent-scope", parent.RunID(), parentFence)
	parentStarted, _ := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if _, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, parentStarted)); err != nil {
		t.Fatal(err)
	}
	childFence := harness.LeaseFence{Owner: "child-control-worker", Token: 2}
	child, _ := harness.NewState("settlement-child")
	seedHarnessCommitRun(t, store, "child-scope", child.RunID(), childFence)
	seedHarnessChildRelation(t, store, "child-scope", child.RunID(), string(parent.RunID()), "settlement-effect", policy, 10)
	parentCause, _ := harness.NewEffectFailure(harness.FailureClassCanceled, "operator_cancelled")
	parentCancelled, _ := kernel.Advance(parentStarted.Transition.After, harness.CancelSignal{Sequence: 2, OccurredAt: 20, Cause: parentCause, Cancellation: harnessTestCancellation(t, harness.CancellationKindUserRequest, 20)})
	if _, err := commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, parentCancelled)); err != nil {
		t.Fatal(err)
	}
	childCause, _ := harness.NewEffectFailure(harness.FailureClassCanceled, "parent_cancelled")
	childCancelled, err := kernel.Advance(child, harness.CancelSignal{Sequence: 1, OccurredAt: 30, Cause: childCause, Cancellation: harnessTestCancellation(t, harness.CancellationKindParentCancelled, 30)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("child-scope", childFence, childCancelled)); err != nil {
		t.Fatal(err)
	}
	var status string
	var revision, deliveredAt int64
	if err = database.QueryRowContext(t.Context(), `SELECT delivery_status,delivered_child_revision,delivered_at FROM _agent_run_child_controls WHERE child_run_id=?`, child.RunID()).Scan(&status, &revision, &deliveredAt); err != nil {
		t.Fatal(err)
	}
	if status != "delivered" || revision != 1 || deliveredAt != 30 {
		t.Fatalf("control settlement status=%s revision=%d delivered_at=%d", status, revision, deliveredAt)
	}
}

func TestFailFastParentCancelsRemainingChildWithoutLeavingPendingDelivery(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 4, 2, 2, 20)
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	parentFence := harness.LeaseFence{Owner: "fail-fast-parent-worker", Token: 1}
	parent, _ := harness.NewState("fail-fast-parent")
	seedHarnessCommitRun(t, store, "parent-scope", parent.RunID(), parentFence)
	parentStarted, err := kernel.Advance(parent, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("parent-scope", parentFence, parentStarted)); err != nil {
		t.Fatal(err)
	}
	childFence := harness.LeaseFence{Owner: "fail-fast-child-worker", Token: 2}
	children := make([]harness.State, 2)
	started := make([]harness.Decision, 2)
	for index := range children {
		children[index], _ = harness.NewState(harness.RunID(fmt.Sprintf("fail-fast-child-%d", index)))
		scope := fmt.Sprintf("fail-fast-child-scope-%d", index)
		seedHarnessCommitRun(t, store, scope, children[index].RunID(), childFence)
		seedHarnessChildRelation(t, store, scope, children[index].RunID(), string(parent.RunID()), fmt.Sprintf("fail-fast-effect-%d", index), policy, 10)
		started[index], err = kernel.Advance(children[index], harness.StartSignal{Sequence: 1, OccurredAt: 20})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest(scope, childFence, started[index])); err != nil {
			t.Fatal(err)
		}
	}
	childFailure, _ := harness.NewEffectFailure(harness.FailureClassTerminal, "child_failed")
	failed, err := kernel.Advance(started[0].Transition.After, harness.FailSignal{Sequence: 2, OccurredAt: 30, Cause: childFailure})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("fail-fast-child-scope-0", childFence, failed)); err != nil {
		t.Fatal(err)
	}
	clock := childSupervisorTestClock{millis: 35}
	runtime, err := execution.NewRunRuntime(kernel, agentTestRunStores(t, commits, commits), clock)
	if err != nil {
		t.Fatal(err)
	}
	supervisor, err := execution.NewChildSupervisor(commits, runtime, clock)
	if err != nil {
		t.Fatal(err)
	}
	if worked, processErr := supervisor.ProcessNext(t.Context()); processErr != nil || !worked {
		t.Fatalf("fail-fast supervision worked=%t err=%v", worked, processErr)
	}
	parentCommitted, found, err := commits.LoadCommittedState(t.Context(), agentRunKindConversation, "parent-scope", parent.RunID())
	if err != nil || !found || parentCommitted.State.Status() != harness.RunStateFailed {
		t.Fatalf("parent=%+v found=%t err=%v", parentCommitted, found, err)
	}
	var pendingControls int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_child_controls WHERE parent_run_id=? AND child_run_id=? AND delivery_status='pending'`, parent.RunID(), children[1].RunID()).Scan(&pendingControls); err != nil || pendingControls != 1 {
		t.Fatalf("pending controls=%d err=%v", pendingControls, err)
	}
	controlCause, _ := harness.NewEffectFailure(harness.FailureClassCanceled, "parent_failed")
	cancelled, err := kernel.Advance(started[1].Transition.After, harness.CancelSignal{Sequence: 2, OccurredAt: 40, Cause: controlCause, Cancellation: harnessTestCancellation(t, harness.CancellationKindParentCancelled, 40)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("fail-fast-child-scope-1", childFence, cancelled)); err != nil {
		t.Fatal(err)
	}
	var pendingResults, deliveredResults, deliveredControls int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_child_results WHERE parent_run_id=? AND delivery_status='pending'`, parent.RunID()).Scan(&pendingResults); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_child_results WHERE parent_run_id=? AND delivery_status='delivered'`, parent.RunID()).Scan(&deliveredResults); err != nil {
		t.Fatal(err)
	}
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_child_controls WHERE parent_run_id=? AND delivery_status='delivered'`, parent.RunID()).Scan(&deliveredControls); err != nil {
		t.Fatal(err)
	}
	if pendingResults != 0 || deliveredResults != 2 || deliveredControls != 1 {
		t.Fatalf("results pending=%d delivered=%d controls delivered=%d", pendingResults, deliveredResults, deliveredControls)
	}
	if worked, processErr := supervisor.ProcessNext(t.Context()); processErr != nil || worked {
		t.Fatalf("terminal parent received a second join worked=%t err=%v", worked, processErr)
	}
}
