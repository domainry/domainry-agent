package execution

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type fixedRunClock struct{ value time.Time }

func (clock fixedRunClock) Now() time.Time { return clock.value }

type runtimeCommitStore struct {
	current     harness.CommittedState
	loadCalls   int
	commitCalls int
	err         error
	failCommit  int
	failErr     error
	prepared    map[harness.EffectID]harness.PreparedEffect
	lastRequest harness.CommitRequest
}

func (store *runtimeCommitStore) LoadCommittedState(_ context.Context, namespace, scope string, runID harness.RunID) (harness.CommittedState, bool, error) {
	store.loadCalls++
	if store.err != nil {
		return harness.CommittedState{}, false, store.err
	}
	if store.current.RunNamespace != namespace || store.current.ScopeKey != scope || store.current.State.RunID() != runID {
		return harness.CommittedState{}, false, nil
	}
	return store.current, true, nil
}

func TestRunRuntimeOpenCommittedUsesClaimedStateWithoutReload(t *testing.T) {
	state, err := harness.NewState(harness.RunID("claimed-run"))
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "worker-1", Token: 7}
	committed := harness.CommittedState{
		RunNamespace: "task", ScopeKey: "tenant-1", Revision: state.Sequence(), Fence: fence,
		Digest: harness.NewDigest([]byte("claimed")), MemoryRead: true, State: state,
	}
	store := &runtimeCommitStore{current: committed, prepared: make(map[harness.EffectID]harness.PreparedEffect)}
	runtime, err := NewRunRuntime(harness.NewStateMachineKernel(), runtimeTestRunStores(t, store), fixedRunClock{value: time.UnixMilli(100)})
	if err != nil {
		t.Fatal(err)
	}
	lease := RunLease{Namespace: committed.RunNamespace, ScopeKey: committed.ScopeKey, RunID: state.RunID(), Fence: fence}
	session, err := runtime.OpenCommitted(lease, committed, true)
	if err != nil {
		t.Fatal(err)
	}
	if store.loadCalls != 0 {
		t.Fatalf("OpenCommitted durable loads=%d want=0", store.loadCalls)
	}
	if session.lease != lease || !session.state.Equal(state) || !session.memoryRead {
		t.Fatalf("session did not preserve atomic claim state: %+v", session)
	}

	wrongFence := lease
	wrongFence.Fence.Token++
	if _, err = runtime.OpenCommitted(wrongFence, committed, true); !errors.Is(err, harness.ErrFenceRejected) {
		t.Fatalf("wrong fence error=%v want=%v", err, harness.ErrFenceRejected)
	}
	wrongRun := lease
	wrongRun.RunID = harness.RunID("other-run")
	if _, err = runtime.OpenCommitted(wrongRun, committed, true); !errors.Is(err, ErrRunLeaseInvalid) {
		t.Fatalf("wrong Run identity error=%v want=%v", err, ErrRunLeaseInvalid)
	}
	if store.loadCalls != 0 {
		t.Fatalf("rejected OpenCommitted durable loads=%d want=0", store.loadCalls)
	}
}

func (store *runtimeCommitStore) CommitDecision(_ context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	store.commitCalls++
	if store.failCommit == store.commitCalls {
		if store.failErr != nil {
			return harness.CommitReceipt{}, store.failErr
		}
		return harness.CommitReceipt{}, errors.New("injected commit failure")
	}
	if store.err != nil {
		return harness.CommitReceipt{}, store.err
	}
	if err := request.Validate(); err != nil {
		return harness.CommitReceipt{}, err
	}
	store.lastRequest = request
	if request.RunNamespace != store.current.RunNamespace || request.ScopeKey != store.current.ScopeKey || request.Fence != store.current.Fence || request.ExpectedRevision != store.current.Revision || !request.Decision.Transition.Before.Equal(store.current.State) {
		return harness.CommitReceipt{}, harness.ErrRevisionConflict
	}
	digest, err := request.Digest()
	if err != nil {
		return harness.CommitReceipt{}, err
	}
	store.current.Revision = request.Decision.Transition.After.Sequence()
	store.current.State = request.Decision.Transition.After.Clone()
	store.current.Digest = digest
	if store.prepared == nil {
		store.prepared = make(map[harness.EffectID]harness.PreparedEffect)
	}
	for _, prepared := range request.PreparedEffects {
		store.prepared[prepared.Request().ID] = prepared.Clone()
	}
	return harness.CommitReceipt{RunID: store.current.State.RunID(), Revision: store.current.Revision, Digest: digest}, nil
}

func (store *runtimeCommitStore) LoadPreparedEffects(_ context.Context, namespace, scope string, runID harness.RunID, effectIDs []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	if store.err != nil {
		return nil, store.err
	}
	if store.current.RunNamespace != namespace || store.current.ScopeKey != scope || store.current.State.RunID() != runID {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	records := make([]harnessports.PreparedEffectRecord, len(effectIDs))
	for index, effectID := range effectIDs {
		prepared, found := store.prepared[effectID]
		if !found {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		records[index] = harnessports.PreparedEffectRecord{Index: index, EffectID: effectID, Prepared: prepared.Clone()}
	}
	return records, nil
}

func runtimeTestRunStores(t *testing.T, store *runtimeCommitStore) harnessports.RunStores {
	t.Helper()
	stores, err := harnessports.NewRunStores(store, store)
	if err != nil {
		t.Fatal(err)
	}
	return stores
}

func newRuntimeTestSession(t *testing.T, runID string) (*RunSession, *runtimeCommitStore) {
	t.Helper()
	state, err := harness.NewState(harness.RunID(runID))
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "worker-1", Token: 1}
	store := &runtimeCommitStore{current: harness.CommittedState{
		RunNamespace: "conversation", ScopeKey: "scope-1", Revision: 0, Fence: fence,
		Digest: harness.NewDigest([]byte("initial")), State: state,
	}, prepared: make(map[harness.EffectID]harness.PreparedEffect)}
	runtime, err := NewRunRuntime(harness.NewStateMachineKernel(), runtimeTestRunStores(t, store), fixedRunClock{value: time.UnixMilli(100)})
	if err != nil {
		t.Fatal(err)
	}
	session, err := runtime.Open(t.Context(), RunLease{Namespace: "conversation", ScopeKey: "scope-1", RunID: state.RunID(), Fence: fence})
	if err != nil {
		t.Fatal(err)
	}
	return session, store
}

func reopenRuntimeTestSession(t *testing.T, store *runtimeCommitStore) *RunSession {
	t.Helper()
	runtime, err := NewRunRuntime(harness.NewStateMachineKernel(), runtimeTestRunStores(t, store), fixedRunClock{value: time.UnixMilli(200)})
	if err != nil {
		t.Fatal(err)
	}
	session, err := runtime.Open(t.Context(), RunLease{
		Namespace: store.current.RunNamespace, ScopeKey: store.current.ScopeKey,
		RunID: store.current.State.RunID(), Fence: store.current.Fence,
	})
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func runtimeTestInput(t *testing.T, contract string, value any) harness.InputSnapshot {
	t.Helper()
	snapshot, err := harness.FreezeInputSnapshot(contract, 1, value)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestRunRuntimeCommitsEffectCollectionsOncePerPhase(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, store := newRuntimeTestSession(t, fmt.Sprintf("run-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			ids := make([]harness.EffectID, size)
			settlements := make([]harness.EffectSettlement, size)
			for index := 0; index < size; index++ {
				ids[index] = harness.EffectID(fmt.Sprintf("effect-%03d", index))
				input := runtimeTestInput(t, "test.runtime-effect", map[string]any{"index": index})
				request := harness.EffectRequest{ID: ids[index], IdempotencyKey: fmt.Sprintf("effect:%03d", index), Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input}
				authorization := runtimeTestInput(t, "test.runtime-authorization", map[string]any{"index": index})
				plan := runtimeTestInput(t, "test.runtime-plan", map[string]any{"index": index})
				prepared[index], _ = harness.NewPreparedEffect(request, harness.NewDigest([]byte(fmt.Sprintf("descriptor-%d", index))), authorization, plan)
				result := runtimeTestInput(t, "test.runtime-result", map[string]any{"index": index})
				receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
				if receiptErr != nil {
					t.Fatal(receiptErr)
				}
				settlements[index] = harness.EffectSettlement{EffectID: ids[index], Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}
			}
			before := store.commitCalls
			if _, err := session.Dispatch(t.Context(), prepared, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			if calls := store.commitCalls - before; calls != 1 {
				t.Fatalf("dispatch commits=%d want=1", calls)
			}
			before = store.commitCalls
			if _, err := session.StartEffects(t.Context(), ids, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			if calls := store.commitCalls - before; calls != 1 {
				t.Fatalf("start commits=%d want=1", calls)
			}
			before = store.commitCalls
			if _, err := session.SettleEffects(t.Context(), settlements, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			if calls := store.commitCalls - before; calls != 1 {
				t.Fatalf("settle commits=%d want=1", calls)
			}
			if _, err := session.Complete(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			if session.State().Status() != harness.RunStateCompleted {
				t.Fatalf("status=%s", session.State().Status())
			}
		})
	}
}

func TestRunSessionSettlesEffectsAndCompletesInOneCommit(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-settle-complete")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	input := runtimeTestInput(t, "test.settle-complete", map[string]any{"ok": true})
	request := harness.EffectRequest{ID: "effect-1", IdempotencyKey: "effect:1", Kind: harness.EffectKindModel, HandlerKey: "model", HandlerVersion: "1", Input: input}
	prepared, err := harness.NewPreparedEffect(request, harness.NewDigest([]byte("model@1")), input, input)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.DispatchStarted(t.Context(), []harness.PreparedEffect{prepared}, DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	result := runtimeTestInput(t, "test.settle-complete-result", map[string]any{"answer": "ok"})
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
	if err != nil {
		t.Fatal(err)
	}
	before := store.commitCalls
	if _, err = session.SettleEffectsComplete(t.Context(), []harness.EffectSettlement{{EffectID: request.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}}, DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	if calls := store.commitCalls - before; calls != 1 {
		t.Fatalf("settle+complete commits=%d want=1", calls)
	}
	if session.State().Status() != harness.RunStateCompleted || store.lastRequest.Decision.Transition.Signal != harness.SignalKindEffectsSettledComplete {
		t.Fatalf("status=%s signal=%s", session.State().Status(), store.lastRequest.Decision.Transition.Signal)
	}
}

func TestRunSessionRecoversPreparedCollectionWithStableAssociation(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, _ := newRuntimeTestSession(t, fmt.Sprintf("run-recover-prepared-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			ids := make([]harness.EffectID, size)
			for index := range prepared {
				ids[index] = harness.EffectID(fmt.Sprintf("effect-%03d", index))
				input := runtimeTestInput(t, "test.recover-prepared", map[string]any{"index": index})
				request := harness.EffectRequest{ID: ids[index], IdempotencyKey: fmt.Sprintf("recover:%03d", index), Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input}
				var err error
				prepared[index], err = harness.NewPreparedEffect(request, harness.NewDigest([]byte("tool@1")), input, input)
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := session.Dispatch(t.Context(), prepared, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			recovered, err := session.LoadPreparedEffects(t.Context(), ids)
			if err != nil || len(recovered) != size {
				t.Fatalf("recovered=%d err=%v", len(recovered), err)
			}
			for index, record := range recovered {
				if record.Index != index || record.EffectID != ids[index] || !record.Prepared.Matches(prepared[index].Request()) {
					t.Fatalf("record %d=%+v", index, record)
				}
			}
		})
	}
}

func TestRunRuntimePreservesCommitAndContextErrors(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-error")
	want := errors.New("commit unavailable")
	store.err = want
	if _, err := session.Start(t.Context(), DecisionParticipants{}); !errors.Is(err, want) {
		t.Fatalf("commit cause was not preserved: %v", err)
	}
	store.err = nil
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := session.Start(ctx, DecisionParticipants{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("context cancellation was not preserved: %v", err)
	}
}

func TestRunSessionClampsExpiredRetryTimeAtCommitBoundary(t *testing.T) {
	session, _ := newRuntimeTestSession(t, "run-expired-retry-time")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	decision, err := session.ScheduleRetry(t.Context(), time.UnixMilli(50), DecisionParticipants{})
	if err != nil {
		t.Fatal(err)
	}
	if got := decision.Transition.After.RetryAtUnixMilli(); got != 101 {
		t.Fatalf("retry time=%d want=101", got)
	}
	if decision.Transition.After.Status() != harness.RunStateRetryScheduled {
		t.Fatalf("status=%s", decision.Transition.After.Status())
	}
}

func TestRunRuntimePersistsProtocolCorrectionBudgetAcrossReopen(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-protocol-correction")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	before := store.commitCalls
	if _, err := session.RecordProtocolCorrection(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	if store.commitCalls-before != 1 || session.State().ProtocolCorrections() != 1 {
		t.Fatalf("protocol correction commits=%d count=%d", store.commitCalls-before, session.State().ProtocolCorrections())
	}
	reopened, err := session.runtime.Open(t.Context(), session.lease)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.State().ProtocolCorrections() != 1 {
		t.Fatalf("reopened protocol correction count=%d", reopened.State().ProtocolCorrections())
	}
	if _, err = reopened.RecordProtocolCorrection(t.Context(), DecisionParticipants{}); !errors.Is(err, harness.ErrIllegalTransition) {
		t.Fatalf("reopened Run accepted a second protocol correction: %v", err)
	}
}
