package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	workerplatform "github.com/domainry/domainry-foundation/worker"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

type runExecutionSourceStub struct {
	name                   string
	mu                     sync.Mutex
	recoveries, executions int
	recovered              chan struct{}
	executed               chan RunExecutionLocator
	err                    error
	recoverErr             error
	executeErr             error
	wake                   func(RunExecutionLocator)
}

type validatingRunExecutionSource struct {
	*runExecutionSourceStub
	validationErr error
}

func (source *validatingRunExecutionSource) ValidateActiveRuns(context.Context) error {
	return source.validationErr
}

func (source *runExecutionSourceStub) Name() string { return source.name }
func (source *runExecutionSourceStub) BindRunExecutionWake(wake func(RunExecutionLocator)) error {
	source.mu.Lock()
	defer source.mu.Unlock()
	if source.wake != nil {
		return errors.New("wake already bound")
	}
	source.wake = wake
	return nil
}
func (source *runExecutionSourceStub) Recover(context.Context) (workerplatform.TickResult, error) {
	source.mu.Lock()
	source.recoveries++
	source.mu.Unlock()
	select {
	case source.recovered <- struct{}{}:
	default:
	}
	if source.recoverErr != nil {
		return workerplatform.TickResult{}, source.recoverErr
	}
	return workerplatform.TickResult{}, source.err
}
func (source *runExecutionSourceStub) Execute(_ context.Context, locator RunExecutionLocator) (workerplatform.TickResult, error) {
	source.mu.Lock()
	source.executions++
	source.mu.Unlock()
	select {
	case source.executed <- locator:
	default:
	}
	if source.executeErr != nil {
		return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, source.executeErr
	}
	return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, source.err
}

type correlatedCommitTestError struct {
	cause error
	facts agentexecution.CommitFailureCorrelation
}

func (failure correlatedCommitTestError) Error() string { return failure.cause.Error() }
func (failure correlatedCommitTestError) Unwrap() error { return failure.cause }
func (failure correlatedCommitTestError) HarnessCommitFailureCorrelation() agentexecution.CommitFailureCorrelation {
	return failure.facts
}

func newRunExecutionSourceStub(name string) *runExecutionSourceStub {
	return &runExecutionSourceStub{name: name, recovered: make(chan struct{}, 8), executed: make(chan RunExecutionLocator, 8)}
}

func TestRunExecutionRuntimeOwnsRecoveryAndWakeExecution(t *testing.T) {
	source := newRunExecutionSourceStub("task")
	runtime, err := NewRunExecutionRuntime(1, 10*time.Millisecond, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	select {
	case <-source.recovered:
	case <-time.After(time.Second):
		t.Fatal("durable recovery did not start")
	}
	locator := RunExecutionLocator{Source: "task", TenantID: "tenant", RunID: "run"}
	runtime.Wake(locator)
	select {
	case got := <-source.executed:
		if got != locator {
			t.Fatalf("executed locator=%+v want=%+v", got, locator)
		}
	case <-time.After(time.Second):
		t.Fatal("wake did not reach the registered source")
	}
	if err = runtime.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestRunExecutionRuntimeRejectsDuplicateSourcesAndPreservesCause(t *testing.T) {
	first, second := newRunExecutionSourceStub("task"), newRunExecutionSourceStub("task")
	if _, err := NewRunExecutionRuntime(1, time.Second, first, second); err == nil {
		t.Fatal("duplicate source was accepted")
	}
	cause := errors.New("claim failed")
	first.err = cause
	runtime, err := NewRunExecutionRuntime(1, time.Second, first)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	if _, err = runtime.execute(t.Context(), RunExecutionLocator{Source: "task", RunID: "run"}); !errors.Is(err, cause) {
		t.Fatalf("source cause was lost: %v", err)
	}
}

func TestRunExecutionRuntimeLogsCorrelatedCommitFailureOnceAtWorkerBoundary(t *testing.T) {
	cause := errors.New("raw-commit-error-secret")
	source := newRunExecutionSourceStub("task")
	source.executeErr = correlatedCommitTestError{cause: cause, facts: agentexecution.CommitFailureCorrelation{
		RunRef:         "run:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		DecisionDigest: harness.NewDigest([]byte("decision-secret")),
		EffectBatchRef: "effect_batch:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ReleaseDigest:  harness.NewDigest([]byte("release-secret")),
		LeaseOwnerRef:  "owner:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
		Signal:         harness.SignalKindDispatch, Fence: 7, EffectCount: 2,
	}}
	core, observed := observer.New(zap.DebugLevel)
	previous := zap.L()
	zap.ReplaceGlobals(zap.New(core))
	t.Cleanup(func() { zap.ReplaceGlobals(previous) })

	runtime, err := NewRunExecutionRuntime(1, time.Hour, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	select {
	case <-source.recovered:
	case <-time.After(time.Second):
		t.Fatal("initial recovery did not run")
	}
	runtime.Wake(RunExecutionLocator{Source: "task", TenantID: "tenant-secret", RunID: "run-secret"})
	select {
	case <-source.executed:
	case <-time.After(time.Second):
		t.Fatal("correlated failure execution did not run")
	}
	deadline := time.Now().Add(time.Second)
	for observed.FilterMessage("harness_commit_failed").Len() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if err = runtime.Close(); err != nil {
		t.Fatal(err)
	}
	entries := observed.All()
	if len(entries) != 1 || entries[0].Message != "harness_commit_failed" {
		t.Fatalf("worker emitted duplicate or unexpected failure logs: %+v", entries)
	}
	fields := entries[0].ContextMap()
	for _, key := range []string{"run_ref", "decision_ref", "effect_batch_ref", "release_ref", "lease_owner_ref", "fence", "signal", "effect_count"} {
		if value, found := fields[key]; !found || strings.TrimSpace(valueString(value)) == "" {
			t.Fatalf("worker Harness failure field %q is missing: %+v", key, fields)
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"raw-commit-error-secret", "tenant-secret", "run-secret", "decision-secret", "release-secret"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("worker Harness failure log leaked %q: %s", forbidden, encoded)
		}
	}
	if snapshot := runtime.AgentRuntimeMonitoringSnapshot(); snapshot.HarnessCommitFailures != 1 {
		t.Fatalf("handled Harness commit failures = %d, want 1", snapshot.HarnessCommitFailures)
	}
}

func valueString(value any) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func TestRunExecutionRuntimeRejectsStartupWhenActiveSnapshotsNeedOtherHandlers(t *testing.T) {
	cause := errors.New("active snapshot handler digest mismatch")
	source := &validatingRunExecutionSource{runExecutionSourceStub: newRunExecutionSourceStub("task"), validationErr: cause}
	runtime, err := NewRunExecutionRuntime(1, time.Second, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); !errors.Is(err, cause) {
		t.Fatalf("startup validation cause was lost: %v", err)
	}
	select {
	case <-source.recovered:
		t.Fatal("worker started before active snapshot validation")
	default:
	}
}

func TestRunExecutionSourceSlotBindsOnceAfterRuntimeStart(t *testing.T) {
	slot, err := NewRunExecutionSourceSlot("conversation")
	if err != nil {
		t.Fatal(err)
	}
	runtime, err := NewRunExecutionRuntime(1, time.Hour, slot)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	source := newRunExecutionSourceStub("conversation")
	if err = slot.Bind(source); err != nil {
		t.Fatal(err)
	}
	if err = slot.Bind(newRunExecutionSourceStub("conversation")); err == nil {
		t.Fatal("source slot allowed hot replacement")
	}
	source.mu.Lock()
	wake := source.wake
	source.mu.Unlock()
	if wake == nil {
		t.Fatal("late-bound source did not inherit the Runtime wake port")
	}
	wake(RunExecutionLocator{Source: "conversation", RunID: "run"})
	select {
	case <-source.executed:
	case <-time.After(time.Second):
		t.Fatal("late-bound source was not executed")
	}
}

type blockingRunExecutionSource struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
}

type laneProbeRunExecutionSource struct {
	name    string
	entered chan RunExecutionLocator
	release chan struct{}
}

func (source *laneProbeRunExecutionSource) Name() string { return source.name }
func (*laneProbeRunExecutionSource) Recover(context.Context) (workerplatform.TickResult, error) {
	return workerplatform.TickResult{}, nil
}
func (source *laneProbeRunExecutionSource) Execute(ctx context.Context, locator RunExecutionLocator) (workerplatform.TickResult, error) {
	select {
	case source.entered <- locator:
	case <-ctx.Done():
		return workerplatform.TickResult{}, ctx.Err()
	}
	select {
	case <-source.release:
		return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, nil
	case <-ctx.Done():
		return workerplatform.TickResult{}, ctx.Err()
	}
}

func TestRunExecutionRuntimeReservesInteractiveLaneFromLongTasks(t *testing.T) {
	tasks := &laneProbeRunExecutionSource{name: taskRunExecutionSource, entered: make(chan RunExecutionLocator, 2), release: make(chan struct{}, 2)}
	interactive := &laneProbeRunExecutionSource{name: interactiveRunExecutionSource, entered: make(chan RunExecutionLocator, 1), release: make(chan struct{}, 1)}
	if _, err := NewRunExecutionRuntime(1, time.Hour, tasks, interactive); err == nil {
		t.Fatal("one shared worker accepted Task plus Interactive sources without a latency reserve")
	}
	runtime, err := NewRunExecutionRuntime(2, time.Hour, tasks, interactive)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runtime.Close() })
	runtime.Wake(RunExecutionLocator{Source: taskRunExecutionSource, TenantID: "tenant", RunID: "long-task-1"})
	runtime.Wake(RunExecutionLocator{Source: taskRunExecutionSource, TenantID: "tenant", RunID: "long-task-2"})
	select {
	case first := <-tasks.entered:
		if first.RunID != "long-task-1" {
			t.Fatalf("first Task=%q", first.RunID)
		}
	case <-time.After(time.Second):
		t.Fatal("long Task did not occupy the general lane")
	}
	select {
	case second := <-tasks.entered:
		t.Fatalf("second long Task entered reserved capacity: %+v", second)
	case <-time.After(20 * time.Millisecond):
	}
	runtime.Wake(RunExecutionLocator{Source: interactiveRunExecutionSource, TenantID: "tenant", RunID: "interactive-1"})
	select {
	case value := <-interactive.entered:
		if value.RunID != "interactive-1" {
			t.Fatalf("Interactive Run=%q", value.RunID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Interactive Run waited behind long Tasks")
	}
	interactive.release <- struct{}{}
	tasks.release <- struct{}{}
}

func TestRunExecutionRuntimeAcceptsProductionReadinessWorkerBoundary(t *testing.T) {
	source := &runExecutionSourceStub{name: "task"}
	if _, err := NewRunExecutionRuntime(128, time.Second, source); err != nil {
		t.Fatalf("128 workers rejected: %v", err)
	}
	if _, err := NewRunExecutionRuntime(129, time.Second, source); err == nil {
		t.Fatal("129 workers accepted above the supported boundary")
	}
}

func (*blockingRunExecutionSource) Name() string { return "blocking" }
func (source *blockingRunExecutionSource) Recover(ctx context.Context) (workerplatform.TickResult, error) {
	select {
	case source.entered <- struct{}{}:
	default:
	}
	select {
	case <-source.release:
		close(source.exited)
		return workerplatform.TickResult{Worked: true, ProcessedCount: 1}, nil
	case <-ctx.Done():
		close(source.exited)
		return workerplatform.TickResult{}, ctx.Err()
	}
}
func (source *blockingRunExecutionSource) Execute(ctx context.Context, _ RunExecutionLocator) (workerplatform.TickResult, error) {
	return source.Recover(ctx)
}

func TestRunExecutionRuntimeDrainStopsClaimsAndWaitsForDurableBoundary(t *testing.T) {
	source := &blockingRunExecutionSource{entered: make(chan struct{}, 1), release: make(chan struct{}), exited: make(chan struct{})}
	runtime, err := NewRunExecutionRuntime(1, time.Hour, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.entered:
	case <-time.After(time.Second):
		t.Fatal("source operation did not enter")
	}
	drained := make(chan error, 1)
	go func() {
		report, drainErr := runtime.Drain(t.Context())
		if drainErr == nil && (report.ActiveAtStart != 1 || report.ActiveRemaining != 0 || report.TimedOut) {
			drainErr = errors.New("invalid drain report")
		}
		drained <- drainErr
	}()
	runtime.Wake(RunExecutionLocator{Source: "blocking", RunID: "must-not-claim"})
	select {
	case err = <-drained:
		t.Fatalf("drain returned before active operation reached its boundary: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(source.release)
	if err = <-drained; err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.exited:
	default:
		t.Fatal("drain completed before source returned")
	}
}

func TestRunExecutionRuntimeDrainTimeoutCancelsActiveOperationAndReturnsEvidence(t *testing.T) {
	source := &blockingRunExecutionSource{entered: make(chan struct{}, 1), release: make(chan struct{}), exited: make(chan struct{})}
	runtime, err := NewRunExecutionRuntime(1, time.Hour, source)
	if err != nil {
		t.Fatal(err)
	}
	if err = runtime.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-source.entered:
	case <-time.After(time.Second):
		t.Fatal("source operation did not enter")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	report, err := runtime.Drain(ctx)
	var failure *RunExecutionDrainError
	if !errors.As(err, &failure) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("drain timeout was not preserved: report=%+v err=%v", report, err)
	}
	if !report.TimedOut || report.ActiveAtStart != 1 {
		t.Fatalf("drain timeout evidence=%+v", report)
	}
	select {
	case <-source.exited:
	case <-time.After(time.Second):
		t.Fatal("timed-out drain did not cancel active operation")
	}
	if err = runtime.Close(); err != nil {
		t.Fatal(err)
	}
}
