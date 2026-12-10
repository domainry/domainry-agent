package execution

import (
	"context"
	"fmt"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const effectDAGBenchmarkWidth = 64

type effectDAGBenchmarkHandler struct {
	descriptor harnessports.EffectDescriptor
}

func (handler *effectDAGBenchmarkHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *effectDAGBenchmarkHandler) Prepare(_ context.Context, request harness.EffectRequest) (harness.PreparedEffect, error) {
	return dispatcherPreparedEffect(request, handler.descriptor)
}

func (*effectDAGBenchmarkHandler) Execute(_ context.Context, effect harness.PreparedEffect) (harnessports.EffectResult, error) {
	return dispatcherEffectResult(effect.Request())
}

func BenchmarkEffectDAG(b *testing.B) {
	readDescriptor := effectDAGBenchmarkDescriptor(b, "dag-read", harness.EffectMutabilityRead, false)
	writeDescriptor := effectDAGBenchmarkDescriptor(b, "dag-write", harness.EffectMutabilityWrite, false)
	readDispatcher := effectDAGBenchmarkDispatcher(b, &effectDAGBenchmarkHandler{descriptor: readDescriptor})
	writeDispatcher := effectDAGBenchmarkDispatcher(b, &effectDAGBenchmarkHandler{descriptor: writeDescriptor})

	b.Run("independent_reads", func(b *testing.B) {
		requests := effectDAGBenchmarkRequests(b, readDescriptor, nil)
		benchmarkEffectDAGCompile(b, readDispatcher, requests)
	})
	b.Run("conflicting_writes", func(b *testing.B) {
		requests := effectDAGBenchmarkRequests(b, writeDescriptor, nil)
		benchmarkEffectDAGCompile(b, writeDispatcher, requests)
	})
	b.Run("dependency_chain", func(b *testing.B) {
		requests := effectDAGBenchmarkRequests(b, readDescriptor, func(index int) []harness.EffectID {
			if index == 0 {
				return nil
			}
			return []harness.EffectID{effectDAGBenchmarkID(index - 1)}
		})
		benchmarkEffectDAGCompile(b, readDispatcher, requests)
	})
	b.Run("wide_dag", func(b *testing.B) {
		requests := effectDAGBenchmarkRequests(b, readDescriptor, func(index int) []harness.EffectID {
			const roots = 16
			if index < roots {
				return nil
			}
			return []harness.EffectID{effectDAGBenchmarkID(index % roots)}
		})
		benchmarkEffectDAGCompile(b, readDispatcher, requests)
	})
	b.Run("batch_handler", func(b *testing.B) {
		descriptor := effectDAGBenchmarkDescriptor(b, "dag-batch", harness.EffectMutabilityRead, true)
		handler := &batchDispatcherHandler{descriptor: descriptor, failIndex: -1, executeFailIndex: -1}
		dispatcher := effectDAGBenchmarkDispatcher(b, handler)
		requests := effectDAGBenchmarkRequests(b, descriptor, nil)
		ctx := context.Background()
		b.ReportAllocs()
		b.ResetTimer()
		for index := 0; index < b.N; index++ {
			preparation, err := dispatcher.PrepareBatch(ctx, requests)
			if err != nil {
				b.Fatal(err)
			}
			prepared := make([]harness.PreparedEffect, len(preparation))
			for item := range preparation {
				if preparation[item].Err != nil {
					b.Fatal(preparation[item].Err)
				}
				prepared[item] = preparation[item].Prepared
			}
			outcomes, err := dispatcher.ExecuteBatch(ctx, prepared)
			if err != nil {
				b.Fatal(err)
			}
			if len(outcomes) != len(requests) {
				b.Fatalf("outcomes=%d want=%d", len(outcomes), len(requests))
			}
		}
	})
}

func benchmarkEffectDAGCompile(b *testing.B, dispatcher *EffectDispatcher, requests []harness.EffectRequest) {
	b.Helper()
	b.ReportAllocs()
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		planned, err := dispatcher.CompileBatch(requests)
		if err != nil {
			b.Fatal(err)
		}
		if len(planned) != len(requests) {
			b.Fatalf("planned=%d want=%d", len(planned), len(requests))
		}
	}
}

func effectDAGBenchmarkDispatcher(b *testing.B, handler harnessports.EffectHandler) *EffectDispatcher {
	b.Helper()
	registry, err := harnessports.NewEffectRegistry(handler)
	if err != nil {
		b.Fatal(err)
	}
	dispatcher, err := NewEffectDispatcher(registry)
	if err != nil {
		b.Fatal(err)
	}
	return dispatcher
}

func effectDAGBenchmarkDescriptor(b *testing.B, key string, mutability harness.EffectMutability, batch bool) harnessports.EffectDescriptor {
	b.Helper()
	idempotency := harnessports.EffectIdempotencyKey
	cancellation := harnessports.EffectCancellationCooperative
	timeout := harnessports.EffectTimeoutCooperative
	if mutability == harness.EffectMutabilityWrite {
		idempotency = harnessports.EffectIdempotencyReconcile
		cancellation = harnessports.EffectCancellationUncertain
		timeout = harnessports.EffectTimeoutUncertain
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindTool, HandlerKey: key, Version: "1", ResourceClass: "benchmark",
		Mutability: mutability, Idempotency: idempotency, CommitPoint: "request_sent", Cancellation: cancellation, Timeout: timeout,
		SupportsBatchPrepare: batch, SupportsBatchExecute: batch,
	})
	if err != nil {
		b.Fatal(err)
	}
	return descriptor
}

func effectDAGBenchmarkRequests(b *testing.B, descriptor harnessports.EffectDescriptor, dependencies func(int) []harness.EffectID) []harness.EffectRequest {
	b.Helper()
	requests := make([]harness.EffectRequest, effectDAGBenchmarkWidth)
	for index := range requests {
		input, err := harness.FreezeInputSnapshot("benchmark.effect-input", 1, map[string]any{"index": index})
		if err != nil {
			b.Fatal(err)
		}
		request := harness.EffectRequest{
			ID: effectDAGBenchmarkID(index), IdempotencyKey: fmt.Sprintf("benchmark:%03d", index),
			Kind: descriptor.Kind(), HandlerKey: descriptor.HandlerKey(), HandlerVersion: descriptor.Version(), Input: input,
		}
		if dependencies != nil {
			schedule, scheduleErr := harness.NewEffectSchedule(harness.EffectScheduleSpec{
				Mutability: descriptor.Mutability(), Dependencies: dependencies(index),
			})
			if scheduleErr != nil {
				b.Fatal(scheduleErr)
			}
			request.Schedule = &schedule
		}
		requests[index] = request
	}
	return requests
}

func effectDAGBenchmarkID(index int) harness.EffectID {
	return harness.EffectID(fmt.Sprintf("effect-%03d", index))
}
