package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

func TestDeferredEffectExecutionLeavesSingleContinuationUnsettled(t *testing.T) {
	cause := errors.New("nested confirmation is durably waiting")
	deferred, err := harnessports.NewDeferredEffectError(cause)
	if err != nil {
		t.Fatal(err)
	}
	got := deferredEffectExecutionError([]harnessports.EffectExecutionOutcome{{Index: 0, EffectID: "code", Err: deferred}})
	if !errors.Is(got, ErrEffectExecutionDeferred) || !errors.Is(got, cause) {
		t.Fatalf("deferred execution cause was lost: %v", got)
	}
	got = deferredEffectExecutionError([]harnessports.EffectExecutionOutcome{{Index: 0, EffectID: "code", Err: deferred}, {Index: 1, EffectID: "sibling"}})
	if !errors.Is(got, ErrEffectExecutionDeferred) || !errors.Is(got, ErrEffectRecoveryInvalid) {
		t.Fatalf("mixed deferred collection was accepted: %v", got)
	}
}

type recoveryDispatcherHandler struct {
	*batchDispatcherHandler
	reconcileCalls      int
	reconcileBatchCalls int
	reconcileErr        error
}

type inspectionDispatcherHandler struct {
	*batchDispatcherHandler
	inspectCalls      int
	inspectBatchCalls int
}

type compensationDispatcherHandler struct {
	*recoveryDispatcherHandler
	compensateCalls      int
	compensateBatchCalls int
}

type uncertainReceiptHandler struct {
	descriptor harnessports.EffectDescriptor
	cause      error
}

type cancellationDispatcherHandler struct {
	descriptor harnessports.EffectDescriptor
	cancel     context.CancelCauseFunc
	cause      error
}

func (handler *cancellationDispatcherHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *cancellationDispatcherHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}

func (handler *cancellationDispatcherHandler) Execute(ctx context.Context, _ harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.cancel(handler.cause)
	<-ctx.Done()
	return harnessports.EffectResult{}, ctx.Err()
}

func (handler *uncertainReceiptHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *uncertainReceiptHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}

func (handler *uncertainReceiptHandler) Execute(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	failure, err := harness.NewEffectFailure(harness.FailureClassUncertain, "provider_result_unknown")
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	receipt, err := harness.FreezeInputSnapshot("test.uncertain-receipt", 1, map[string]any{"effect_id": effect.Request().ID})
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	result, err := harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
		Outcome: harness.EffectOutcomeUncertain, Receipt: receipt, Failure: &failure,
		ProviderOperation: "provider-operation-1", IdempotencyReceipt: "provider-attempt-1",
	})
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	classified, err := harnessports.NewClassifiedEffectError(harness.EffectOutcomeUncertain, failure, handler.cause)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	return result, classified
}

func (handler *uncertainReceiptHandler) Reconcile(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	return dispatcherEffectResult(effect.Request())
}

func (handler *compensationDispatcherHandler) Compensate(_ context.Context, effect harness.PreparedEffect, original harnessports.EffectResult) (harnessports.EffectResult, error) {
	handler.compensateCalls++
	if original.ProviderOperationID() == "" || original.IdempotencyReceipt() == "" {
		return harnessports.EffectResult{}, errors.New("original compensation receipt missing")
	}
	return dispatcherEffectResult(effect.Request())
}

func (handler *compensationDispatcherHandler) CompensateBatch(_ context.Context, values []harnessports.EffectCompensation) ([]harnessports.EffectExecutionOutcome, error) {
	handler.compensateBatchCalls++
	outcomes := make([]harnessports.EffectExecutionOutcome, len(values))
	for index, value := range values {
		if value.Original().ProviderOperationID() == "" || value.Original().IdempotencyReceipt() == "" {
			return nil, errors.New("original compensation receipt missing")
		}
		request := value.Prepared().Request()
		result, err := dispatcherEffectResult(request)
		if err != nil {
			return nil, err
		}
		outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: request.ID, Result: result}
	}
	return outcomes, nil
}

func (handler *inspectionDispatcherHandler) Inspect(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.inspectCalls++
	return dispatcherEffectResult(effect.Request())
}

func (handler *inspectionDispatcherHandler) InspectBatch(_ context.Context, effects []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	handler.inspectBatchCalls++
	outcomes := make([]harnessports.EffectExecutionOutcome, len(effects))
	for index, effect := range effects {
		request := effect.Request()
		result, err := dispatcherEffectResult(request)
		if err != nil {
			return nil, err
		}
		outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: request.ID, Result: result}
	}
	return outcomes, nil
}

func (handler *recoveryDispatcherHandler) Reconcile(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.reconcileCalls++
	if handler.reconcileErr != nil {
		return harnessports.EffectResult{}, handler.reconcileErr
	}
	return dispatcherEffectResult(effect.Request())
}

func (handler *recoveryDispatcherHandler) ReconcileBatch(_ context.Context, effects []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	handler.reconcileBatchCalls++
	outcomes := make([]harnessports.EffectExecutionOutcome, len(effects))
	for index, effect := range effects {
		request := effect.Request()
		if handler.reconcileErr != nil {
			outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: request.ID, Err: handler.reconcileErr}
			continue
		}
		result, err := dispatcherEffectResult(request)
		if err != nil {
			return nil, err
		}
		outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: request.ID, Result: result}
	}
	return outcomes, nil
}

func recoveryDispatcherDescriptor(t *testing.T, key string) harnessports.EffectDescriptor {
	t.Helper()
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourceClass: "fixture",
		Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyReconcile,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true, SupportsBatchPrepare: true, SupportsBatchExecute: true, SupportsBatchReconcile: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func readRecoveryDispatcherDescriptor(t *testing.T, key string) harnessports.EffectDescriptor {
	t.Helper()
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourceClass: "fixture",
		Mutability: harnessports.EffectMutabilityRead, Idempotency: harnessports.EffectIdempotencyKey,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationCooperative, Timeout: harnessports.EffectTimeoutCooperative,
		SupportsReconcile: true, SupportsBatchPrepare: true, SupportsBatchExecute: true, SupportsBatchReconcile: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func inspectionDispatcherDescriptor(t *testing.T, key string) harnessports.EffectDescriptor {
	t.Helper()
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourceClass: "fixture",
		Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyKey,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsInspect: true, SupportsBatchPrepare: true, SupportsBatchExecute: true, SupportsBatchInspect: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func compensationDispatcherDescriptor(t *testing.T, key string) harnessports.EffectDescriptor {
	t.Helper()
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourceClass: "fixture",
		Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyReconcile,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true, SupportsCompensate: true, SupportsBatchPrepare: true, SupportsBatchExecute: true,
		SupportsBatchReconcile: true, SupportsBatchCompensate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func newEffectRuntimeTest(t *testing.T, handler harnessports.EffectHandler) *EffectRuntime {
	t.Helper()
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := NewEffectRuntime(dispatcher, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func TestEffectRuntimeCrashPointRecoveryMatrixUsesReceiptsWithoutRepeatingBatchExecution(t *testing.T) {
	const size = 10
	type fixture struct {
		session  *RunSession
		store    *runtimeCommitStore
		handler  *recoveryDispatcherHandler
		runtime  *EffectRuntime
		requests []harness.EffectRequest
	}
	newFixture := func(t *testing.T, name string) fixture {
		t.Helper()
		session, store := newRuntimeTestSession(t, "run-crash-matrix-"+name)
		if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
		base := &batchDispatcherHandler{descriptor: recoveryDispatcherDescriptor(t, "crash-matrix-"+name), failIndex: -1, executeFailIndex: -1}
		handler := &recoveryDispatcherHandler{batchDispatcherHandler: base}
		requests := make([]harness.EffectRequest, size)
		for index := range requests {
			requests[index] = dispatcherRequest(t, index, "crash-matrix-"+name)
		}
		return fixture{session: session, store: store, handler: handler, runtime: newEffectRuntimeTest(t, handler), requests: requests}
	}
	prepare := func(t *testing.T, value fixture) ([]harness.PreparedEffect, []harness.EffectID) {
		t.Helper()
		outcomes, err := value.runtime.dispatcher.PrepareBatch(t.Context(), value.requests)
		if err != nil {
			t.Fatal(err)
		}
		prepared := make([]harness.PreparedEffect, len(outcomes))
		ids := make([]harness.EffectID, len(outcomes))
		for index, outcome := range outcomes {
			if outcome.Err != nil {
				t.Fatal(outcome.Err)
			}
			prepared[index], ids[index] = outcome.Prepared, outcome.EffectID
		}
		return prepared, ids
	}

	t.Run("before_commit", func(t *testing.T) {
		value := newFixture(t, "before-commit")
		crash := errors.New("crash before prepared Effect commit")
		value.store.failCommit, value.store.failErr = value.store.commitCalls+1, crash
		if _, err := value.runtime.RunBatch(t.Context(), value.session, value.requests, EffectDecisionParticipants{}); !errors.Is(err, crash) {
			t.Fatalf("dispatch crash error=%v", err)
		}
		if len(value.session.State().Effects()) != 0 || value.handler.executeCalls != 0 || value.handler.executeBatchCalls != 0 {
			t.Fatal("external Effect ran before its prepared collection committed")
		}
		value.store.failCommit, value.store.failErr = 0, nil
		if _, err := value.runtime.RunBatch(t.Context(), reopenRuntimeTestSession(t, value.store), value.requests, EffectDecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
		if value.handler.executeBatchCalls != 1 || value.handler.reconcileBatchCalls != 0 {
			t.Fatalf("retry execute=%d reconcile=%d", value.handler.executeBatchCalls, value.handler.reconcileBatchCalls)
		}
	})

	t.Run("during_external_call", func(t *testing.T) {
		value := newFixture(t, "during-call")
		prepared, ids := prepare(t, value)
		if _, err := value.session.Dispatch(t.Context(), prepared, DecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
		if _, err := value.session.StartEffects(t.Context(), ids, DecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
		if _, err := value.runtime.RunBatch(t.Context(), reopenRuntimeTestSession(t, value.store), value.requests, EffectDecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
		if value.handler.executeCalls != 0 || value.handler.executeBatchCalls != 0 || value.handler.reconcileBatchCalls != 1 {
			t.Fatalf("recovery execute=%d/%d reconcile=%d", value.handler.executeCalls, value.handler.executeBatchCalls, value.handler.reconcileBatchCalls)
		}
	})

	t.Run("before_receipt_commit", func(t *testing.T) {
		value := newFixture(t, "before-receipt")
		crash := errors.New("crash before receipt commit")
		value.store.failCommit, value.store.failErr = value.store.commitCalls+2, crash
		if _, err := value.runtime.RunBatch(t.Context(), value.session, value.requests, EffectDecisionParticipants{}); !errors.Is(err, crash) {
			t.Fatalf("settlement crash error=%v", err)
		}
		if value.handler.executeBatchCalls != 1 || value.session.State().Effects()[0].State() != harness.EffectStateExecuting {
			t.Fatalf("pre-receipt execute=%d state=%s", value.handler.executeBatchCalls, value.session.State().Effects()[0].State())
		}
		value.store.failCommit, value.store.failErr = 0, nil
		if _, err := value.runtime.RunBatch(t.Context(), reopenRuntimeTestSession(t, value.store), value.requests, EffectDecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
		if value.handler.executeBatchCalls != 1 || value.handler.reconcileBatchCalls != 1 {
			t.Fatalf("receipt recovery repeated execution: execute=%d reconcile=%d", value.handler.executeBatchCalls, value.handler.reconcileBatchCalls)
		}
	})

	t.Run("after_receipt_commit", func(t *testing.T) {
		value := newFixture(t, "after-receipt")
		if _, err := value.runtime.RunBatch(t.Context(), value.session, value.requests, EffectDecisionParticipants{}); err != nil {
			t.Fatal(err)
		}
		if _, err := value.runtime.RunBatch(t.Context(), reopenRuntimeTestSession(t, value.store), value.requests, EffectDecisionParticipants{}); !errors.Is(err, ErrEffectAlreadySettled) {
			t.Fatalf("settled recovery error=%v", err)
		}
		if value.handler.executeBatchCalls != 1 || value.handler.reconcileBatchCalls != 0 {
			t.Fatalf("settled receipt repeated work: execute=%d reconcile=%d", value.handler.executeBatchCalls, value.handler.reconcileBatchCalls)
		}
	})
}

func TestEffectRuntimePersistsBeforeTrueBatchExecutionAndSettlesOnce(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, store := newRuntimeTestSession(t, fmt.Sprintf("run-effect-runtime-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "runtime-tool", true), failIndex: -1, executeFailIndex: -1}
			runtime := newEffectRuntimeTest(t, handler)
			requests := make([]harness.EffectRequest, size)
			for index := range requests {
				requests[index] = dispatcherRequest(t, index, "runtime-tool")
			}
			before := store.commitCalls
			run, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{})
			if err != nil {
				t.Fatal(err)
			}
			if calls := store.commitCalls - before; calls != 2 {
				t.Fatalf("Effect lifecycle commits=%d want=2", calls)
			}
			if len(run.PreparationOutcomes()) != size || len(run.ExecutionOutcomes()) != size || len(run.Settlements()) != size {
				t.Fatalf("run collection sizes prepare=%d execute=%d settle=%d", len(run.PreparationOutcomes()), len(run.ExecutionOutcomes()), len(run.Settlements()))
			}
			if size == 1 {
				if handler.prepareCalls != 1 || handler.executeCalls != 1 || handler.prepareBatchCalls != 0 || handler.executeBatchCalls != 0 {
					t.Fatalf("single Handler calls=%+v", handler)
				}
			} else if handler.prepareCalls != 0 || handler.executeCalls != 0 || handler.prepareBatchCalls != 1 || handler.executeBatchCalls != 1 {
				t.Fatalf("batch Handler calls=%+v", handler)
			}
			for _, effect := range session.State().Effects() {
				if effect.State() != harness.EffectStateSucceeded {
					t.Fatalf("Effect %s state=%s", effect.ID(), effect.State())
				}
			}
		})
	}
}

func TestEffectRuntimeDoesNotDispatchPartialPreparation(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-effect-prepare-failure")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "prepare-failure", true), failIndex: 1, executeFailIndex: -1}
	runtime := newEffectRuntimeTest(t, handler)
	requests := []harness.EffectRequest{dispatcherRequest(t, 0, "prepare-failure"), dispatcherRequest(t, 1, "prepare-failure"), dispatcherRequest(t, 2, "prepare-failure")}
	before := store.commitCalls
	run, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{})
	if !errors.Is(err, ErrEffectPreparationFailed) || !containsErrorText(err, "item preparation denied") {
		t.Fatalf("preparation error=%v", err)
	}
	if calls := store.commitCalls - before; calls != 0 || len(session.State().Effects()) != 0 || len(run.PreparationOutcomes()) != 3 {
		t.Fatalf("partial preparation committed calls=%d effects=%d outcomes=%d", calls, len(session.State().Effects()), len(run.PreparationOutcomes()))
	}
}

func TestEffectRuntimeSettlesItemErrorsAndReturnsOriginalCause(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-effect-execute-failure")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "execute-failure", true), failIndex: -1, executeFailIndex: 1}
	runtime := newEffectRuntimeTest(t, handler)
	requests := []harness.EffectRequest{dispatcherRequest(t, 0, "execute-failure"), dispatcherRequest(t, 1, "execute-failure"), dispatcherRequest(t, 2, "execute-failure")}
	before := store.commitCalls
	run, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{})
	if !errors.Is(err, ErrEffectExecutionFailed) || !containsErrorText(err, "item execution unavailable") {
		t.Fatalf("execution error=%v", err)
	}
	if calls := store.commitCalls - before; calls != 2 || len(run.Settlements()) != 3 {
		t.Fatalf("execution commits=%d settlements=%d", calls, len(run.Settlements()))
	}
	effects := session.State().Effects()
	if effects[0].State() != harness.EffectStateSucceeded || effects[1].State() != harness.EffectStateFailed || effects[2].State() != harness.EffectStateSucceeded || effects[1].Failure() == nil || effects[1].Failure().Class() != harness.FailureClassInternal {
		t.Fatalf("settled Effects=%+v", effects)
	}
}

func TestEffectRuntimePreservesUncertainReceiptBesideOriginalError(t *testing.T) {
	session, _ := newRuntimeTestSession(t, "run-effect-uncertain-receipt")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindModel, HandlerKey: "uncertain-provider", Version: "1", ResourceClass: "provider",
		Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyReconcile,
		CommitPoint: "provider_request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	cause := errors.New("provider response was lost after acceptance")
	runtime := newEffectRuntimeTest(t, &uncertainReceiptHandler{descriptor: descriptor, cause: cause})
	request := dispatcherRequest(t, 0, "uncertain-provider")
	request.Kind = harness.EffectKindModel
	run, err := runtime.RunBatch(t.Context(), session, []harness.EffectRequest{request}, EffectDecisionParticipants{})
	if !errors.Is(err, ErrEffectExecutionFailed) || !errors.Is(err, cause) {
		t.Fatalf("uncertain execution error=%v", err)
	}
	if len(run.ExecutionOutcomes()) != 1 || !run.ExecutionOutcomes()[0].Result.Valid() {
		t.Fatalf("uncertain execution outcome=%+v", run.ExecutionOutcomes())
	}
	effects := session.State().Effects()
	if len(effects) != 1 || effects[0].State() != harness.EffectStateUncertain || effects[0].Failure() == nil || effects[0].Failure().Class() != harness.FailureClassUncertain {
		t.Fatalf("uncertain effect state=%+v", effects)
	}
	receipt := effects[0].Receipt()
	if receipt == nil || receipt.ProviderOperationID() != "provider-operation-1" || receipt.IdempotencyReceipt() != "provider-attempt-1" {
		t.Fatalf("uncertain receipt=%+v", receipt)
	}
}

func TestEffectRuntimeRecoversPreparedCollectionWithoutRepeatingPrepare(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, store := newRuntimeTestSession(t, fmt.Sprintf("run-effect-prepared-recovery-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			base := &batchDispatcherHandler{descriptor: recoveryDispatcherDescriptor(t, "prepared-recovery"), failIndex: -1, executeFailIndex: -1}
			handler := &recoveryDispatcherHandler{batchDispatcherHandler: base}
			runtime := newEffectRuntimeTest(t, handler)
			requests := make([]harness.EffectRequest, size)
			for index := range requests {
				requests[index] = dispatcherRequest(t, index, "prepared-recovery")
			}
			preparation, err := runtime.dispatcher.PrepareBatch(t.Context(), requests)
			if err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			for index := range preparation {
				prepared[index] = preparation[index].Prepared
			}
			if _, err = session.Dispatch(t.Context(), prepared, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			beforeCommits := store.commitCalls
			beforePrepare, beforePrepareBatch := handler.prepareCalls, handler.prepareBatchCalls
			run, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{})
			if err != nil {
				t.Fatal(err)
			}
			if store.commitCalls-beforeCommits != 2 || handler.prepareCalls != beforePrepare || handler.prepareBatchCalls != beforePrepareBatch || len(run.ExecutionOutcomes()) != size {
				t.Fatalf("prepared recovery commits=%d prepare=%d/%d batch_prepare=%d/%d outcomes=%d", store.commitCalls-beforeCommits, beforePrepare, handler.prepareCalls, beforePrepareBatch, handler.prepareBatchCalls, len(run.ExecutionOutcomes()))
			}
			if size == 1 && handler.executeCalls != 1 || size > 1 && handler.executeBatchCalls != 1 {
				t.Fatalf("prepared recovery execute calls single=%d batch=%d", handler.executeCalls, handler.executeBatchCalls)
			}
		})
	}
}

func TestEffectRuntimeReconcilesExecutingCollectionWithoutRepeatingExecution(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, store := newRuntimeTestSession(t, fmt.Sprintf("run-effect-executing-recovery-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			base := &batchDispatcherHandler{descriptor: recoveryDispatcherDescriptor(t, "executing-recovery"), failIndex: -1, executeFailIndex: -1}
			handler := &recoveryDispatcherHandler{batchDispatcherHandler: base}
			runtime := newEffectRuntimeTest(t, handler)
			requests := make([]harness.EffectRequest, size)
			for index := range requests {
				requests[index] = dispatcherRequest(t, index, "executing-recovery")
			}
			preparation, err := runtime.dispatcher.PrepareBatch(t.Context(), requests)
			if err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			ids := make([]harness.EffectID, size)
			for index := range preparation {
				prepared[index], ids[index] = preparation[index].Prepared, requests[index].ID
			}
			if _, err = session.Dispatch(t.Context(), prepared, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			if _, err = session.StartEffects(t.Context(), ids, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			beforeCommits := store.commitCalls
			beforePrepare, beforePrepareBatch := handler.prepareCalls, handler.prepareBatchCalls
			run, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{})
			if err != nil {
				t.Fatal(err)
			}
			if store.commitCalls-beforeCommits != 1 || handler.prepareCalls != beforePrepare || handler.prepareBatchCalls != beforePrepareBatch || handler.executeCalls != 0 || handler.executeBatchCalls != 0 || len(run.Settlements()) != size {
				t.Fatalf("executing recovery commits=%d prepare=%d/%d batch_prepare=%d/%d execute=%d batch_execute=%d settlements=%d", store.commitCalls-beforeCommits, beforePrepare, handler.prepareCalls, beforePrepareBatch, handler.prepareBatchCalls, handler.executeCalls, handler.executeBatchCalls, len(run.Settlements()))
			}
			if size == 1 && handler.reconcileCalls != 1 || size > 1 && handler.reconcileBatchCalls != 1 {
				t.Fatalf("reconcile calls single=%d batch=%d", handler.reconcileCalls, handler.reconcileBatchCalls)
			}
			for _, effect := range session.State().Effects() {
				if effect.State() != harness.EffectStateSucceeded {
					t.Fatalf("recovered Effect %q state=%s", effect.ID(), effect.State())
				}
				receipt := effect.Receipt()
				if receipt == nil || receipt.ProviderOperationID() != "operation-"+string(effect.ID()) || receipt.IdempotencyReceipt() != "receipt-"+string(effect.ID()) || receipt.ExternalVersion() != "version-1" || receipt.Usage() == nil {
					t.Fatalf("recovered Effect %q receipt=%+v", effect.ID(), receipt)
				}
			}
		})
	}
}

func TestEffectRuntimePrefersTrueBatchInspectionDuringRecovery(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, store := newRuntimeTestSession(t, fmt.Sprintf("run-effect-inspection-recovery-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			base := &batchDispatcherHandler{descriptor: inspectionDispatcherDescriptor(t, "inspection-recovery"), failIndex: -1, executeFailIndex: -1}
			handler := &inspectionDispatcherHandler{batchDispatcherHandler: base}
			runtime := newEffectRuntimeTest(t, handler)
			requests := make([]harness.EffectRequest, size)
			prepared := make([]harness.PreparedEffect, size)
			ids := make([]harness.EffectID, size)
			for index := range requests {
				requests[index] = dispatcherRequest(t, index, "inspection-recovery")
				var err error
				prepared[index], err = dispatcherPreparedEffect(requests[index], base.descriptor)
				if err != nil {
					t.Fatal(err)
				}
				ids[index] = requests[index].ID
			}
			if _, err := session.Dispatch(t.Context(), prepared, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			if _, err := session.StartEffects(t.Context(), ids, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			beforeCommits := store.commitCalls
			run, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{})
			if err != nil {
				t.Fatal(err)
			}
			if store.commitCalls-beforeCommits != 1 || len(run.Settlements()) != size || handler.executeCalls != 0 || handler.executeBatchCalls != 0 {
				t.Fatalf("inspection recovery commits=%d settlements=%d execute=%d batch_execute=%d", store.commitCalls-beforeCommits, len(run.Settlements()), handler.executeCalls, handler.executeBatchCalls)
			}
			if size == 1 && (handler.inspectCalls != 1 || handler.inspectBatchCalls != 0) || size > 1 && (handler.inspectCalls != 0 || handler.inspectBatchCalls != 1) {
				t.Fatalf("inspection calls single=%d batch=%d", handler.inspectCalls, handler.inspectBatchCalls)
			}
		})
	}
}

func TestEffectRuntimeExecutesCompensationAsIndependentTrueBatchEffects(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, store := newRuntimeTestSession(t, fmt.Sprintf("run-effect-compensation-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			base := &batchDispatcherHandler{descriptor: compensationDispatcherDescriptor(t, "compensation"), failIndex: -1, executeFailIndex: -1}
			recovery := &recoveryDispatcherHandler{batchDispatcherHandler: base}
			handler := &compensationDispatcherHandler{recoveryDispatcherHandler: recovery}
			runtime := newEffectRuntimeTest(t, handler)
			originals := make([]harness.EffectRequest, size)
			for index := range originals {
				originals[index] = dispatcherRequest(t, index, "compensation")
			}
			if _, err := runtime.RunBatch(t.Context(), session, originals, EffectDecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			beforeCommits, beforeExecute, beforeBatchExecute := store.commitCalls, handler.executeCalls, handler.executeBatchCalls
			compensations := make([]harness.EffectRequest, size)
			for index, original := range originals {
				compensations[index] = dispatcherRequest(t, index, "compensation")
				compensations[index].ID = harness.EffectID(fmt.Sprintf("compensation-%03d", index))
				compensations[index].IdempotencyKey = fmt.Sprintf("compensation:%03d", index)
				compensations[index].Compensates = original.ID
			}
			run, err := runtime.RunBatch(t.Context(), session, compensations, EffectDecisionParticipants{})
			if err != nil {
				t.Fatal(err)
			}
			if store.commitCalls-beforeCommits != 2 || len(run.Settlements()) != size || handler.executeCalls != beforeExecute || handler.executeBatchCalls != beforeBatchExecute {
				t.Fatalf("compensation commits=%d settlements=%d execute=%d/%d batch_execute=%d/%d", store.commitCalls-beforeCommits, len(run.Settlements()), beforeExecute, handler.executeCalls, beforeBatchExecute, handler.executeBatchCalls)
			}
			if size == 1 && (handler.compensateCalls != 1 || handler.compensateBatchCalls != 0) || size > 1 && (handler.compensateCalls != 0 || handler.compensateBatchCalls != 1) {
				t.Fatalf("compensation calls single=%d batch=%d", handler.compensateCalls, handler.compensateBatchCalls)
			}
			effects := session.State().Effects()
			for index := size; index < len(effects); index++ {
				if effects[index].State() != harness.EffectStateCompensated || effects[index].Receipt() == nil {
					t.Fatalf("compensation Effect %q state=%s receipt=%+v", effects[index].ID(), effects[index].State(), effects[index].Receipt())
				}
			}
		})
	}
}

func TestEffectRuntimeRecoversCompensatingCollectionWithoutRepeatingCompensation(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			session, store := newRuntimeTestSession(t, fmt.Sprintf("run-effect-compensation-recovery-%d", size))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			base := &batchDispatcherHandler{descriptor: compensationDispatcherDescriptor(t, "compensation-recovery"), failIndex: -1, executeFailIndex: -1}
			recovery := &recoveryDispatcherHandler{batchDispatcherHandler: base}
			handler := &compensationDispatcherHandler{recoveryDispatcherHandler: recovery}
			runtime := newEffectRuntimeTest(t, handler)
			originals := make([]harness.EffectRequest, size)
			for index := range originals {
				originals[index] = dispatcherRequest(t, index, "compensation-recovery")
			}
			if _, err := runtime.RunBatch(t.Context(), session, originals, EffectDecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			compensations := make([]harness.EffectRequest, size)
			for index, original := range originals {
				compensations[index] = dispatcherRequest(t, index, "compensation-recovery")
				compensations[index].ID = harness.EffectID(fmt.Sprintf("recover-compensation-%03d", index))
				compensations[index].IdempotencyKey = fmt.Sprintf("recover-compensation:%03d", index)
				compensations[index].Compensates = original.ID
			}
			preparation, err := runtime.dispatcher.PrepareBatch(t.Context(), compensations)
			if err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			ids := make([]harness.EffectID, size)
			for index, outcome := range preparation {
				if outcome.Err != nil {
					t.Fatal(outcome.Err)
				}
				prepared[index], ids[index] = outcome.Prepared, compensations[index].ID
			}
			if _, err = session.Dispatch(t.Context(), prepared, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			if _, err = session.StartEffects(t.Context(), ids, DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			beforeCommits := store.commitCalls
			run, err := runtime.RunBatch(t.Context(), session, compensations, EffectDecisionParticipants{})
			if err != nil {
				t.Fatal(err)
			}
			if store.commitCalls-beforeCommits != 1 || len(run.Settlements()) != size || handler.compensateCalls != 0 || handler.compensateBatchCalls != 0 {
				t.Fatalf("compensation recovery commits=%d settlements=%d compensate=%d batch_compensate=%d", store.commitCalls-beforeCommits, len(run.Settlements()), handler.compensateCalls, handler.compensateBatchCalls)
			}
			if size == 1 && handler.reconcileCalls != 1 || size > 1 && handler.reconcileBatchCalls != 1 {
				t.Fatalf("compensation recovery reconcile=%d batch=%d", handler.reconcileCalls, handler.reconcileBatchCalls)
			}
		})
	}
}

func TestEffectRuntimeDoesNotRepeatSettledCollection(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-effect-settled-recovery")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "settled-recovery", true), failIndex: -1, executeFailIndex: -1}
	runtime := newEffectRuntimeTest(t, handler)
	requests := []harness.EffectRequest{dispatcherRequest(t, 0, "settled-recovery")}
	if _, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	beforeCommits, beforePrepare, beforeExecute := store.commitCalls, handler.prepareCalls, handler.executeCalls
	if _, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{}); !errors.Is(err, ErrEffectAlreadySettled) {
		t.Fatalf("settled replay error=%v", err)
	}
	if store.commitCalls != beforeCommits || handler.prepareCalls != beforePrepare || handler.executeCalls != beforeExecute {
		t.Fatalf("settled replay repeated work commits=%d/%d prepare=%d/%d execute=%d/%d", beforeCommits, store.commitCalls, beforePrepare, handler.prepareCalls, beforeExecute, handler.executeCalls)
	}
}

func TestEffectRuntimePreservesExecutingStateWhenReconciliationFails(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-effect-reconcile-failure")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	want := errors.New("reconciliation backend unavailable")
	base := &batchDispatcherHandler{descriptor: recoveryDispatcherDescriptor(t, "reconcile-failure"), failIndex: -1, executeFailIndex: -1}
	handler := &recoveryDispatcherHandler{batchDispatcherHandler: base, reconcileErr: want}
	runtime := newEffectRuntimeTest(t, handler)
	request := dispatcherRequest(t, 0, "reconcile-failure")
	prepared, err := dispatcherPreparedEffect(request, base.descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Dispatch(t.Context(), []harness.PreparedEffect{prepared}, DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	if _, err = session.StartEffects(t.Context(), []harness.EffectID{request.ID}, DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	before := store.commitCalls
	if _, err = runtime.RunBatch(t.Context(), session, []harness.EffectRequest{request}, EffectDecisionParticipants{}); !errors.Is(err, want) {
		t.Fatalf("reconciliation error=%v", err)
	}
	if store.commitCalls != before || session.State().Effects()[0].State() != harness.EffectStateExecuting {
		t.Fatalf("failed reconciliation committed state calls=%d/%d state=%s", before, store.commitCalls, session.State().Effects()[0].State())
	}
}

func TestEffectRuntimeSettlesConclusiveReadReconciliationFailure(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-effect-read-reconcile-failure")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	want := errors.New("current authorization denied")
	base := &batchDispatcherHandler{descriptor: readRecoveryDispatcherDescriptor(t, "read-reconcile-failure"), failIndex: -1, executeFailIndex: -1}
	handler := &recoveryDispatcherHandler{batchDispatcherHandler: base, reconcileErr: want}
	runtime := newEffectRuntimeTest(t, handler)
	request := dispatcherRequest(t, 0, "read-reconcile-failure")
	prepared, err := dispatcherPreparedEffect(request, base.descriptor)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = session.Dispatch(t.Context(), []harness.PreparedEffect{prepared}, DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	if _, err = session.StartEffects(t.Context(), []harness.EffectID{request.ID}, DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	before := store.commitCalls
	run, err := runtime.RunBatch(t.Context(), session, []harness.EffectRequest{request}, EffectDecisionParticipants{})
	if !errors.Is(err, ErrEffectExecutionFailed) || !errors.Is(err, want) {
		t.Fatalf("read reconciliation error=%v", err)
	}
	if store.commitCalls-before != 1 || len(run.Settlements()) != 1 || session.State().Effects()[0].State() != harness.EffectStateFailed {
		t.Fatalf("read reconciliation commits=%d settlements=%d state=%s", store.commitCalls-before, len(run.Settlements()), session.State().Effects()[0].State())
	}
}

func TestEffectRuntimeDistinguishesOwnerShutdownFromDurableCancellation(t *testing.T) {
	for name, fixture := range map[string]struct {
		cause     error
		wantState harness.EffectState
	}{
		"owner shutdown remains recoverable": {cause: nil, wantState: harness.EffectStateExecuting},
		"explicit run control is settled":    {cause: errors.New("user requested cancellation"), wantState: harness.EffectStateCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			session, store := newRuntimeTestSession(t, "run-effect-cancellation-boundary-"+strings.ReplaceAll(name, " ", "-"))
			if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			handler := &cancellationDispatcherHandler{
				descriptor: dispatcherDescriptor(t, "cancellation-boundary-"+strings.ReplaceAll(name, " ", "-"), false),
				cancel:     cancel, cause: fixture.cause,
			}
			runtime := newEffectRuntimeTest(t, handler)
			before := store.commitCalls
			run, err := runtime.RunBatch(ctx, session, []harness.EffectRequest{dispatcherRequest(t, 0, handler.descriptor.HandlerKey())}, EffectDecisionParticipants{})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("cancellation error=%v", err)
			}
			effects := session.State().Effects()
			if len(effects) != 1 || effects[0].State() != fixture.wantState {
				t.Fatalf("Effect state=%+v want=%s", effects, fixture.wantState)
			}
			commits := store.commitCalls - before
			if fixture.wantState == harness.EffectStateExecuting {
				if commits != 1 || len(run.Settlements()) != 0 {
					t.Fatalf("shutdown commits=%d settlements=%d", commits, len(run.Settlements()))
				}
				return
			}
			if commits != 2 || len(run.Settlements()) != 1 || !errors.Is(err, ErrEffectExecutionFailed) {
				t.Fatalf("business cancellation commits=%d settlements=%d err=%v", commits, len(run.Settlements()), err)
			}
		})
	}
}

func TestEffectRuntimeClassifiesInterruptionsFromFrozenDescriptorPolicy(t *testing.T) {
	read := dispatcherDescriptor(t, "read-policy", false)
	write := recoveryDispatcherDescriptor(t, "write-policy")
	provenFailure, err := harness.NewEffectFailure(harness.FailureClassAuthorization, "effect_authorization_denied")
	if err != nil {
		t.Fatal(err)
	}
	classified, err := harnessports.NewClassifiedEffectError(harness.EffectOutcomeFailed, provenFailure, errors.New("authorization backend denied Effect"))
	if err != nil {
		t.Fatal(err)
	}
	for name, fixture := range map[string]struct {
		cause       error
		descriptor  harnessports.EffectDescriptor
		outcome     harness.EffectOutcome
		failureType harness.FailureClass
		code        string
	}{
		"write deadline is uncertain":        {context.DeadlineExceeded, write, harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_unknown"},
		"write cancellation is uncertain":    {context.Canceled, write, harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_unknown"},
		"write unclassified is uncertain":    {errors.New("connection reset"), write, harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_unknown"},
		"write invalid receipt is uncertain": {ErrEffectBatchResultInvalid, write, harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_invalid"},
		"read deadline is cancelled":         {context.DeadlineExceeded, read, harness.EffectOutcomeCancelled, harness.FailureClassDeadline, "effect_deadline_exceeded"},
		"read cancellation is cancelled":     {context.Canceled, read, harness.EffectOutcomeCancelled, harness.FailureClassCanceled, "effect_cancelled"},
		"read unclassified is failed":        {errors.New("decode failed"), read, harness.EffectOutcomeFailed, harness.FailureClassInternal, "effect_handler_failed"},
		"unsupported batch never invoked":    {ErrEffectBatchUnsupported, write, harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "effect_handler_contract_invalid"},
		"classified precommit is preserved":  {classified, write, harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "effect_authorization_denied"},
	} {
		t.Run(name, func(t *testing.T) {
			outcome, failure, classifyErr := runtimeFailureSettlement(fixture.cause, fixture.descriptor)
			if classifyErr != nil || failure == nil || outcome != fixture.outcome || failure.Class() != fixture.failureType || failure.Code() != fixture.code {
				t.Fatalf("classification outcome=%s failure=%+v err=%v", outcome, failure, classifyErr)
			}
		})
	}
}

func TestEffectRuntimeSettlesConfirmedBatchReceiptsBeforeReturningMethodDiagnostic(t *testing.T) {
	session, _ := newRuntimeTestSession(t, "run-partial-batch-diagnostic")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	want := errors.New("batch transport closed after receipts")
	base := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "partial-batch", true), failIndex: -1, executeFailIndex: -1}
	handler := &partialDiagnosticBatchHandler{batchDispatcherHandler: base, methodErr: want}
	runtime := newEffectRuntimeTest(t, handler)
	requests := make([]harness.EffectRequest, 10)
	for index := range requests {
		requests[index] = dispatcherRequest(t, index, "partial-batch")
	}
	run, err := runtime.RunBatch(t.Context(), session, requests, EffectDecisionParticipants{})
	if !errors.Is(err, want) || len(run.Settlements()) != len(requests) || base.executeBatchCalls != 1 {
		t.Fatalf("diagnostic=%v settlements=%d batch_calls=%d", err, len(run.Settlements()), base.executeBatchCalls)
	}
	for _, effect := range session.State().Effects() {
		if effect.State() != harness.EffectStateSucceeded || effect.Receipt() == nil {
			t.Fatalf("confirmed Effect %q state=%s receipt=%v", effect.ID(), effect.State(), effect.Receipt())
		}
	}
}

func containsErrorText(err error, text string) bool {
	return err != nil && len(text) > 0 && strings.Contains(err.Error(), text)
}
