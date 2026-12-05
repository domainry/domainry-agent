package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
)

type childJoinStoreStub struct {
	batch harness.ChildJoinBatch
	found bool
	err   error
	calls int
}

func (store *childJoinStoreStub) LoadPendingChildJoin(context.Context) (harness.ChildJoinBatch, bool, error) {
	store.calls++
	if store.err != nil {
		return harness.ChildJoinBatch{}, false, store.err
	}
	if !store.found {
		return harness.ChildJoinBatch{}, false, nil
	}
	store.found = false
	return store.batch.Clone(), true, nil
}

func childSupervisorRuntime(t *testing.T, runID string) (*RunRuntime, *runtimeCommitStore) {
	t.Helper()
	state, err := harness.NewState(harness.RunID(runID))
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "parent-worker", Token: 3}
	store := &runtimeCommitStore{current: harness.CommittedState{
		RunNamespace: "interactive", ScopeKey: "tenant-1", Revision: 0, Fence: fence,
		Digest: harness.NewDigest([]byte("parent-initial")), State: state,
	}}
	runtime, err := NewRunRuntime(harness.NewStateMachineKernel(), runtimeTestRunStores(t, store), fixedRunClock{value: time.UnixMilli(200)})
	if err != nil {
		t.Fatal(err)
	}
	session, err := runtime.Open(t.Context(), RunLease{Namespace: "interactive", ScopeKey: "tenant-1", RunID: state.RunID(), Fence: fence})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	return runtime, store
}

func TestChildSupervisorCommitsOneSetDeliveryForOneTenAndOneHundredChildren(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("children_%d", size), func(t *testing.T) {
			runtime, commits := childSupervisorRuntime(t, fmt.Sprintf("parent-%d", size))
			policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyCollectAll, 8, 128, 16, 1280)
			deliveries := make([]harness.ChildDelivery, size)
			for index := range deliveries {
				deliveries[index] = harness.ChildDelivery{
					Namespace: "task", ScopeKey: "tenant-1", RunID: harness.RunID(fmt.Sprintf("child-%03d", index)), State: harness.ChildTerminalSucceeded,
					Revision: 2, CommitDigest: harness.NewDigest([]byte(fmt.Sprintf("child-commit-%03d", index))), SettledAt: int64(120 + index),
				}
			}
			store := &childJoinStoreStub{found: true, batch: harness.ChildJoinBatch{
				ParentNamespace: "interactive", ParentScopeKey: "tenant-1", ParentRunID: harness.RunID(fmt.Sprintf("parent-%d", size)),
				Policy: policy, Progress: harness.ChildJoinProgress{Expected: size, Settled: size, Succeeded: size}, Deliveries: deliveries,
			}}
			supervisor, err := NewChildSupervisor(store, runtime, fixedRunClock{value: time.UnixMilli(200)})
			if err != nil {
				t.Fatal(err)
			}
			before := commits.commitCalls
			worked, err := supervisor.ProcessNext(t.Context())
			if err != nil || !worked {
				t.Fatalf("worked=%t err=%v", worked, err)
			}
			if commits.commitCalls-before != 1 || commits.current.State.Status() != harness.RunStateCompleted || commits.current.State.Sequence() != 2 {
				t.Fatalf("commits=%d state=%s revision=%d", commits.commitCalls-before, commits.current.State.Status(), commits.current.State.Sequence())
			}
			if len(commits.lastRequest.Projections) != 1 {
				t.Fatalf("projection count=%d", len(commits.lastRequest.Projections))
			}
			mutation := commits.lastRequest.Projections[0]
			if mutation.HandlerKey != harness.ChildDeliveryProjectionHandlerKey || mutation.Payload.Contract() != harness.ChildDeliveryProjectionContract {
				t.Fatalf("delivery mutation=%+v", mutation)
			}
			var settlement harness.ChildDeliverySettlement
			if err = json.Unmarshal(mutation.Payload.Payload(), &settlement); err != nil {
				t.Fatal(err)
			}
			if !settlement.Valid() || settlement.ParentRevision != 2 || settlement.DeliveredAt != 200 || len(settlement.Deliveries) != size {
				t.Fatalf("settlement=%+v", settlement)
			}
		})
	}
}

func TestChildSupervisorPreservesStoreAndCommitErrors(t *testing.T) {
	runtime, commits := childSupervisorRuntime(t, "parent-errors")
	wantLoad := errors.New("child ledger unavailable")
	supervisor, err := NewChildSupervisor(&childJoinStoreStub{err: wantLoad}, runtime, fixedRunClock{value: time.UnixMilli(200)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = supervisor.ProcessNext(t.Context()); !errors.Is(err, wantLoad) {
		t.Fatalf("load error cause was lost: %v", err)
	}
	policy, _ := harness.NewSupervisionPolicy(harness.JoinPolicyFailFast, 2, 1, 1, 10)
	failure, _ := harness.NewEffectFailure(harness.FailureClassTerminal, "child_failed")
	batch := harness.ChildJoinBatch{
		ParentNamespace: "interactive", ParentScopeKey: "tenant-1", ParentRunID: "parent-errors", Policy: policy,
		Progress: harness.ChildJoinProgress{Expected: 1, Settled: 1, Failed: 1},
		Deliveries: []harness.ChildDelivery{{
			Namespace: "task", ScopeKey: "tenant-1", RunID: "failed-child", State: harness.ChildTerminalFailed, Failure: &failure,
			Revision: 2, CommitDigest: harness.NewDigest([]byte("failed-child-commit")), SettledAt: 150,
		}},
	}
	wantCommit := errors.New("parent commit unavailable")
	commits.failCommit, commits.failErr = commits.commitCalls+1, wantCommit
	supervisor, err = NewChildSupervisor(&childJoinStoreStub{found: true, batch: batch}, runtime, fixedRunClock{value: time.UnixMilli(200)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = supervisor.ProcessNext(t.Context()); !errors.Is(err, wantCommit) {
		t.Fatalf("commit error cause was lost: %v", err)
	}
}
