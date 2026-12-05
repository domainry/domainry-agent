package harness

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

func TestInputSnapshotIsCanonicalContentAddressedAndImmutable(t *testing.T) {
	left, err := NewInputSnapshot("test.input", 1, []byte(`{"b":2,"a":1}`))
	if err != nil {
		t.Fatal(err)
	}
	right, err := NewInputSnapshot("test.input", 1, []byte("{\n  \"a\": 1, \"b\": 2\n}"))
	if err != nil {
		t.Fatal(err)
	}
	if left.Digest() != right.Digest() || string(left.Payload()) != `{"a":1,"b":2}` {
		t.Fatalf("snapshot is not canonical: left=%s right=%s payload=%s", left.Digest(), right.Digest(), left.Payload())
	}
	mutable := left.Payload()
	mutable[0] = '['
	if !left.Valid() || string(left.Payload()) != `{"a":1,"b":2}` {
		t.Fatal("caller mutated frozen snapshot payload")
	}
	raw, err := json.Marshal(left)
	if err != nil {
		t.Fatal(err)
	}
	var restored InputSnapshot
	if err = json.Unmarshal(raw, &restored); err != nil || restored.Digest() != left.Digest() || string(restored.Payload()) != string(left.Payload()) {
		t.Fatalf("snapshot round trip failed: restored=%+v err=%v", restored, err)
	}
	var wire map[string]any
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	wire["digest"] = string(NewDigest([]byte("tampered")))
	tampered, _ := json.Marshal(wire)
	if err = json.Unmarshal(tampered, &restored); !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatal("tampered snapshot digest was accepted", err)
	}
	if _, err = NewInputSnapshot("test.input", 1, []byte(`{"key":1,"key":2}`)); !errors.Is(err, ErrSnapshotInvalid) {
		t.Fatal("ambiguous duplicate JSON object key was accepted", err)
	}
}

func TestRunPolicySnapshotFreezesRetryPolicyIntoIdentity(t *testing.T) {
	firstRetry, err := NewRetryPolicy(RetryPolicySpec{MaxAttempts: 3, BaseDelayMillis: 100, MaxDelayMillis: 1_000, JitterBasisPoints: 1_000, MaxElapsedMillis: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	secondRetry, err := NewRetryPolicy(RetryPolicySpec{MaxAttempts: 3, BaseDelayMillis: 200, MaxDelayMillis: 1_000, JitterBasisPoints: 1_000, MaxElapsedMillis: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	first, err := NewRunPolicySnapshotWithRetryPolicy("policy-1", map[string]any{"max_steps": 4}, firstRetry, DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewRunPolicySnapshotWithRetryPolicy("policy-1", map[string]any{"max_steps": 4}, secondRetry, DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest() == second.Digest() || first.Snapshot().Digest() != second.Snapshot().Digest() {
		t.Fatalf("retry policy was not isolated in Run identity: first=%s second=%s", first.Digest(), second.Digest())
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var restored RunPolicySnapshot
	if err = json.Unmarshal(raw, &restored); err != nil || !restored.Valid() || restored.Digest() != first.Digest() || restored.RetryPolicy() != firstRetry {
		t.Fatalf("restored policy=%+v err=%v", restored, err)
	}
}

func TestRunPolicySnapshotFreezesBudgetPolicyIntoIdentity(t *testing.T) {
	firstSpec := UnlimitedBudgetPolicy().Spec()
	firstSpec.MaxToolCalls = 4
	firstBudget, _ := NewBudgetPolicy(firstSpec)
	secondSpec := firstSpec
	secondSpec.MaxToolCalls = 5
	secondBudget, _ := NewBudgetPolicy(secondSpec)
	first, err := NewRunPolicySnapshotWithPolicies("policy-budget", map[string]any{"name": "budget"}, NoRetryPolicy(), firstBudget, DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewRunPolicySnapshotWithPolicies("policy-budget", map[string]any{"name": "budget"}, NoRetryPolicy(), secondBudget, DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest() == second.Digest() || first.Snapshot().Digest() != second.Snapshot().Digest() {
		t.Fatalf("budget policy was not isolated in Run identity: first=%s second=%s", first.Digest(), second.Digest())
	}
	raw, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	var restored RunPolicySnapshot
	if err = json.Unmarshal(raw, &restored); err != nil || restored.BudgetPolicy().Spec() != firstBudget.Spec() {
		t.Fatalf("restored=%+v err=%v", restored.BudgetPolicy().Spec(), err)
	}
}

func TestRunEnvelopeSupportsEveryModeWithoutProductDTOs(t *testing.T) {
	typeOfEnvelope := reflect.TypeOf(RunEnvelope{})
	expectedFields := []string{"id", "mode", "input", "spec", "policy", "parent"}
	if typeOfEnvelope.NumField() != len(expectedFields) {
		t.Fatalf("RunEnvelope became a mode-specific God DTO: fields=%d", typeOfEnvelope.NumField())
	}
	for index, name := range expectedFields {
		if typeOfEnvelope.Field(index).Name != name {
			t.Fatalf("RunEnvelope field %d = %s, want %s", index, typeOfEnvelope.Field(index).Name, name)
		}
	}
	input, err := FreezeInputSnapshot("test.run-input", 1, map[string]any{"instruction": "bounded"})
	if err != nil {
		t.Fatal(err)
	}
	ref := func(key string) SnapshotRef {
		return SnapshotRef{Key: key, Version: "1", Digest: NewDigest([]byte(key))}
	}
	spec, err := NewHarnessSpecSnapshot(ref("agent"), ref("model"), ref("tools"), DisabledMemoryPolicy(), NewDigest([]byte("test-handler")))
	if err != nil {
		t.Fatal(err)
	}
	policy, err := NewRunPolicySnapshot("policy-1", map[string]any{"max_steps": 4}, DisabledMemoryPolicy())
	if err != nil {
		t.Fatal(err)
	}
	supervision, err := NewSupervisionPolicy(JoinPolicyCollectAll, 8, 32, 4, 320)
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []RunMode{RunModeInteractive, RunModeTask, RunModeBackground, RunModeDelegated} {
		t.Run(string(mode), func(t *testing.T) {
			var parent *RunReference
			if mode == RunModeDelegated {
				parent = &RunReference{Kind: RunRelationSupervised, Namespace: "conversation", ScopeKey: "scope", RunID: "parent", EffectID: "delegate-effect", DelegatedCostUnits: 10, Supervision: &supervision}
			}
			envelope, err := NewRunEnvelope(RunID("run-"+string(mode)), mode, input, spec, policy, parent)
			if err != nil {
				t.Fatal(err)
			}
			clone := envelope.Clone()
			payload := clone.Input().Payload()
			payload[0] = '['
			if !envelope.Input().Valid() || !clone.Input().Valid() || envelope.Spec().Digest() != spec.Digest() || envelope.Policy().Digest() != policy.Digest() || envelope.Policy().Snapshot().Digest() != policy.Snapshot().Digest() {
				t.Fatal("cloning exposed frozen input bytes")
			}
			returnedSpec := envelope.Spec()
			returnedSpec.agent.Key = "mutated"
			returnedPolicy := envelope.Policy()
			returnedPolicy.revision = "mutated"
			if envelope.Spec().Agent().Key != "agent" || envelope.Policy().Revision() != "policy-1" {
				t.Fatal("caller mutated frozen spec or policy")
			}
			if returned := envelope.Parent(); returned != nil {
				returned.RunID = "mutated"
				if envelope.Parent().RunID != "parent" {
					t.Fatal("caller mutated frozen parent reference")
				}
			}
			raw, err := json.Marshal(envelope)
			if err != nil {
				t.Fatal(err)
			}
			var restored RunEnvelope
			if err = json.Unmarshal(raw, &restored); err != nil || restored.ID() != envelope.ID() || restored.Spec().Digest() != envelope.Spec().Digest() {
				t.Fatalf("Run envelope round trip failed: err=%v", err)
			}
			var wire map[string]any
			if err = json.Unmarshal(raw, &wire); err != nil {
				t.Fatal(err)
			}
			policyWire, ok := wire["policy"].(map[string]any)
			if !ok {
				t.Fatal("Run envelope policy wire is not an object")
			}
			policyWire["revision"] = "policy-tampered"
			tampered, err := json.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			if err = json.Unmarshal(tampered, &restored); !errors.Is(err, ErrSnapshotInvalid) {
				t.Fatalf("tampered policy revision was accepted: %v", err)
			}
		})
	}
	if _, err = NewRunEnvelope("same", RunModeDelegated, input, spec, policy, &RunReference{Kind: RunRelationSupervised, Namespace: "conversation", ScopeKey: "scope", RunID: "same", EffectID: "effect", DelegatedCostUnits: 10, Supervision: &supervision}); !errors.Is(err, ErrRunEnvelopeInvalid) {
		t.Fatal("self-parent run was accepted")
	}
	overBudget := &RunReference{Kind: RunRelationSupervised, Namespace: "conversation", ScopeKey: "scope", RunID: "parent", EffectID: "effect-over-budget", DelegatedCostUnits: supervision.MaxDelegatedCostUnits() + 1, Supervision: &supervision}
	if _, err = NewRunEnvelope("over-budget-child", RunModeDelegated, input, spec, policy, overBudget); !errors.Is(err, ErrRunEnvelopeInvalid) {
		t.Fatal("child allocation above the frozen delegated budget was accepted")
	}
	source := &RunReference{Kind: RunRelationSource, Namespace: "conversation", ScopeKey: "scope", RunID: "source", EffectID: "source-effect"}
	if _, err = NewRunEnvelope("source-child", RunModeBackground, input, spec, policy, source); err != nil {
		t.Fatalf("valid source relation rejected: %v", err)
	}
	source.Supervision = &supervision
	if _, err = NewRunEnvelope("source-child", RunModeBackground, input, spec, policy, source); !errors.Is(err, ErrRunEnvelopeInvalid) {
		t.Fatal("source relation accepted a supervision policy")
	}
}

func TestHarnessSpecFreezesReleaseDigestAndRejectsTampering(t *testing.T) {
	ref := func(key string) SnapshotRef {
		return SnapshotRef{Key: key, Version: "1", Digest: NewDigest([]byte(key))}
	}
	releaseDigest := NewDigest([]byte("formal-release"))
	spec, err := NewHarnessSpecSnapshotForRelease(ref("agent"), ref("model"), ref("tools"), DisabledMemoryPolicy(), NewDigest([]byte("handler")), releaseDigest)
	if err != nil || spec.ReleaseDigest() != releaseDigest {
		t.Fatalf("spec=%+v err=%v", spec, err)
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var restored HarnessSpecSnapshot
	if err = json.Unmarshal(raw, &restored); err != nil || restored.ReleaseDigest() != releaseDigest || restored.Digest() != spec.Digest() {
		t.Fatalf("restored release=%s digest=%s err=%v", restored.ReleaseDigest(), restored.Digest(), err)
	}
	var wire map[string]any
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	wire["release_digest"] = string(NewDigest([]byte("tampered-release")))
	tampered, _ := json.Marshal(wire)
	if err = json.Unmarshal(tampered, &restored); err == nil {
		t.Fatal("tampered Release digest was accepted without changing the HarnessSpec digest")
	}
}

func TestStateTransitionsAndEffectKindsAreCentralized(t *testing.T) {
	if !RunStateQueued.CanTransition(RunStateRunning) || RunStateQueued.CanTransition(RunStateCompleted) {
		t.Fatal("run transition table is invalid")
	}
	if !StepStateRunning.CanTransition(StepStateWaiting) || StepStateSucceeded.CanTransition(StepStateRunning) {
		t.Fatal("step transition table is invalid")
	}
	if !AttemptStateRunning.CanTransition(AttemptStateUncertain) || AttemptStateSucceeded.CanTransition(AttemptStateRunning) {
		t.Fatal("attempt transition table is invalid")
	}
	if !EffectStateExecuting.CanTransition(EffectStateUncertain) || EffectStateSucceeded.CanTransition(EffectStateExecuting) {
		t.Fatal("effect transition table is invalid")
	}
	for _, kind := range []EffectKind{EffectKindModel, EffectKindTool, EffectKindInteraction, EffectKindConfirmation, EffectKindReconciliation, EffectKindCode, EffectKindMemory, EffectKindDelivery} {
		if !kind.Valid() {
			t.Fatalf("effect kind %q is invalid", kind)
		}
	}
}
