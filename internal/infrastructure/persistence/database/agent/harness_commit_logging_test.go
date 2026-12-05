package agent

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

func TestHarnessCommitFailureCorrelationUsesOnlyOpaqueReferences(t *testing.T) {
	kernel := harness.NewStateMachineKernel()
	state, err := harness.NewState("customer-run-secret")
	if err != nil {
		t.Fatal(err)
	}
	started, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	input := harnessCommitTestInput(t, "test.safe-log", map[string]any{"prompt": "payload-secret"})
	effects := []harness.EffectRequest{
		{ID: "effect-customer-secret-a", IdempotencyKey: "idempotency-secret-a", Kind: harness.EffectKindModel, HandlerKey: "model", HandlerVersion: "1", Input: input},
		{ID: "effect-customer-secret-b", IdempotencyKey: "idempotency-secret-b", Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input},
	}
	decision, err := kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: effects})
	if err != nil {
		t.Fatal(err)
	}
	request := harnessCommitTestRequest("tenant-scope-secret", harness.LeaseFence{Owner: "worker-owner-secret", Token: 17}, decision)
	correlation := newHarnessCommitCorrelation(request)
	correlation.ReleaseDigest = harness.NewDigest([]byte("release-source-secret"))
	if correlation.RunRef == "" || !correlation.DecisionDigest.Valid() || correlation.EffectBatchRef == "" || !correlation.ReleaseDigest.Valid() || correlation.LeaseOwnerRef == "" || correlation.Fence != 17 || correlation.Signal != harness.SignalKindDispatch || correlation.EffectCount != 2 {
		t.Fatalf("Harness commit correlation is incomplete: %+v", correlation)
	}
	encoded, err := json.Marshal(correlation)
	if err != nil {
		t.Fatal(err)
	}
	logLine := string(encoded)
	for _, forbidden := range []string{
		"customer-run-secret", "tenant-scope-secret", "worker-owner-secret",
		"effect-customer-secret-a", "effect-customer-secret-b", "idempotency-secret",
		"payload-secret", "release-source-secret",
	} {
		if strings.Contains(logLine, forbidden) {
			t.Fatalf("Harness commit log leaked %q: %s", forbidden, logLine)
		}
	}
}

func TestHarnessCommitCorrelationFindsSettledEffectWithoutLoggingPayload(t *testing.T) {
	kernel := harness.NewStateMachineKernel()
	state, _ := harness.NewState("run-settlement-secret")
	started, _ := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	input := harnessCommitTestInput(t, "test.settlement-log", map[string]any{"value": "input-secret"})
	effect := harness.EffectRequest{ID: "effect-settlement-secret", IdempotencyKey: "settlement-idempotency-secret", Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input}
	dispatched, _ := kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []harness.EffectRequest{effect}})
	executing, _ := kernel.Advance(dispatched.Transition.After, harness.EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: effect.ID})
	result := harnessCommitTestInput(t, "test.settlement-result", map[string]any{"value": "result-secret"})
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result, ProviderOperation: "provider-operation", IdempotencyReceipt: "provider-receipt", ExternalVersion: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	settled, err := kernel.Advance(executing.Transition.After, harness.EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt})
	if err != nil {
		t.Fatal(err)
	}
	correlation := newHarnessCommitCorrelation(harnessCommitTestRequest("scope-secret", harness.LeaseFence{Owner: "owner-secret", Token: 3}, settled))
	if correlation.EffectCount != 1 || correlation.EffectRef == "" || correlation.EffectBatchRef != "" || strings.Contains(correlation.EffectRef, string(effect.ID)) {
		t.Fatalf("settlement Effect correlation is unsafe or incomplete: %+v", correlation)
	}
}
