package execution

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type schedulingProbeHandler struct {
	descriptor harnessports.EffectDescriptor
	entered    chan string
	release    chan struct{}
	executions atomic.Int64
}

type cacheCountingHandler struct {
	descriptor harnessports.EffectDescriptor
	prepares   atomic.Int64
	executes   atomic.Int64
}

type commutativeBatchHandler struct {
	*batchDispatcherHandler
	verifyCalls atomic.Int64
	verifyErr   error
}

type partialDiagnosticBatchHandler struct {
	*batchDispatcherHandler
	methodErr error
}

func (handler *partialDiagnosticBatchHandler) ExecuteBatch(ctx context.Context, effects []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	outcomes, err := handler.batchDispatcherHandler.ExecuteBatch(ctx, effects)
	return outcomes, errors.Join(err, handler.methodErr)
}

func (handler *commutativeBatchHandler) VerifyCommutativeBatch(_ context.Context, _ []harness.PreparedEffect) error {
	handler.verifyCalls.Add(1)
	return handler.verifyErr
}

func (handler *cacheCountingHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}
func (handler *cacheCountingHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	handler.prepares.Add(1)
	return dispatcherPreparedEffect(request, handler.descriptor)
}
func (handler *cacheCountingHandler) Execute(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.executes.Add(1)
	return dispatcherEffectResult(effect.Request())
}

func (handler *schedulingProbeHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}
func (handler *schedulingProbeHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}
func (handler *schedulingProbeHandler) Execute(ctx context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.executions.Add(1)
	handler.entered <- handler.descriptor.HandlerKey()
	select {
	case <-handler.release:
		return dispatcherEffectResult(effect.Request())
	case <-ctx.Done():
		return harnessports.EffectResult{}, ctx.Err()
	}
}

func schedulingProbeDescriptor(t *testing.T, key string, mutability harness.EffectMutability, cacheable bool) harnessports.EffectDescriptor {
	t.Helper()
	idempotency := harnessports.EffectIdempotencyKey
	cancellation, timeout := harnessports.EffectCancellationCooperative, harnessports.EffectTimeoutCooperative
	if mutability == harness.EffectMutabilityWrite {
		idempotency, cancellation, timeout = harnessports.EffectIdempotencyReconcile, harnessports.EffectCancellationUncertain, harnessports.EffectTimeoutUncertain
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourceClass: "probe",
		Mutability: mutability, Idempotency: idempotency, CommitPoint: "request_sent", Cancellation: cancellation, Timeout: timeout,
		Cacheable: cacheable,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

type blockingResourceDispatcherHandler struct {
	descriptor harnessports.EffectDescriptor
	started    chan struct{}
	release    chan struct{}
	calls      atomic.Int64
}

func (handler *blockingResourceDispatcherHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *blockingResourceDispatcherHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}

func (handler *blockingResourceDispatcherHandler) Execute(ctx context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	if handler.calls.Add(1) == 1 {
		close(handler.started)
		select {
		case <-handler.release:
		case <-ctx.Done():
			return harnessports.EffectResult{}, ctx.Err()
		}
	}
	return dispatcherEffectResult(effect.Request())
}

type batchDispatcherHandler struct {
	descriptor        harnessports.EffectDescriptor
	prepareCalls      int
	prepareBatchCalls int
	executeCalls      int
	executeBatchCalls int
	failIndex         int
	executeFailIndex  int
}

func (handler *batchDispatcherHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *batchDispatcherHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	handler.prepareCalls++
	return dispatcherPreparedEffect(request, handler.descriptor)
}

func (handler *batchDispatcherHandler) Execute(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.executeCalls++
	return dispatcherEffectResult(effect.Request())
}

func (handler *batchDispatcherHandler) PrepareBatch(_ context.Context, requests []harness.EffectRequest) ([]harnessports.EffectPreparationOutcome, error) {
	handler.prepareBatchCalls++
	outcomes := make([]harnessports.EffectPreparationOutcome, len(requests))
	for index, request := range requests {
		outcomes[index] = harnessports.EffectPreparationOutcome{Index: index, EffectID: request.ID}
		if index == handler.failIndex {
			outcomes[index].Err = errors.New("item preparation denied")
			continue
		}
		prepared, err := dispatcherPreparedEffect(request, handler.descriptor)
		if err != nil {
			return nil, err
		}
		outcomes[index].Prepared = prepared
	}
	return outcomes, nil
}

func (handler *batchDispatcherHandler) ExecuteBatch(_ context.Context, effects []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	handler.executeBatchCalls++
	outcomes := make([]harnessports.EffectExecutionOutcome, len(effects))
	for index, effect := range effects {
		request := effect.Request()
		outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: request.ID}
		if index == handler.executeFailIndex {
			outcomes[index].Err = errors.New("item execution unavailable")
			continue
		}
		result, err := dispatcherEffectResult(request)
		if err != nil {
			return nil, err
		}
		outcomes[index].Result = result
	}
	return outcomes, nil
}

func dispatcherDescriptor(t *testing.T, key string, batch bool) harnessports.EffectDescriptor {
	t.Helper()
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourceClass: "fixture",
		Mutability: harnessports.EffectMutabilityRead, Idempotency: harnessports.EffectIdempotencyKey,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationCooperative, Timeout: harnessports.EffectTimeoutCooperative,
		SupportsBatchPrepare: batch, SupportsBatchExecute: batch,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func dispatcherRequest(t *testing.T, index int, key string) harness.EffectRequest {
	t.Helper()
	input, err := harness.FreezeInputSnapshot("test.dispatcher-input", 1, map[string]any{"index": index})
	if err != nil {
		t.Fatal(err)
	}
	return harness.EffectRequest{
		ID: harness.EffectID(fmt.Sprintf("effect-%03d", index)), IdempotencyKey: fmt.Sprintf("dispatcher:%03d", index),
		Kind: harness.EffectKindTool, HandlerKey: key, HandlerVersion: "1", Input: input,
	}
}

func dispatcherPreparedEffect(request harness.EffectRequest, descriptor harnessports.EffectDescriptor) (harness.PreparedEffect, error) {
	authorization, err := harness.FreezeInputSnapshot("test.dispatcher-authorization", 1, map[string]any{"effect_id": request.ID})
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	plan, err := harness.FreezeInputSnapshot("test.dispatcher-plan", 1, map[string]any{"effect_id": request.ID})
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	return harnessports.NewPreparedEffect(request, descriptor, authorization, plan)
}

func dispatcherEffectResult(request harness.EffectRequest) (harnessports.EffectResult, error) {
	receipt, err := harness.FreezeInputSnapshot("test.dispatcher-receipt", 1, map[string]any{"effect_id": request.ID})
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	usageEvidence, err := harness.FreezeInputSnapshot("test.dispatcher-usage", 1, map[string]any{"units": 1})
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	usage, err := harness.NewEffectUsage(harness.EffectUsageSpec{CostUnits: 1, Evidence: &usageEvidence})
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	return harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
		Outcome: harness.EffectOutcomeSucceeded, Receipt: receipt, ProviderOperation: "operation-" + string(request.ID),
		IdempotencyReceipt: "receipt-" + string(request.ID), ExternalVersion: "version-1", Usage: &usage,
	})
}

func TestEffectDispatcherUsesTrueBatchForOneTenAndHundredItems(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "batch-tool", true), failIndex: -1, executeFailIndex: -1}
			registry, err := harnessports.NewEffectRegistry(handler)
			if err != nil {
				t.Fatal(err)
			}
			dispatcher, err := NewEffectDispatcher(registry)
			if err != nil {
				t.Fatal(err)
			}
			requests := make([]harness.EffectRequest, size)
			for index := range requests {
				requests[index] = dispatcherRequest(t, index, "batch-tool")
			}
			preparedOutcomes, err := dispatcher.PrepareBatch(t.Context(), requests)
			if err != nil {
				t.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, size)
			for index, outcome := range preparedOutcomes {
				if outcome.Index != index || outcome.EffectID != requests[index].ID || outcome.Err != nil || !outcome.Prepared.Valid() {
					t.Fatalf("prepare outcome %d=%+v", index, outcome)
				}
				prepared[index] = outcome.Prepared
			}
			executed, err := dispatcher.ExecuteBatch(t.Context(), prepared)
			if err != nil {
				t.Fatal(err)
			}
			for index, outcome := range executed {
				if outcome.Index != index || outcome.EffectID != requests[index].ID || outcome.Err != nil || !outcome.Result.Valid() {
					t.Fatalf("execute outcome %d=%+v", index, outcome)
				}
			}
			if size == 1 {
				if handler.prepareCalls != 1 || handler.executeCalls != 1 || handler.prepareBatchCalls != 0 || handler.executeBatchCalls != 0 {
					t.Fatalf("single calls prepare=%d execute=%d batch_prepare=%d batch_execute=%d", handler.prepareCalls, handler.executeCalls, handler.prepareBatchCalls, handler.executeBatchCalls)
				}
			} else if handler.prepareCalls != 0 || handler.executeCalls != 0 || handler.prepareBatchCalls != 1 || handler.executeBatchCalls != 1 {
				t.Fatalf("batch size=%d single_prepare=%d single_execute=%d batch_prepare=%d batch_execute=%d", size, handler.prepareCalls, handler.executeCalls, handler.prepareBatchCalls, handler.executeBatchCalls)
			}
		})
	}
}

func TestEffectDispatcherResourcePoolRejectsBeforeHandlerAndReleasesPermit(t *testing.T) {
	descriptor := dispatcherDescriptor(t, "pooled-read", false)
	handler := &blockingResourceDispatcherHandler{descriptor: descriptor, started: make(chan struct{}), release: make(chan struct{})}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcherWithResourceLimits(registry, EffectResourceLimits{Model: 1, ReadTool: 1, WriteTool: 1, Code: 1, Interaction: 1})
	if err != nil {
		t.Fatal(err)
	}
	firstRequest := dispatcherRequest(t, 1, "pooled-read")
	first, err := dispatcherPreparedEffect(firstRequest, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	firstDone := make(chan error, 1)
	go func() {
		outcomes, executeErr := dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{first})
		if executeErr == nil && (len(outcomes) != 1 || outcomes[0].Err != nil || !outcomes[0].Result.Valid()) {
			executeErr = fmt.Errorf("first pooled outcome is invalid: %+v", outcomes)
		}
		firstDone <- executeErr
	}()
	<-handler.started

	secondRequest := dispatcherRequest(t, 2, "pooled-read")
	second, err := dispatcherPreparedEffect(secondRequest, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err := dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{second})
	if err != nil || len(outcomes) != 1 || !errors.Is(outcomes[0].Err, ErrEffectResourceSaturated) || !outcomes[0].Result.Valid() || outcomes[0].Result.Failure() == nil {
		t.Fatalf("saturated outcome=%+v err=%v", outcomes, err)
	}
	var classified harnessports.EffectExecutionError
	if !errors.As(outcomes[0].Err, &classified) || classified.EffectFailure().Class() != harness.FailureClassRetryable || classified.EffectFailure().Code() != "effect_resource_read_tool_saturated" {
		t.Fatalf("saturation classification=%v", outcomes[0].Err)
	}
	if calls := handler.calls.Load(); calls != 1 {
		t.Fatalf("saturated group reached Handler: calls=%d", calls)
	}

	close(handler.release)
	if err = <-firstDone; err != nil {
		t.Fatal(err)
	}
	thirdRequest := dispatcherRequest(t, 3, "pooled-read")
	third, err := dispatcherPreparedEffect(thirdRequest, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err = dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{third})
	if err != nil || len(outcomes) != 1 || outcomes[0].Err != nil || !outcomes[0].Result.Valid() || handler.calls.Load() != 2 {
		t.Fatalf("released permit outcome=%+v calls=%d err=%v", outcomes, handler.calls.Load(), err)
	}
}

type isolatedBoundaryDispatcherHandler struct {
	descriptor harnessports.EffectDescriptor
	panicOnce  atomic.Bool
	block      bool
	started    chan struct{}
	release    chan struct{}
	finished   chan struct{}
	calls      atomic.Int64
}

type secretAuthorizationDispatcherHandler struct {
	descriptor   harnessports.EffectDescriptor
	executeCalls atomic.Int64
}

type cooperativeCancellationReceiptHandler struct {
	descriptor harnessports.EffectDescriptor
	started    chan struct{}
	cancelled  chan struct{}
	release    chan struct{}
}

func (handler *cooperativeCancellationReceiptHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *cooperativeCancellationReceiptHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}

func (handler *cooperativeCancellationReceiptHandler) Execute(ctx context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	close(handler.started)
	<-ctx.Done()
	close(handler.cancelled)
	<-handler.release
	return dispatcherEffectResult(effect.Request())
}

func (handler *secretAuthorizationDispatcherHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *secretAuthorizationDispatcherHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	authorization, err := harness.FreezeInputSnapshot("test.dispatcher-authorization", 1, map[string]any{
		"effect_id":    request.ID,
		"access_token": "private-token-must-not-be-persisted",
	})
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	plan, err := harness.FreezeInputSnapshot("test.dispatcher-plan", 1, map[string]any{"effect_id": request.ID})
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	return harnessports.NewPreparedEffect(request, handler.descriptor, authorization, plan)
}

func (handler *secretAuthorizationDispatcherHandler) Execute(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.executeCalls.Add(1)
	return dispatcherEffectResult(effect.Request())
}

func (handler *isolatedBoundaryDispatcherHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *isolatedBoundaryDispatcherHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}

func (handler *isolatedBoundaryDispatcherHandler) Execute(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.calls.Add(1)
	if handler.panicOnce.CompareAndSwap(true, false) {
		panic("private panic material must not escape")
	}
	if handler.block {
		if handler.started != nil {
			close(handler.started)
			handler.started = nil
		}
		<-handler.release
		handler.block = false
		if handler.finished != nil {
			close(handler.finished)
			handler.finished = nil
		}
	}
	return dispatcherEffectResult(effect.Request())
}

func isolatedBoundaryDescriptor(t *testing.T, key string, pool harness.EffectResourcePool, timeoutMillis int64) harnessports.EffectDescriptor {
	t.Helper()
	mutability := harnessports.EffectMutabilityRead
	idempotency := harnessports.EffectIdempotencyNatural
	cancellation := harnessports.EffectCancellationCooperative
	timeout := harnessports.EffectTimeoutCooperative
	if pool == harness.EffectResourcePoolWriteTool {
		mutability, idempotency = harnessports.EffectMutabilityWrite, harnessports.EffectIdempotencyKey
		cancellation, timeout = harnessports.EffectCancellationUncertain, harnessports.EffectTimeoutUncertain
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourcePool: pool, ResourceClass: "fixture." + key,
		ExecutionTimeoutMillis: timeoutMillis, Mutability: mutability, Idempotency: idempotency,
		CommitPoint: "request_sent", Cancellation: cancellation, Timeout: timeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func TestEffectDispatcherContainsHandlerPanicAndReleasesOnlyItsPermit(t *testing.T) {
	descriptor := isolatedBoundaryDescriptor(t, "panic-read", harness.EffectResourcePoolReadTool, 1_000)
	handler := &isolatedBoundaryDispatcherHandler{descriptor: descriptor}
	handler.panicOnce.Store(true)
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcherWithResourceLimits(registry, EffectResourceLimits{Model: 1, ReadTool: 1, WriteTool: 1, Code: 1, Interaction: 1})
	if err != nil {
		t.Fatal(err)
	}
	request := dispatcherRequest(t, 40, descriptor.HandlerKey())
	prepared, err := dispatcherPreparedEffect(request, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err := dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{prepared})
	if err != nil || len(outcomes) != 1 || !errors.Is(outcomes[0].Err, ErrEffectHandlerPanic) || strings.Contains(outcomes[0].Err.Error(), "private panic") {
		t.Fatalf("panic outcome=%+v err=%v", outcomes, err)
	}
	outcomes, err = dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{prepared})
	if err != nil || len(outcomes) != 1 || outcomes[0].Err != nil || !outcomes[0].Result.Valid() || handler.calls.Load() != 2 {
		t.Fatalf("post-panic outcome=%+v calls=%d err=%v", outcomes, handler.calls.Load(), err)
	}
}

func TestEffectDispatcherPreservesDefinitiveReceiptReturnedAfterCancellation(t *testing.T) {
	descriptor := isolatedBoundaryDescriptor(t, "late-receipt-write", harness.EffectResourcePoolWriteTool, 1_000)
	handler := &cooperativeCancellationReceiptHandler{
		descriptor: descriptor, started: make(chan struct{}), cancelled: make(chan struct{}), release: make(chan struct{}),
	}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	request := dispatcherRequest(t, 44, descriptor.HandlerKey())
	prepared, err := dispatcherPreparedEffect(request, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan []harnessports.EffectExecutionOutcome, 1)
	errs := make(chan error, 1)
	go func() {
		outcomes, executeErr := dispatcher.ExecuteBatch(ctx, []harness.PreparedEffect{prepared})
		done <- outcomes
		errs <- executeErr
	}()
	<-handler.started
	cancel()
	<-handler.cancelled
	close(handler.release)
	outcomes := <-done
	if err = <-errs; err != nil || len(outcomes) != 1 || outcomes[0].Err != nil || !outcomes[0].Result.Valid() || outcomes[0].Result.Outcome() != harness.EffectOutcomeSucceeded {
		t.Fatalf("late definitive receipt was discarded: outcomes=%+v err=%v", outcomes, err)
	}
}

func TestEffectDispatcherRejectsCredentialMaterialBeforePersistenceOrExecution(t *testing.T) {
	descriptor := isolatedBoundaryDescriptor(t, "secret-read", harness.EffectResourcePoolReadTool, 1_000)
	handler := &secretAuthorizationDispatcherHandler{descriptor: descriptor}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err := dispatcher.PrepareBatch(t.Context(), []harness.EffectRequest{dispatcherRequest(t, 45, descriptor.HandlerKey())})
	if err != nil || len(outcomes) != 1 || outcomes[0].Err == nil {
		t.Fatalf("secret authorization outcome=%+v err=%v", outcomes, err)
	}
	var classified harnessports.EffectExecutionError
	if !errors.Is(outcomes[0].Err, ErrEffectBoundaryExceeded) || !errors.As(outcomes[0].Err, &classified) || classified.EffectFailure().Code() != "effect_authorization_secret_material" {
		t.Fatalf("secret authorization classification=%v", outcomes[0].Err)
	}
	if outcomes[0].Prepared.Valid() || handler.executeCalls.Load() != 0 {
		t.Fatalf("secret authorization escaped boundary prepared=%t execute_calls=%d", outcomes[0].Prepared.Valid(), handler.executeCalls.Load())
	}
}

func TestEffectDispatcherContainsCancellationIgnoringHandlerToItsPool(t *testing.T) {
	readDescriptor := isolatedBoundaryDescriptor(t, "stuck-read", harness.EffectResourcePoolReadTool, 10)
	writeDescriptor := isolatedBoundaryDescriptor(t, "healthy-write", harness.EffectResourcePoolWriteTool, 1_000)
	finished := make(chan struct{})
	stuck := &isolatedBoundaryDispatcherHandler{descriptor: readDescriptor, block: true, started: make(chan struct{}), release: make(chan struct{}), finished: finished}
	healthy := &isolatedBoundaryDispatcherHandler{descriptor: writeDescriptor}
	registry, err := harnessports.NewEffectRegistry(stuck, healthy)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcherWithResourceLimits(registry, EffectResourceLimits{Model: 1, ReadTool: 1, WriteTool: 1, Code: 1, Interaction: 1})
	if err != nil {
		t.Fatal(err)
	}
	readRequest := dispatcherRequest(t, 50, readDescriptor.HandlerKey())
	readPrepared, err := dispatcherPreparedEffect(readRequest, readDescriptor)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err := dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{readPrepared})
	if err != nil || len(outcomes) != 1 || !errors.Is(outcomes[0].Err, ErrEffectBoundaryExceeded) || !errors.Is(outcomes[0].Err, context.DeadlineExceeded) {
		t.Fatalf("stuck outcome=%+v err=%v", outcomes, err)
	}

	writeRequest := dispatcherRequest(t, 51, writeDescriptor.HandlerKey())
	writePrepared, err := dispatcherPreparedEffect(writeRequest, writeDescriptor)
	if err != nil {
		t.Fatal(err)
	}
	outcomes, err = dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{writePrepared})
	if err != nil || len(outcomes) != 1 || outcomes[0].Err != nil || !outcomes[0].Result.Valid() {
		t.Fatalf("independent pool outcome=%+v err=%v", outcomes, err)
	}

	outcomes, err = dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{readPrepared})
	if err != nil || len(outcomes) != 1 || !errors.Is(outcomes[0].Err, ErrEffectResourceSaturated) || stuck.calls.Load() != 1 {
		t.Fatalf("stuck pool saturation outcome=%+v calls=%d err=%v", outcomes, stuck.calls.Load(), err)
	}
	close(stuck.release)
	<-finished

	for attempt := 0; attempt < 1_000; attempt++ {
		outcomes, err = dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{readPrepared})
		if err == nil && len(outcomes) == 1 && !errors.Is(outcomes[0].Err, ErrEffectResourceSaturated) {
			break
		}
		runtime.Gosched()
	}
	if err != nil || len(outcomes) != 1 || outcomes[0].Err != nil || !outcomes[0].Result.Valid() || stuck.calls.Load() != 2 {
		t.Fatalf("released stuck pool outcome=%+v calls=%d err=%v", outcomes, stuck.calls.Load(), err)
	}
}

type singleOnlyDispatcherHandler struct{ descriptor harnessports.EffectDescriptor }

func (handler *singleOnlyDispatcherHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}
func (handler *singleOnlyDispatcherHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}
func (handler *singleOnlyDispatcherHandler) Execute(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	return dispatcherEffectResult(effect.Request())
}

type singleInspectionDispatcherHandler struct {
	*singleOnlyDispatcherHandler
	inspectCalls int
}

type singleCompensationDispatcherHandler struct {
	*singleOnlyDispatcherHandler
	compensateCalls int
}

func (handler *singleCompensationDispatcherHandler) Reconcile(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	return dispatcherEffectResult(effect.Request())
}

func (handler *singleCompensationDispatcherHandler) Compensate(_ context.Context, effect harness.PreparedEffect, _ harnessports.EffectResult) (harnessports.EffectResult, error) {
	handler.compensateCalls++
	return dispatcherEffectResult(effect.Request())
}

func (handler *singleInspectionDispatcherHandler) Inspect(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	handler.inspectCalls++
	return dispatcherEffectResult(effect.Request())
}

func TestEffectDispatcherRejectsMultiItemPseudoBatchAndPreservesItemFailures(t *testing.T) {
	single := &singleOnlyDispatcherHandler{descriptor: dispatcherDescriptor(t, "single-tool", false)}
	registry, err := harnessports.NewEffectRegistry(single)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, _ := NewEffectDispatcher(registry)
	requests := []harness.EffectRequest{dispatcherRequest(t, 0, "single-tool"), dispatcherRequest(t, 1, "single-tool")}
	outcomes, err := dispatcher.PrepareBatch(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	for index, outcome := range outcomes {
		if outcome.Index != index || outcome.EffectID != requests[index].ID || !errors.Is(outcome.Err, ErrEffectBatchUnsupported) {
			t.Fatalf("unsupported batch outcome %d=%+v", index, outcome)
		}
	}

	batched := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "partial-tool", true), failIndex: 1}
	registry, _ = harnessports.NewEffectRegistry(batched)
	dispatcher, _ = NewEffectDispatcher(registry)
	requests = []harness.EffectRequest{dispatcherRequest(t, 0, "partial-tool"), dispatcherRequest(t, 1, "partial-tool"), dispatcherRequest(t, 2, "partial-tool")}
	outcomes, err = dispatcher.PrepareBatch(t.Context(), requests)
	if err != nil || outcomes[0].Err != nil || outcomes[2].Err != nil || outcomes[1].Err == nil || outcomes[1].EffectID != requests[1].ID {
		t.Fatalf("partial batch outcomes=%+v err=%v", outcomes, err)
	}
}

func TestEffectDispatcherRejectsPseudoBatchInspectionBeforeCallingSinglePort(t *testing.T) {
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: "single-inspection", Version: "1", ResourceClass: "fixture",
		Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyKey,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsInspect: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := &singleInspectionDispatcherHandler{singleOnlyDispatcherHandler: &singleOnlyDispatcherHandler{descriptor: descriptor}}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	prepared := make([]harness.PreparedEffect, 10)
	for index := range prepared {
		request := dispatcherRequest(t, index, "single-inspection")
		prepared[index], err = dispatcherPreparedEffect(request, descriptor)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err = dispatcher.InspectBatch(t.Context(), prepared); !errors.Is(err, ErrEffectBatchUnsupported) {
		t.Fatalf("pseudo-batch inspection error=%v", err)
	}
	if handler.inspectCalls != 0 {
		t.Fatalf("single inspection port was called %d times", handler.inspectCalls)
	}
}

func TestEffectDispatcherRejectsPseudoBatchCompensationBeforeCallingSinglePort(t *testing.T) {
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: "single-compensation", Version: "1", ResourceClass: "fixture",
		Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyReconcile,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true, SupportsCompensate: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := &singleCompensationDispatcherHandler{singleOnlyDispatcherHandler: &singleOnlyDispatcherHandler{descriptor: descriptor}}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	values := make([]harnessports.EffectCompensation, 10)
	for index := range values {
		request := dispatcherRequest(t, index, "single-compensation")
		request.ID = harness.EffectID(fmt.Sprintf("compensation-%03d", index))
		request.Compensates = harness.EffectID(fmt.Sprintf("original-%03d", index))
		prepared, prepareErr := dispatcherPreparedEffect(request, descriptor)
		if prepareErr != nil {
			t.Fatal(prepareErr)
		}
		originalRequest := dispatcherRequest(t, index, "single-compensation")
		original, resultErr := dispatcherEffectResult(originalRequest)
		if resultErr != nil {
			t.Fatal(resultErr)
		}
		values[index], err = harnessports.NewEffectCompensation(prepared, original)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err = dispatcher.CompensateBatch(t.Context(), values); !errors.Is(err, ErrEffectBatchUnsupported) {
		t.Fatalf("pseudo-batch compensation error=%v", err)
	}
	if handler.compensateCalls != 0 {
		t.Fatalf("single compensation port was called %d times", handler.compensateCalls)
	}
}

func TestEffectDispatcherRunsIndependentReadHandlersConcurrently(t *testing.T) {
	entered := make(chan string, 2)
	release := make(chan struct{}, 2)
	first := &schedulingProbeHandler{descriptor: schedulingProbeDescriptor(t, "read-a", harness.EffectMutabilityRead, false), entered: entered, release: release}
	second := &schedulingProbeHandler{descriptor: schedulingProbeDescriptor(t, "read-b", harness.EffectMutabilityRead, false), entered: entered, release: release}
	registry, err := harnessports.NewEffectRegistry(first, second)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	requests := []harness.EffectRequest{dispatcherRequest(t, 1, "read-a"), dispatcherRequest(t, 2, "read-b")}
	preparation, err := dispatcher.PrepareBatch(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	prepared := []harness.PreparedEffect{preparation[0].Prepared, preparation[1].Prepared}
	done := make(chan error, 1)
	go func() {
		_, executeErr := dispatcher.ExecuteBatch(t.Context(), prepared)
		done <- executeErr
	}()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("independent read handlers did not enter concurrently")
		}
	}
	release <- struct{}{}
	release <- struct{}{}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEffectDispatcherSerializesSameConflictAcrossHandlers(t *testing.T) {
	entered := make(chan string, 2)
	release := make(chan struct{}, 2)
	first := &schedulingProbeHandler{descriptor: schedulingProbeDescriptor(t, "write-a", harness.EffectMutabilityWrite, false), entered: entered, release: release}
	second := &schedulingProbeHandler{descriptor: schedulingProbeDescriptor(t, "write-b", harness.EffectMutabilityWrite, false), entered: entered, release: release}
	registry, err := harnessports.NewEffectRegistry(first, second)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	requests := []harness.EffectRequest{dispatcherRequest(t, 1, "write-a"), dispatcherRequest(t, 2, "write-b")}
	for index := range requests {
		schedule, scheduleErr := harness.NewEffectSchedule(harness.EffectScheduleSpec{Mutability: harness.EffectMutabilityWrite, ConflictKey: "tenant/resource"})
		if scheduleErr != nil {
			t.Fatal(scheduleErr)
		}
		requests[index].Schedule = &schedule
	}
	preparation, err := dispatcher.PrepareBatch(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	prepared := []harness.PreparedEffect{preparation[0].Prepared, preparation[1].Prepared}
	done := make(chan error, 1)
	go func() {
		_, executeErr := dispatcher.ExecuteBatch(t.Context(), prepared)
		done <- executeErr
	}()
	if key := <-entered; key != "write-a" {
		t.Fatalf("first conflict handler=%q", key)
	}
	select {
	case key := <-entered:
		t.Fatalf("conflicting handler %q entered before predecessor settled", key)
	case <-time.After(50 * time.Millisecond):
	}
	release <- struct{}{}
	if key := <-entered; key != "write-b" {
		t.Fatalf("second conflict handler=%q", key)
	}
	release <- struct{}{}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEffectDispatcherReleasesDependentBeforeUnrelatedSlowGroup(t *testing.T) {
	entered := make(chan string, 3)
	fastRelease, slowRelease, childRelease := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{}, 1)
	fast := &schedulingProbeHandler{descriptor: schedulingProbeDescriptor(t, "dag-fast-root", harness.EffectMutabilityRead, false), entered: entered, release: fastRelease}
	slow := &schedulingProbeHandler{descriptor: schedulingProbeDescriptor(t, "dag-slow-root", harness.EffectMutabilityRead, false), entered: entered, release: slowRelease}
	child := &schedulingProbeHandler{descriptor: schedulingProbeDescriptor(t, "dag-fast-child", harness.EffectMutabilityRead, false), entered: entered, release: childRelease}
	registry, err := harnessports.NewEffectRegistry(fast, slow, child)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	requests := []harness.EffectRequest{
		dispatcherRequest(t, 1, "dag-fast-root"),
		dispatcherRequest(t, 2, "dag-slow-root"),
		dispatcherRequest(t, 3, "dag-fast-child"),
	}
	childSchedule, err := harness.NewEffectSchedule(harness.EffectScheduleSpec{
		Mutability: harness.EffectMutabilityRead, Dependencies: []harness.EffectID{requests[0].ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	requests[2].Schedule = &childSchedule
	preparation, err := dispatcher.PrepareBatch(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	prepared := []harness.PreparedEffect{preparation[0].Prepared, preparation[1].Prepared, preparation[2].Prepared}
	done := make(chan error, 1)
	go func() {
		_, executeErr := dispatcher.ExecuteBatch(t.Context(), prepared)
		done <- executeErr
	}()
	started := map[string]bool{}
	for len(started) < 2 {
		select {
		case key := <-entered:
			started[key] = true
		case <-time.After(time.Second):
			t.Fatal("independent DAG roots did not start")
		}
	}
	if !started["dag-fast-root"] || !started["dag-slow-root"] {
		t.Fatalf("started roots=%v", started)
	}
	fastRelease <- struct{}{}
	select {
	case key := <-entered:
		if key != "dag-fast-child" {
			t.Fatalf("next DAG handler=%q want dependent child", key)
		}
	case <-time.After(time.Second):
		t.Fatal("dependent Effect waited for the unrelated slow group")
	}
	childRelease <- struct{}{}
	select {
	case err = <-done:
		t.Fatalf("DAG completed before unrelated slow group was released: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	slowRelease <- struct{}{}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
}

func TestEffectDispatcherCacheRequiresCurrentPrepareAndAuthorizationEpoch(t *testing.T) {
	handler := &cacheCountingHandler{descriptor: schedulingProbeDescriptor(t, "cache-read", harness.EffectMutabilityRead, true)}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	makeRequest := func(index int, epoch string) harness.EffectRequest {
		request := dispatcherRequest(t, index, "cache-read")
		identity, identityErr := harness.NewEffectCacheIdentity(harness.EffectCacheIdentitySpec{
			PrincipalScope: "actor-1", IsolationScope: "tenant-1", ParametersDigest: harness.NewDigest([]byte("parameters")),
			LineageDigest: harness.NewDigest([]byte("lineage")), SourceRevision: "source-v1", AuthorizationEpoch: epoch,
		})
		if identityErr != nil {
			t.Fatal(identityErr)
		}
		request.CacheIdentity = &identity
		return request
	}
	run := func(request harness.EffectRequest) {
		preparation, prepareErr := dispatcher.PrepareBatch(t.Context(), []harness.EffectRequest{request})
		if prepareErr != nil || preparation[0].Err != nil {
			t.Fatal(errors.Join(prepareErr, preparation[0].Err))
		}
		outcomes, executeErr := dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{preparation[0].Prepared})
		if executeErr != nil || outcomes[0].Err != nil {
			t.Fatal(errors.Join(executeErr, outcomes[0].Err))
		}
	}
	run(makeRequest(1, "authorization-1"))
	run(makeRequest(2, "authorization-1"))
	if handler.prepares.Load() != 2 || handler.executes.Load() != 1 {
		t.Fatalf("cache skipped current authorization or missed safe reuse: prepare=%d execute=%d", handler.prepares.Load(), handler.executes.Load())
	}
	run(makeRequest(3, "authorization-2"))
	if handler.prepares.Load() != 3 || handler.executes.Load() != 2 {
		t.Fatalf("authorization epoch did not invalidate cache: prepare=%d execute=%d", handler.prepares.Load(), handler.executes.Load())
	}
}

func TestEffectDispatcherRequiresMechanicalVerificationForCommutativeWrites(t *testing.T) {
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: "commutative-write", Version: "1", ResourceClass: "commutative",
		Mutability: harness.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyKey,
		CommitPoint: "request_sent", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsBatchPrepare: true, SupportsBatchExecute: true, SupportsCommutativeWrite: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	base := &batchDispatcherHandler{descriptor: descriptor, failIndex: -1, executeFailIndex: -1}
	handler := &commutativeBatchHandler{batchDispatcherHandler: base}
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	requests := []harness.EffectRequest{dispatcherRequest(t, 1, "commutative-write"), dispatcherRequest(t, 2, "commutative-write")}
	for index := range requests {
		schedule, scheduleErr := harness.NewEffectSchedule(harness.EffectScheduleSpec{Mutability: harness.EffectMutabilityWrite, ConflictKey: "shared-resource"})
		if scheduleErr != nil {
			t.Fatal(scheduleErr)
		}
		requests[index].Schedule = &schedule
	}
	preparation, err := dispatcher.PrepareBatch(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	if predecessor := preparation[1].Prepared.Request().Schedule.ConflictPredecessor(); predecessor != "" {
		t.Fatalf("verified commutative write was serialized behind %q", predecessor)
	}
	outcomes, err := dispatcher.ExecuteBatch(t.Context(), []harness.PreparedEffect{preparation[0].Prepared, preparation[1].Prepared})
	if err != nil || outcomes[0].Err != nil || outcomes[1].Err != nil {
		t.Fatal(errors.Join(err, outcomes[0].Err, outcomes[1].Err))
	}
	if handler.verifyCalls.Load() != 1 || base.executeBatchCalls != 1 || base.executeCalls != 0 {
		t.Fatalf("verification=%d batch=%d single=%d", handler.verifyCalls.Load(), base.executeBatchCalls, base.executeCalls)
	}
}

func TestEffectDispatcherParallelAndSequentialDAGProduceSameOrderedOutcomes(t *testing.T) {
	first := &cacheCountingHandler{descriptor: schedulingProbeDescriptor(t, "deterministic-a", harness.EffectMutabilityRead, false)}
	second := &cacheCountingHandler{descriptor: schedulingProbeDescriptor(t, "deterministic-b", harness.EffectMutabilityRead, false)}
	registry, err := harnessports.NewEffectRegistry(first, second)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	requests := []harness.EffectRequest{dispatcherRequest(t, 1, "deterministic-a"), dispatcherRequest(t, 2, "deterministic-b")}
	preparation, err := dispatcher.PrepareBatch(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	prepared := []harness.PreparedEffect{preparation[0].Prepared, preparation[1].Prepared}
	parallel, err := dispatcher.ExecuteBatch(t.Context(), prepared)
	if err != nil {
		t.Fatal(err)
	}
	sequential, err := dispatcher.ExecuteBatch(withEffectConcurrencyLimit(t.Context(), 1), prepared)
	if err != nil {
		t.Fatal(err)
	}
	for index := range parallel {
		left, right := parallel[index], sequential[index]
		if left.Index != right.Index || left.EffectID != right.EffectID || left.Err != nil || right.Err != nil || left.Result.Receipt().Digest() != right.Result.Receipt().Digest() {
			t.Fatalf("outcome[%d] parallel=%+v sequential=%+v", index, left, right)
		}
	}
}
