package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type effectPolicyFixture struct {
	descriptor harness.ExtensionDescriptor
	calls      int
	items      int
	denyIndex  int
	callErr    error
}

func (fixture *effectPolicyFixture) Descriptor() harness.ExtensionDescriptor {
	return fixture.descriptor
}

func (fixture *effectPolicyFixture) AdmitEffects(_ context.Context, inputs []harnessports.EffectAdmissionInput) ([]harnessports.EffectAdmissionOutcome, error) {
	fixture.calls++
	fixture.items += len(inputs)
	outcomes := make([]harnessports.EffectAdmissionOutcome, len(inputs))
	for index, input := range inputs {
		outcomes[index] = harnessports.EffectAdmissionOutcome{Index: index, EffectID: input.Request.ID, Allowed: true}
		if index == fixture.denyIndex {
			failure, err := harness.NewEffectFailure(harness.FailureClassAuthorization, "effect_policy_denied")
			if err != nil {
				return nil, err
			}
			outcomes[index].Allowed, outcomes[index].Failure = false, &failure
		}
	}
	return outcomes, fixture.callErr
}

type effectObserverFixture struct {
	descriptor harness.ExtensionDescriptor
	calls      int
	items      int
	callErr    error
	panicValue any
}

func (fixture *effectObserverFixture) Descriptor() harness.ExtensionDescriptor {
	return fixture.descriptor
}

func (fixture *effectObserverFixture) ObserveEffects(_ context.Context, observations []harnessports.EffectObservation) ([]harnessports.EffectObservationOutcome, error) {
	fixture.calls++
	fixture.items += len(observations)
	if fixture.panicValue != nil {
		panic(fixture.panicValue)
	}
	outcomes := make([]harnessports.EffectObservationOutcome, len(observations))
	for index, observation := range observations {
		outcomes[index] = harnessports.EffectObservationOutcome{Index: index, EffectID: observation.EffectID}
	}
	return outcomes, fixture.callErr
}

func testEffectExtensionDescriptor(t *testing.T, key string, kind harness.ExtensionKind, criticality harness.ExtensionCriticality) harness.ExtensionDescriptor {
	t.Helper()
	spec := harness.ExtensionDescriptorSpec{
		Key: key, Version: "1", ConfigurationVersion: "fixture-1", Order: 10,
		Kind: kind, Criticality: criticality, Determinism: harness.ExtensionDeterministic,
	}
	if kind == harness.ExtensionKindPolicy {
		spec.FailureMode, spec.Stage = harness.ExtensionFailureFailClosed, harness.ExtensionStageEffectAdmission
	} else {
		spec.Stage = harness.ExtensionStageEffectSettled
		spec.FailureMode = harness.ExtensionFailureRecord
	}
	descriptor, err := harness.NewExtensionDescriptor(spec)
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func newEffectRuntimeWithTestExtensions(t *testing.T, handler harnessports.EffectHandler, policies []harnessports.EffectAdmissionPolicy, observers []harnessports.EffectObserver, sink harnessports.EffectObserverDiagnosticSink) *EffectRuntime {
	t.Helper()
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		t.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		t.Fatal(err)
	}
	pipeline, err := NewEffectExtensionPipeline(policies, observers, sink)
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := NewEffectRuntimeWithExtensions(dispatcher, time.Second, pipeline)
	if err != nil {
		t.Fatal(err)
	}
	return runtime
}

func testEffectRequests(t *testing.T, size int, key string) []harness.EffectRequest {
	t.Helper()
	requests := make([]harness.EffectRequest, size)
	for index := range requests {
		requests[index] = dispatcherRequest(t, index, key)
	}
	return requests
}

func TestEffectPolicyDenialFailsRunBeforeHandlerAndJournalsDecision(t *testing.T) {
	session, store := newRuntimeTestSession(t, "run-policy-denial")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "policy-tool", true), failIndex: -1, executeFailIndex: -1}
	policy := &effectPolicyFixture{descriptor: testEffectExtensionDescriptor(t, "deny-policy", harness.ExtensionKindPolicy, harness.ExtensionCriticalityCritical), denyIndex: 0}
	runtime := newEffectRuntimeWithTestExtensions(t, handler, []harnessports.EffectAdmissionPolicy{policy}, nil, nil)

	_, err := runtime.RunBatch(t.Context(), session, testEffectRequests(t, 10, "policy-tool"), EffectDecisionParticipants{})
	if !errors.Is(err, ErrEffectPolicyDenied) {
		t.Fatalf("policy denial error=%v", err)
	}
	if policy.calls != 1 || policy.items != 10 {
		t.Fatalf("policy batch calls=%d items=%d", policy.calls, policy.items)
	}
	if handler.prepareCalls != 0 || handler.prepareBatchCalls != 0 || handler.executeCalls != 0 || handler.executeBatchCalls != 0 {
		t.Fatalf("handler ran after denial: prepare=%d/%d execute=%d/%d", handler.prepareCalls, handler.prepareBatchCalls, handler.executeCalls, handler.executeBatchCalls)
	}
	if session.State().Status() != harness.RunStateFailed || len(session.State().Effects()) != 0 {
		t.Fatalf("denial did not become an explicit Kernel failure: status=%s effects=%d", session.State().Status(), len(session.State().Effects()))
	}
	if len(store.lastRequest.Events) != 1 || store.lastRequest.Events[0].Kind != "effect.policy_decision" || store.lastRequest.Events[0].Payload.Contract() != "harness.effect-policy-decision" {
		t.Fatalf("policy decision was not journaled with the failure: %+v", store.lastRequest.Events)
	}
	var decision struct {
		RuntimeSpec harness.Digest `json:"runtime_spec_digest"`
		Pipeline    harness.Digest `json:"pipeline_digest"`
	}
	if err = json.Unmarshal(store.lastRequest.Events[0].Payload.Payload(), &decision); err != nil || decision.RuntimeSpec != runtime.SpecDigest() || !decision.Pipeline.Valid() {
		t.Fatalf("compiled Runtime Spec was not frozen into the Policy decision: decision=%+v err=%v", decision, err)
	}
}

func TestEffectPolicyAndHandlerUseOneCollectionCallForTenEffects(t *testing.T) {
	session, _ := newRuntimeTestSession(t, "run-policy-batch")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "policy-batch-tool", true), failIndex: -1, executeFailIndex: -1}
	policy := &effectPolicyFixture{descriptor: testEffectExtensionDescriptor(t, "allow-policy", harness.ExtensionKindPolicy, harness.ExtensionCriticalityCritical), denyIndex: -1}
	runtime := newEffectRuntimeWithTestExtensions(t, handler, []harnessports.EffectAdmissionPolicy{policy}, nil, nil)

	if _, err := runtime.RunBatch(t.Context(), session, testEffectRequests(t, 10, "policy-batch-tool"), EffectDecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	if policy.calls != 1 || policy.items != 10 || handler.prepareBatchCalls != 1 || handler.executeBatchCalls != 1 || handler.prepareCalls != 0 || handler.executeCalls != 0 {
		t.Fatalf("collection calls policy=%d/%d prepare=%d/%d execute=%d/%d", policy.calls, policy.items, handler.prepareCalls, handler.prepareBatchCalls, handler.executeCalls, handler.executeBatchCalls)
	}
}

func TestNonCriticalObserverPanicIsSanitizedAndCannotChangeCommittedResults(t *testing.T) {
	session, _ := newRuntimeTestSession(t, "run-observer-panic")
	if _, err := session.Start(t.Context(), DecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	handler := &batchDispatcherHandler{descriptor: dispatcherDescriptor(t, "observer-tool", true), failIndex: -1, executeFailIndex: -1}
	observer := &effectObserverFixture{
		descriptor: testEffectExtensionDescriptor(t, "metrics-observer", harness.ExtensionKindObserver, harness.ExtensionCriticalityNonCritical),
		panicValue: "private provider payload must not escape",
	}
	sink, err := NewMemoryEffectObserverDiagnosticSink(8)
	if err != nil {
		t.Fatal(err)
	}
	runtime := newEffectRuntimeWithTestExtensions(t, handler, nil, []harnessports.EffectObserver{observer}, sink)

	if _, err = runtime.RunBatch(t.Context(), session, testEffectRequests(t, 10, "observer-tool"), EffectDecisionParticipants{}); err != nil {
		t.Fatal(err)
	}
	if observer.calls != 1 || observer.items != 10 {
		t.Fatalf("observer calls=%d items=%d", observer.calls, observer.items)
	}
	for _, effect := range session.State().Effects() {
		if effect.State() != harness.EffectStateSucceeded {
			t.Fatalf("observer changed committed Effect %s to %s", effect.ID(), effect.State())
		}
	}
	diagnostics := sink.Snapshot()
	if len(diagnostics) != 1 || diagnostics[0].Code != "observer_panicked" || diagnostics[0].Critical || len(diagnostics[0].EffectIDs) != 10 {
		t.Fatalf("observer diagnostics=%+v", diagnostics)
	}
	if strings.Contains(fmt.Sprintf("%+v", diagnostics), "private provider") {
		t.Fatal("observer panic payload escaped into diagnostics")
	}
}
