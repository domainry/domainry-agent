package harness

import (
	"fmt"
	"testing"
)

var benchmarkKernelDecision Decision

func BenchmarkStateMachineKernelTransition(b *testing.B) {
	kernel := NewStateMachineKernel()
	state, err := NewState("benchmark-start")
	if err != nil {
		b.Fatal(err)
	}
	signal := StartSignal{Sequence: 1, OccurredAt: 1}
	b.ReportAllocs()
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		decision, advanceErr := kernel.Advance(state, signal)
		if advanceErr != nil {
			b.Fatal(advanceErr)
		}
		benchmarkKernelDecision = decision
	}
}

func BenchmarkStateMachineKernelEffectLifecycle(b *testing.B) {
	for _, size := range []int{1, 10, 100} {
		b.Run(fmt.Sprintf("effects_%03d", size), func(b *testing.B) {
			benchmarkStateMachineKernelEffectLifecycle(b, size)
		})
	}
}

func benchmarkStateMachineKernelEffectLifecycle(b *testing.B, size int) {
	b.Helper()
	kernel := NewStateMachineKernel()
	state, err := NewState("benchmark-effects")
	if err != nil {
		b.Fatal(err)
	}
	input, err := FreezeInputSnapshot("benchmark.effect", 1, map[string]any{"value": "stable"})
	if err != nil {
		b.Fatal(err)
	}
	result, err := FreezeInputSnapshot("benchmark.result", 1, map[string]any{"value": "stable"})
	if err != nil {
		b.Fatal(err)
	}
	receipt, err := NewEffectReceipt(EffectReceiptSpec{Result: result})
	if err != nil {
		b.Fatal(err)
	}
	effects := make([]EffectRequest, size)
	effectIDs := make([]EffectID, size)
	settlements := make([]EffectSettlement, size)
	for index := range effects {
		effectID := EffectID(fmt.Sprintf("benchmark-effect-%03d", index))
		effects[index] = EffectRequest{
			ID: effectID, IdempotencyKey: fmt.Sprintf("benchmark:%03d", index), Kind: EffectKindTool,
			HandlerKey: "benchmark-tool", HandlerVersion: "1", Input: input,
		}
		effectIDs[index] = effectID
		settlements[index] = EffectSettlement{EffectID: effectID, Outcome: EffectOutcomeSucceeded, Receipt: &receipt}
	}
	b.ReportAllocs()
	b.ReportMetric(float64(size), "effects/op")
	b.ResetTimer()
	for iteration := 0; iteration < b.N; iteration++ {
		started, advanceErr := kernel.Advance(state, StartSignal{Sequence: 1, OccurredAt: 1})
		if advanceErr != nil {
			b.Fatal(advanceErr)
		}
		dispatched, advanceErr := kernel.Advance(started.Transition.After, DispatchSignal{Sequence: 2, OccurredAt: 2, Requests: effects})
		if advanceErr != nil {
			b.Fatal(advanceErr)
		}
		executing, advanceErr := kernel.Advance(dispatched.Transition.After, EffectsStartedSignal{Sequence: 3, OccurredAt: 3, EffectIDs: effectIDs})
		if advanceErr != nil {
			b.Fatal(advanceErr)
		}
		settled, advanceErr := kernel.Advance(executing.Transition.After, EffectsSettledSignal{Sequence: 4, OccurredAt: 4, Settlements: settlements})
		if advanceErr != nil {
			b.Fatal(advanceErr)
		}
		benchmarkKernelDecision = settled
	}
}
