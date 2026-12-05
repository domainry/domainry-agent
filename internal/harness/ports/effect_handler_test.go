package ports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

type fixtureEffectHandler struct{ descriptor EffectDescriptor }

func (handler fixtureEffectHandler) Describe() EffectDescriptor { return handler.descriptor }
func (handler fixtureEffectHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	authorization, err := harness.FreezeInputSnapshot("test.authorization", 1, map[string]any{"granted": true})
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	plan, err := harness.FreezeInputSnapshot("test.plan", 1, map[string]any{"operation": "fixture"})
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	return NewPreparedEffect(request, handler.descriptor, authorization, plan)
}
func (fixtureEffectHandler) Execute(context.Context, harness.PreparedEffect) (EffectResult, error) {
	return EffectResult{}, errors.New("fixture execution is not configured")
}

type fixtureReconcileHandler struct{ fixtureEffectHandler }

func (fixtureReconcileHandler) Reconcile(context.Context, harness.PreparedEffect) (EffectResult, error) {
	return EffectResult{}, errors.New("fixture reconciliation is not configured")
}

func fixtureDescriptor(t *testing.T, key, version string, reconcile bool) EffectDescriptor {
	t.Helper()
	descriptor, err := NewEffectDescriptor(EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: version,
		ResourceClass: "external_tool", Mutability: EffectMutabilityWrite, Idempotency: EffectIdempotencyReconcile,
		CommitPoint: "request_accepted", Cancellation: EffectCancellationUncertain, Timeout: EffectTimeoutUncertain,
		SupportsReconcile: reconcile,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func fixtureEffectRequest(t *testing.T, index int, key, version string) harness.EffectRequest {
	t.Helper()
	input, err := harness.FreezeInputSnapshot("test.effect-input", 1, map[string]any{"index": index})
	if err != nil {
		t.Fatal(err)
	}
	return harness.EffectRequest{
		ID: harness.EffectID(fmt.Sprintf("effect-%03d", index)), IdempotencyKey: fmt.Sprintf("fixture:%03d", index),
		Kind: harness.EffectKindTool, HandlerKey: key, HandlerVersion: version, Input: input,
	}
}

func TestEffectDescriptorAndPreparedEffectAreImmutableRoundTrips(t *testing.T) {
	descriptor := fixtureDescriptor(t, "tool", "v1", false)
	handler := fixtureEffectHandler{descriptor: descriptor}
	request := fixtureEffectRequest(t, 1, "tool", "v1")
	prepared, err := handler.Prepare(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	request.Input = harness.InputSnapshot{}
	if !prepared.Valid() || prepared.Request().Input.Digest() == "" || prepared.DescriptorDigest() != descriptor.Digest() {
		t.Fatalf("prepared effect was mutated through its input: %+v", prepared)
	}
	raw, err := json.Marshal(prepared)
	if err != nil {
		t.Fatal(err)
	}
	var restored harness.PreparedEffect
	if err = json.Unmarshal(raw, &restored); err != nil || !descriptor.Accepts(restored) || restored.Request().HandlerKey != "tool" {
		t.Fatalf("prepared effect round trip failed: %+v %v", restored, err)
	}
	other := fixtureDescriptor(t, "tool", "v2", false)
	if other.Accepts(restored) {
		t.Fatal("prepared effect was accepted under a different descriptor version")
	}
}

func TestEffectDescriptorMakesRetryAndIrreversibleBoundaryExplicit(t *testing.T) {
	read, err := NewEffectDescriptor(EffectDescriptorSpec{
		Kind: harness.EffectKindModel, HandlerKey: "model", Version: "v1",
		ResourceClass: "model_provider", Mutability: EffectMutabilityRead, Idempotency: EffectIdempotencyKey,
		CommitPoint: "request_sent", Cancellation: EffectCancellationCooperative, Timeout: EffectTimeoutCooperative,
	})
	if err != nil || !read.AutomaticRetrySafe() || read.CommitPoint() != "request_sent" || read.ResourceClass() != "model_provider" {
		t.Fatalf("read descriptor is incomplete: %+v %v", read, err)
	}
	unsafeWrite, err := NewEffectDescriptor(EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: "unsafe-write", Version: "v1",
		ResourceClass: "external_write", Mutability: EffectMutabilityWrite, Idempotency: EffectIdempotencyNone,
		CommitPoint: "remote_accept", Cancellation: EffectCancellationUncertain, Timeout: EffectTimeoutUncertain,
	})
	if err != nil || unsafeWrite.AutomaticRetrySafe() {
		t.Fatalf("unsafe write was made retryable: %+v %v", unsafeWrite, err)
	}
	for name, spec := range map[string]EffectDescriptorSpec{
		"missing boundary":           {Kind: harness.EffectKindTool, HandlerKey: "write", Version: "v1", ResourceClass: "external", Mutability: EffectMutabilityWrite, Idempotency: EffectIdempotencyKey, Cancellation: EffectCancellationUncertain, Timeout: EffectTimeoutUncertain},
		"natural write":              {Kind: harness.EffectKindTool, HandlerKey: "write", Version: "v1", ResourceClass: "external", Mutability: EffectMutabilityWrite, Idempotency: EffectIdempotencyNatural, CommitPoint: "accepted", Cancellation: EffectCancellationUncertain, Timeout: EffectTimeoutUncertain},
		"read compensation":          {Kind: harness.EffectKindTool, HandlerKey: "read", Version: "v1", ResourceClass: "external", Mutability: EffectMutabilityRead, Idempotency: EffectIdempotencyNatural, CommitPoint: "response", Cancellation: EffectCancellationCooperative, Timeout: EffectTimeoutCooperative, SupportsCompensate: true},
		"unrecoverable compensation": {Kind: harness.EffectKindTool, HandlerKey: "write", Version: "v1", ResourceClass: "external", Mutability: EffectMutabilityWrite, Idempotency: EffectIdempotencyKey, CommitPoint: "accepted", Cancellation: EffectCancellationUncertain, Timeout: EffectTimeoutUncertain, SupportsCompensate: true},
	} {
		t.Run(name, func(t *testing.T) {
			if _, descriptorErr := NewEffectDescriptor(spec); !errors.Is(descriptorErr, ErrEffectDescriptorInvalid) {
				t.Fatalf("invalid descriptor accepted: %+v err=%v", spec, descriptorErr)
			}
		})
	}
}

func TestEffectRegistryRejectsDuplicatesAndCapabilityMismatch(t *testing.T) {
	descriptor := fixtureDescriptor(t, "tool", "v1", false)
	if _, err := NewEffectRegistry(fixtureEffectHandler{descriptor: descriptor}, fixtureEffectHandler{descriptor: descriptor}); !errors.Is(err, ErrEffectRegistryInvalid) {
		t.Fatalf("duplicate registry error=%v", err)
	}
	reconcileDescriptor := fixtureDescriptor(t, "tool", "v2", true)
	if _, err := NewEffectRegistry(fixtureEffectHandler{descriptor: reconcileDescriptor}); !errors.Is(err, ErrEffectCapabilityMismatch) {
		t.Fatalf("missing reconciler error=%v", err)
	}
	if _, err := NewEffectRegistry(fixtureReconcileHandler{fixtureEffectHandler{descriptor: descriptor}}); !errors.Is(err, ErrEffectCapabilityMismatch) {
		t.Fatalf("undeclared reconciler error=%v", err)
	}
	registry, err := NewEffectRegistry(fixtureReconcileHandler{fixtureEffectHandler{descriptor: reconcileDescriptor}})
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := registry.Snapshot()
	if err != nil || !snapshot.Valid() || len(snapshot.Descriptors()) != 1 {
		t.Fatalf("registry snapshot invalid: %+v %v", snapshot, err)
	}
}

func TestEffectRegistryReportsAllBatchCompilationErrors(t *testing.T) {
	valid := fixtureDescriptor(t, "tool", "v1", false)
	reconcile := fixtureDescriptor(t, "tool-reconcile", "v1", true)
	_, err := NewEffectRegistry(
		fixtureEffectHandler{descriptor: valid},
		fixtureEffectHandler{descriptor: valid},
		fixtureEffectHandler{descriptor: reconcile},
		nil,
	)
	if !errors.Is(err, ErrEffectRegistryInvalid) || !errors.Is(err, ErrEffectCapabilityMismatch) {
		t.Fatalf("aggregate registry error lost classes: %v", err)
	}
	for _, diagnostic := range []string{"handler[1] duplicate tool@v1", "handler[2] tool-reconcile@v1", "handler[3] is nil"} {
		if !strings.Contains(err.Error(), diagnostic) {
			t.Fatalf("aggregate registry error lost %q: %v", diagnostic, err)
		}
	}
}

func TestEffectRegistryBatchResolutionPreservesOneTenAndHundredOutcomes(t *testing.T) {
	descriptor := fixtureDescriptor(t, "tool", "v1", false)
	handler := fixtureEffectHandler{descriptor: descriptor}
	registry, err := NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			requests := make([]harness.EffectRequest, count)
			for index := range requests {
				requests[index] = fixtureEffectRequest(t, index, "tool", "v1")
			}
			requests[count-1].HandlerVersion = "missing"
			results, batchErr := registry.ResolveBatch(requests)
			if batchErr != nil || len(results) != count {
				t.Fatalf("batch result count=%d err=%v", len(results), batchErr)
			}
			for index, result := range results {
				if result.Index != index || result.Request.ID != requests[index].ID {
					t.Fatalf("result %d lost stable association: %+v", index, result)
				}
				if index == count-1 {
					if !errors.Is(result.Err, ErrEffectHandlerNotFound) || result.Handler != nil {
						t.Fatalf("missing handler outcome=%+v", result)
					}
					continue
				}
				if result.Err != nil || result.Handler == nil {
					t.Fatalf("resolved handler outcome=%+v", result)
				}
			}
		})
	}
}

func TestEffectResultRequiresTypedFailureClassification(t *testing.T) {
	receipt, err := harness.FreezeInputSnapshot("test.effect-receipt", 1, map[string]any{"accepted": false})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewEffectResult(harness.EffectOutcomeFailed, receipt); !errors.Is(err, ErrEffectHandlerResultInvalid) {
		t.Fatalf("unclassified failure accepted: %v", err)
	}
	failure, err := harness.NewEffectFailure(harness.FailureClassRetryable, "provider_unavailable")
	if err != nil {
		t.Fatal(err)
	}
	result, err := NewEffectResultWithMetadata(EffectResultSpec{Outcome: harness.EffectOutcomeFailed, Receipt: receipt, Failure: &failure})
	if err != nil || result.Failure() == nil || result.Failure().Class() != harness.FailureClassRetryable {
		t.Fatalf("typed failure result=%+v err=%v", result, err)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var restored EffectResult
	if err := json.Unmarshal(raw, &restored); err != nil || restored.Failure() == nil || restored.Failure().Code() != "provider_unavailable" {
		t.Fatalf("typed failure round trip=%+v err=%v", restored, err)
	}
}

func TestClassifiedEffectErrorPreservesCauseAndBoundsDurableFailure(t *testing.T) {
	cause := errors.New("provider response with private diagnostics")
	failure, err := harness.NewEffectFailure(harness.FailureClassAuthorization, "tool_access_denied")
	if err != nil {
		t.Fatal(err)
	}
	classified, err := NewClassifiedEffectError(harness.EffectOutcomeFailed, failure, cause)
	if err != nil || !errors.Is(classified, cause) || classified.EffectOutcome() != harness.EffectOutcomeFailed || !classified.EffectFailure().Equal(failure) {
		t.Fatalf("classified=%+v err=%v", classified, err)
	}
	if _, err = NewClassifiedEffectError(harness.EffectOutcomeSucceeded, failure, cause); !errors.Is(err, ErrEffectExecutionInvalid) {
		t.Fatalf("invalid success failure accepted: %v", err)
	}
}

func TestDeferredEffectErrorPreservesContinuationCauseWithoutOutcome(t *testing.T) {
	cause := errors.New("nested confirmation is durably waiting")
	deferred, err := NewDeferredEffectError(cause)
	if err != nil || !errors.Is(deferred, cause) || !errors.Is(deferred, ErrEffectExecutionDeferred) {
		t.Fatalf("deferred=%v err=%v", deferred, err)
	}
	if _, err = NewDeferredEffectError(nil); !errors.Is(err, ErrEffectExecutionInvalid) {
		t.Fatalf("nil continuation cause accepted: %v", err)
	}
}
