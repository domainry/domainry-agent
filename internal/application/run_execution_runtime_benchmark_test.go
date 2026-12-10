package application

import (
	"context"
	"fmt"
	"testing"
	"time"

	workerplatform "github.com/domainry/domainry-foundation/worker"
)

const runExecutionBenchmarkWindow = 4096

type runExecutionBenchmarkSource struct {
	name      string
	completed chan<- struct{}
	entered   chan<- struct{}
	release   <-chan struct{}
}

func (source *runExecutionBenchmarkSource) Name() string { return source.name }

func (*runExecutionBenchmarkSource) Recover(context.Context) (workerplatform.TickResult, error) {
	return workerplatform.TickResult{}, nil
}

func (source *runExecutionBenchmarkSource) Execute(ctx context.Context, _ RunExecutionLocator) (workerplatform.TickResult, error) {
	if source.entered != nil {
		select {
		case source.entered <- struct{}{}:
		case <-ctx.Done():
			return workerplatform.TickResult{}, ctx.Err()
		}
	}
	if source.release != nil {
		select {
		case <-source.release:
		case <-ctx.Done():
			return workerplatform.TickResult{}, ctx.Err()
		}
	}
	if source.completed != nil {
		select {
		case source.completed <- struct{}{}:
		case <-ctx.Done():
			return workerplatform.TickResult{}, ctx.Err()
		}
	}
	return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, nil
}

func BenchmarkRunExecutionRuntime(b *testing.B) {
	b.Run("task_only", func(b *testing.B) {
		benchmarkRunExecutionWakeups(b, 16, []string{taskRunExecutionSource}, func(int) string { return taskRunExecutionSource })
	})
	b.Run("interactive_only", func(b *testing.B) {
		benchmarkRunExecutionWakeups(b, 16, []string{interactiveRunExecutionSource}, func(int) string { return interactiveRunExecutionSource })
	})
	b.Run("mixed", func(b *testing.B) {
		names := []string{taskRunExecutionSource, conversationRunExecutionSource, interactiveRunExecutionSource}
		benchmarkRunExecutionWakeups(b, 16, names, func(index int) string { return names[index%len(names)] })
	})
	b.Run("general_lane_saturated", benchmarkRunExecutionInteractiveReserve)
}

func benchmarkRunExecutionWakeups(b *testing.B, workers int, names []string, sourceAt func(int) string) {
	b.Helper()
	completed := make(chan struct{}, runExecutionBenchmarkWindow)
	sources := make([]RunExecutionSource, len(names))
	for index, name := range names {
		sources[index] = &runExecutionBenchmarkSource{name: name, completed: completed}
	}
	runtime := startRunExecutionBenchmarkRuntime(b, workers, sources...)
	b.ReportAllocs()
	b.ResetTimer()
	benchmarkRunExecutionWindowed(b, runtime, completed, sourceAt)
	b.StopTimer()
	if err := runtime.Close(); err != nil {
		b.Fatal(err)
	}
}

func benchmarkRunExecutionInteractiveReserve(b *testing.B) {
	const workers = 16
	completed := make(chan struct{}, runExecutionBenchmarkWindow)
	entered := make(chan struct{}, workers-1)
	release := make(chan struct{})
	task := &runExecutionBenchmarkSource{name: taskRunExecutionSource, entered: entered, release: release}
	interactive := &runExecutionBenchmarkSource{name: interactiveRunExecutionSource, completed: completed}
	runtime := startRunExecutionBenchmarkRuntime(b, workers, task, interactive)
	for index := 0; index < workers-1; index++ {
		runtime.Wake(RunExecutionLocator{Source: taskRunExecutionSource, TenantID: "benchmark", RunID: fmt.Sprintf("blocking-%02d", index)})
	}
	for index := 0; index < workers-1; index++ {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			b.Fatal("general worker did not enter the saturated source")
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	benchmarkRunExecutionWindowed(b, runtime, completed, func(int) string { return interactiveRunExecutionSource })
	b.StopTimer()
	close(release)
	if err := runtime.Close(); err != nil {
		b.Fatal(err)
	}
}

func benchmarkRunExecutionWindowed(b *testing.B, runtime *RunExecutionRuntime, completed <-chan struct{}, sourceAt func(int) string) {
	b.Helper()
	for offset := 0; offset < b.N; {
		count := min(runExecutionBenchmarkWindow, b.N-offset)
		for index := 0; index < count; index++ {
			sequence := offset + index
			runtime.Wake(RunExecutionLocator{
				Source: sourceAt(sequence), TenantID: "benchmark", RunID: fmt.Sprintf("run-%08d", sequence),
			})
		}
		timeout := time.NewTimer(5 * time.Second)
		for index := 0; index < count; index++ {
			select {
			case <-completed:
			case <-timeout.C:
				b.Fatal("Run execution benchmark did not drain its committed wakeups")
			}
		}
		if !timeout.Stop() {
			select {
			case <-timeout.C:
			default:
			}
		}
		offset += count
	}
}

func startRunExecutionBenchmarkRuntime(b *testing.B, workers int, sources ...RunExecutionSource) *RunExecutionRuntime {
	b.Helper()
	runtime, err := NewRunExecutionRuntime(workers, time.Hour, sources...)
	if err != nil {
		b.Fatal(err)
	}
	if err = runtime.Start(context.Background()); err != nil {
		b.Fatal(err)
	}
	return runtime
}
