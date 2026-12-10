package application

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-foundation/logging"
	workerplatform "github.com/domainry/domainry-foundation/worker"
)

// RunExecutionLocator is a lossy local wake hint. Durable queue state remains
// the source of truth, so a full process restart needs no in-memory replay.
type RunExecutionLocator struct {
	Source   string
	TenantID string
	RunID    string
}

func (locator RunExecutionLocator) valid() bool {
	return strings.TrimSpace(locator.Source) == locator.Source && locator.Source != "" && len(locator.Source) <= 64 &&
		strings.TrimSpace(locator.TenantID) == locator.TenantID && len(locator.TenantID) <= 255 &&
		strings.TrimSpace(locator.RunID) == locator.RunID && len(locator.RunID) <= 255
}

// RunExecutionSource owns one Run mode's Enterprise claim and projection
// adapter. Recover must claim at most one durable Run. Execute may use the
// locator as an optimization, but must still acquire the durable lease.
type RunExecutionSource interface {
	Name() string
	Recover(context.Context) (workerplatform.TickResult, error)
	Execute(context.Context, RunExecutionLocator) (workerplatform.TickResult, error)
}

type runExecutionWakeBinder interface {
	BindRunExecutionWake(func(RunExecutionLocator)) error
}

type runExecutionStartupValidator interface {
	ValidateActiveRuns(context.Context) error
}

type activeHarnessRuntimeValidator interface {
	ValidateActiveHarnessRuntime(context.Context, string, harness.Digest, harness.Digest) error
}

// RunExecutionSourceSlot reserves a startup source in the immutable Runtime
// topology when host-owned capabilities are bound later. It may be bound once
// and never replaced; before binding it is an idle source, not a fallback
// execution path.
type RunExecutionSourceSlot struct {
	name              string
	mu                sync.RWMutex
	wake              func(RunExecutionLocator)
	source            RunExecutionSource
	validationContext context.Context
}

func NewRunExecutionSourceSlot(name string) (*RunExecutionSourceSlot, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 64 {
		return nil, fmt.Errorf("Run execution source slot name is invalid")
	}
	return &RunExecutionSourceSlot{name: name}, nil
}

func (slot *RunExecutionSourceSlot) Name() string {
	if slot == nil {
		return ""
	}
	return slot.name
}

func (slot *RunExecutionSourceSlot) Bind(source RunExecutionSource) error {
	if slot == nil || source == nil || source.Name() != slot.name {
		return fmt.Errorf("Run execution source does not match slot")
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.source != nil {
		return fmt.Errorf("Run execution source slot %q is already bound", slot.name)
	}
	if slot.validationContext != nil {
		if validator, ok := source.(runExecutionStartupValidator); ok {
			if err := validator.ValidateActiveRuns(slot.validationContext); err != nil {
				return fmt.Errorf("validate Run execution source %q: %w", slot.name, err)
			}
		}
	}
	if binder, ok := source.(runExecutionWakeBinder); ok && slot.wake != nil {
		if err := binder.BindRunExecutionWake(slot.wake); err != nil {
			return fmt.Errorf("bind Run execution source %q wake: %w", slot.name, err)
		}
	}
	slot.source = source
	return nil
}

func (slot *RunExecutionSourceSlot) ValidateActiveRuns(ctx context.Context) error {
	if slot == nil || ctx == nil {
		return fmt.Errorf("Run execution source slot validation context is unavailable")
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	slot.validationContext = ctx
	if slot.source == nil {
		return nil
	}
	if validator, ok := slot.source.(runExecutionStartupValidator); ok {
		return validator.ValidateActiveRuns(ctx)
	}
	return nil
}

func (slot *RunExecutionSourceSlot) BindRunExecutionWake(wake func(RunExecutionLocator)) error {
	if slot == nil || wake == nil {
		return fmt.Errorf("Run execution source slot wake is incomplete")
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	if slot.wake != nil {
		return fmt.Errorf("Run execution source slot %q wake is already bound", slot.name)
	}
	if binder, ok := slot.source.(runExecutionWakeBinder); ok {
		if err := binder.BindRunExecutionWake(wake); err != nil {
			return fmt.Errorf("bind Run execution source %q wake: %w", slot.name, err)
		}
	}
	slot.wake = wake
	return nil
}

func (slot *RunExecutionSourceSlot) Recover(ctx context.Context) (workerplatform.TickResult, error) {
	slot.mu.RLock()
	source := slot.source
	slot.mu.RUnlock()
	if source == nil {
		return workerplatform.TickResult{}, nil
	}
	return source.Recover(ctx)
}

func (slot *RunExecutionSourceSlot) Execute(ctx context.Context, locator RunExecutionLocator) (workerplatform.TickResult, error) {
	slot.mu.RLock()
	source := slot.source
	slot.mu.RUnlock()
	if source == nil {
		return workerplatform.TickResult{}, nil
	}
	return source.Execute(ctx, locator)
}

// RunExecutionRuntime is the only execution supervisor started by Assembly.
// It owns one worker pool shared by every Run mode. Sources own business
// adaptation only; they do not create polling/recovery goroutines.
type RunExecutionRuntime struct {
	workers            int
	generalWorkers     int
	interactiveWorkers int
	recoveryInterval   time.Duration
	generalWakeups     chan RunExecutionLocator
	interactiveWakeups chan RunExecutionLocator
	sources            map[string]RunExecutionSource
	ordered            []RunExecutionSource
	generalSources     []RunExecutionSource
	interactiveSources []RunExecutionSource

	mu                  sync.Mutex
	cancel              context.CancelFunc
	phase               runExecutionRuntimePhase
	active              int
	generalActive       int
	interactiveActive   int
	idle                chan struct{}
	workersDone         chan struct{}
	drainStartedAt      time.Time
	drainTimeouts       uint64
	commitFailures      uint64
	wg                  sync.WaitGroup
	generalNext         atomic.Uint64
	interactiveNext     atomic.Uint64
	generalRecovery     runExecutionRecoveryLane
	interactiveRecovery runExecutionRecoveryLane
}

// runExecutionRecoveryLane prevents N idle Worker timers from turning one
// durable recovery probe into N concurrent database scans. A known dropped
// wakeup or observed backlog opens the lane for parallel recovery; a complete
// idle rotation closes it and restores one probe per recovery interval.
type runExecutionRecoveryLane struct {
	mu        sync.Mutex
	nextProbe time.Time
	draining  bool
}

func (lane *runExecutionRecoveryLane) begin(now time.Time, interval time.Duration) bool {
	if lane == nil {
		return true
	}
	lane.mu.Lock()
	defer lane.mu.Unlock()
	if lane.draining {
		return true
	}
	if now.Before(lane.nextProbe) {
		return false
	}
	lane.nextProbe = now.Add(interval)
	return true
}

func (lane *runExecutionRecoveryLane) markDraining() {
	if lane == nil {
		return
	}
	lane.mu.Lock()
	lane.draining = true
	lane.mu.Unlock()
}

func (lane *runExecutionRecoveryLane) markIdle(now time.Time, interval time.Duration) {
	if lane == nil {
		return
	}
	lane.mu.Lock()
	lane.draining = false
	lane.nextProbe = now.Add(interval)
	lane.mu.Unlock()
}

type runExecutionRuntimePhase uint8

// maxRunExecutionWorkers is the supported process-local capacity boundary.
// The production readiness matrix exercises 16, 64, and 128 workers; keep
// this limit shared with ConversationOptions validation so Assembly cannot
// accept a topology that the runtime later rejects.
const maxRunExecutionWorkers = 128

// runExecutionWakeBufferCapacity is deliberately independent of Worker count.
// The qualified capacity matrix admits up to 10,000 Runs before releasing the
// controlled Provider; changing Worker count must not silently change how many
// Runs use the committed-locator path versus durable recovery. The buffer stays
// bounded and recovery remains the source of truth after overflow or restart.
const runExecutionWakeBufferCapacity = 16 * 1024

const (
	runExecutionRuntimeStopped runExecutionRuntimePhase = iota
	runExecutionRuntimeRunning
	runExecutionRuntimeDraining
)

// RunExecutionDrainReport contains only low-cardinality lifecycle facts. The
// Runtime deliberately does not expose a Run, tenant or Effect identity.
type RunExecutionDrainReport struct {
	StartedAt       time.Time
	CompletedAt     time.Time
	ActiveAtStart   int
	ActiveRemaining int
	TimedOut        bool
}

// RunExecutionDrainError proves that shutdown was forced before every active
// source operation reached its durable boundary. Callers must not report a
// graceful shutdown when this error is returned.
type RunExecutionDrainError struct {
	Report RunExecutionDrainReport
	Cause  error
}

func (failure *RunExecutionDrainError) Error() string {
	if failure == nil {
		return "Run execution drain failed"
	}
	return fmt.Sprintf("Run execution drain timed out with %d active operation(s): %v", failure.Report.ActiveRemaining, failure.Cause)
}

func (failure *RunExecutionDrainError) Unwrap() error {
	if failure == nil {
		return nil
	}
	return failure.Cause
}

func NewRunExecutionRuntime(workers int, recoveryInterval time.Duration, sources ...RunExecutionSource) (*RunExecutionRuntime, error) {
	if workers < 1 || workers > maxRunExecutionWorkers || recoveryInterval <= 0 || len(sources) == 0 {
		return nil, fmt.Errorf("Run execution runtime configuration is invalid")
	}
	byName := make(map[string]RunExecutionSource, len(sources))
	names := make([]string, 0, len(sources))
	for _, source := range sources {
		if source == nil {
			return nil, fmt.Errorf("Run execution source is nil")
		}
		name := strings.TrimSpace(source.Name())
		if name == "" || name != source.Name() || len(name) > 64 {
			return nil, fmt.Errorf("Run execution source name is invalid")
		}
		if _, duplicate := byName[name]; duplicate {
			return nil, fmt.Errorf("duplicate Run execution source %q", name)
		}
		byName[name] = source
		names = append(names, name)
	}
	sort.Strings(names)
	ordered := make([]RunExecutionSource, len(names))
	generalSources := make([]RunExecutionSource, 0, len(names))
	interactiveSources := make([]RunExecutionSource, 0, 1)
	for index, name := range names {
		ordered[index] = byName[name]
		if name == interactiveRunExecutionSource {
			interactiveSources = append(interactiveSources, byName[name])
		} else {
			generalSources = append(generalSources, byName[name])
		}
	}
	generalWorkers, interactiveWorkers := workers, 0
	if len(interactiveSources) > 0 && len(generalSources) > 0 {
		if workers < 2 {
			return nil, fmt.Errorf("Run execution runtime requires at least two workers when Interactive and long-running sources share the pool")
		}
		generalWorkers, interactiveWorkers = workers-1, 1
	} else if len(interactiveSources) > 0 {
		generalWorkers, interactiveWorkers = 0, workers
	}
	runtime := &RunExecutionRuntime{
		workers: workers, generalWorkers: generalWorkers, interactiveWorkers: interactiveWorkers,
		recoveryInterval:   recoveryInterval,
		generalWakeups:     make(chan RunExecutionLocator, runExecutionWakeBufferCapacity),
		interactiveWakeups: make(chan RunExecutionLocator, runExecutionWakeBufferCapacity),
		sources:            byName, ordered: ordered, generalSources: generalSources, interactiveSources: interactiveSources,
	}
	runtime.idle = closedSignal()
	for _, source := range ordered {
		if binder, ok := source.(runExecutionWakeBinder); ok {
			if err := binder.BindRunExecutionWake(runtime.Wake); err != nil {
				return nil, fmt.Errorf("bind Run execution source %q: %w", source.Name(), err)
			}
		}
	}
	return runtime, nil
}

func (runtime *RunExecutionRuntime) Start(parent context.Context) error {
	if runtime == nil || parent == nil {
		return fmt.Errorf("Run execution runtime is unavailable")
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.phase != runExecutionRuntimeStopped {
		return fmt.Errorf("Run execution runtime is already started")
	}
	if err := parent.Err(); err != nil {
		return err
	}
	for _, source := range runtime.ordered {
		if validator, ok := source.(runExecutionStartupValidator); ok {
			if err := validator.ValidateActiveRuns(parent); err != nil {
				return fmt.Errorf("validate %s active Run snapshots: %w", source.Name(), err)
			}
		}
	}
	// The Assembly lifecycle context owns the worker pool. Propagate its
	// cancellation; detaching here would let leases, Provider calls and
	// recovery continue after the process owner has stopped the Runtime.
	ctx, cancel := context.WithCancel(parent)
	runtime.cancel, runtime.phase = cancel, runExecutionRuntimeRunning
	runtime.workersDone = make(chan struct{})
	for index := 0; index < runtime.generalWorkers; index++ {
		runtime.wg.Add(1)
		go runtime.worker(ctx, "general", index, runtime.generalWakeups, runtime.generalSources, &runtime.generalNext, &runtime.generalRecovery)
	}
	for index := 0; index < runtime.interactiveWorkers; index++ {
		runtime.wg.Add(1)
		go runtime.worker(ctx, "interactive", index, runtime.interactiveWakeups, runtime.interactiveSources, &runtime.interactiveNext, &runtime.interactiveRecovery)
	}
	workersDone := runtime.workersDone
	go func() {
		runtime.wg.Wait()
		close(workersDone)
	}()
	return nil
}

func (runtime *RunExecutionRuntime) Wake(locator RunExecutionLocator) {
	if runtime == nil || !locator.valid() {
		return
	}
	runtime.mu.Lock()
	running := runtime.phase == runExecutionRuntimeRunning
	runtime.mu.Unlock()
	if !running {
		return
	}
	wakeups := runtime.generalWakeups
	recovery := &runtime.generalRecovery
	if locator.Source == interactiveRunExecutionSource {
		wakeups = runtime.interactiveWakeups
		recovery = &runtime.interactiveRecovery
	}
	select {
	case wakeups <- locator:
	default:
		// Wakeups are explicitly lossy. Periodic recovery claims the durable row.
		recovery.markDraining()
	}
}

func (runtime *RunExecutionRuntime) Close() error {
	if runtime == nil {
		return nil
	}
	// Close is the forced lifecycle fallback used after an explicit Drain or
	// when an owner cannot provide a deadline. It closes the claim gate and
	// cancels active work immediately; Deploy shutdowns that want graceful
	// settling must call Drain first. Keeping the two operations distinct also
	// prevents Close from waiting for a Provider's natural Run timeout.
	runtime.mu.Lock()
	if runtime.phase == runExecutionRuntimeStopped {
		runtime.mu.Unlock()
		return nil
	}
	if runtime.phase == runExecutionRuntimeRunning {
		runtime.phase = runExecutionRuntimeDraining
		runtime.drainStartedAt = time.Now().UTC()
	}
	cancel, workersDone := runtime.cancel, runtime.workersDone
	runtime.mu.Unlock()

	cancel()
	<-workersDone
	runtime.mu.Lock()
	runtime.cancel, runtime.phase = nil, runExecutionRuntimeStopped
	runtime.mu.Unlock()
	return nil
}

// Drain first closes the claim gate, then waits for every already-entered
// source operation to return. A source operation includes lease release, so a
// zero active count is the durable hand-off boundary. Only then are the worker
// loops stopped. If the deadline expires the worker contexts are cancelled so
// Effect cancellation/uncertain policy can run, and an explicit error is
// returned instead of pretending the deployment was graceful.
func (runtime *RunExecutionRuntime) Drain(ctx context.Context) (RunExecutionDrainReport, error) {
	if runtime == nil {
		return RunExecutionDrainReport{}, nil
	}
	if ctx == nil {
		return RunExecutionDrainReport{}, fmt.Errorf("Run execution drain context is unavailable")
	}
	runtime.mu.Lock()
	if runtime.phase == runExecutionRuntimeStopped {
		runtime.mu.Unlock()
		return RunExecutionDrainReport{}, nil
	}
	if runtime.phase == runExecutionRuntimeRunning {
		runtime.phase = runExecutionRuntimeDraining
		runtime.drainStartedAt = time.Now().UTC()
	}
	report := RunExecutionDrainReport{StartedAt: runtime.drainStartedAt, ActiveAtStart: runtime.active, ActiveRemaining: runtime.active}
	idle, cancel, workersDone := runtime.idle, runtime.cancel, runtime.workersDone
	runtime.mu.Unlock()

	select {
	case <-idle:
		cancel()
		<-workersDone
		runtime.mu.Lock()
		report.ActiveRemaining = runtime.active
		report.CompletedAt = time.Now().UTC()
		runtime.cancel, runtime.phase = nil, runExecutionRuntimeStopped
		runtime.mu.Unlock()
		return report, nil
	case <-ctx.Done():
		cancel()
		runtime.mu.Lock()
		runtime.drainTimeouts++
		report.ActiveRemaining = runtime.active
		report.CompletedAt, report.TimedOut = time.Now().UTC(), true
		runtime.mu.Unlock()
		return report, &RunExecutionDrainError{Report: report, Cause: ctx.Err()}
	}
}

func (runtime *RunExecutionRuntime) worker(ctx context.Context, lane string, index int, wakeups <-chan RunExecutionLocator, sources []RunExecutionSource, next *atomic.Uint64, recovery *runExecutionRecoveryLane) {
	defer runtime.wg.Done()
	recoverTick := func(tickContext context.Context) (workerplatform.TickResult, error) {
		return runtime.drainRecovery(tickContext, wakeups, sources, next, recovery)
	}
	executeTick := func(tickContext context.Context, locator RunExecutionLocator) (workerplatform.TickResult, error) {
		result, err := runtime.execute(tickContext, locator)
		return runtime.handleHarnessCommitFailure(tickContext, "execute", result, err)
	}
	done := workerplatform.StartWakeableRecoveryLoop(ctx, workerplatform.Identity{
		Owner: "agent", Name: fmt.Sprintf("run_execution_%s_%02d", lane, index),
	}, runtime.recoveryInterval, wakeups, recoverTick, executeTick)
	<-done
}

// drainRecovery keeps a worker on the durable queue while any source is still
// producing work. Wakeups are intentionally lossy, so a recovery pass that
// stops after one Run would make the recovery interval a throughput limit once
// the in-memory wake buffer fills. A full idle rotation preserves source
// fairness and proves that the durable backlog has actually been drained.
func (runtime *RunExecutionRuntime) drainRecovery(ctx context.Context, wakeups <-chan RunExecutionLocator, sources []RunExecutionSource, next *atomic.Uint64, recovery *runExecutionRecoveryLane) (workerplatform.TickResult, error) {
	if len(sources) == 0 || next == nil {
		return workerplatform.TickResult{}, nil
	}
	if len(wakeups) > 0 || !recovery.begin(time.Now(), runtime.recoveryInterval) {
		return workerplatform.TickResult{}, nil
	}
	active := append([]RunExecutionSource(nil), sources...)
	var total workerplatform.TickResult
	defer func() { recovery.markIdle(time.Now(), runtime.recoveryInterval) }()
	for len(active) > 0 {
		// A committed locator is the authoritative fast path for newly admitted
		// work. Starting a global durable claim while locators are queued makes
		// both paths race for the same Run: one wins the fence CAS and the other
		// still pays for a candidate read and a failed claim. Yield here so the
		// worker loop consumes queued locators first. Recovery remains responsible
		// for dropped wakeups, retries and process-restart backlog once the channel
		// is empty.
		if len(wakeups) > 0 {
			return total, nil
		}
		index := int((next.Add(1) - 1) % uint64(len(active)))
		result, err := runtime.recoverSource(ctx, active[index])
		result, err = runtime.handleHarnessCommitFailure(ctx, "recovery", result, err)
		total.ProcessedCount += result.ProcessedCount
		if result.Attempt > total.Attempt {
			total.Attempt = result.Attempt
		}
		if err != nil {
			return total, err
		}
		if result.Worked {
			total.Worked = true
			recovery.markDraining()
			continue
		}
		active = append(active[:index], active[index+1:]...)
	}
	return total, nil
}

// handleHarnessCommitFailure is the terminal owner for background Run commit
// failures. It records one payload-free event and converts the callback error
// to a handled result so the generic Foundation loop cannot log it again.
// Direct calls to recover/execute still return the original error chain.
func (runtime *RunExecutionRuntime) handleHarnessCommitFailure(ctx context.Context, operation string, result workerplatform.TickResult, err error) (workerplatform.TickResult, error) {
	if err == nil {
		return result, nil
	}
	var failure agentexecution.CommitFailure
	if !errors.As(err, &failure) || failure == nil {
		return result, err
	}
	correlation := failure.HarnessCommitFailureCorrelation()
	fields := logging.ErrorFields(err, logging.Failure{Stage: "harness_commit", Dependency: "agent_database", Retryable: correlation.Retryable})
	fields = append(fields, logging.Fields(map[string]any{
		"operation":        operation,
		"run_ref":          correlation.RunRef,
		"decision_ref":     string(correlation.DecisionDigest),
		"effect_ref":       correlation.EffectRef,
		"effect_batch_ref": correlation.EffectBatchRef,
		"effect_count":     correlation.EffectCount,
		"release_ref":      string(correlation.ReleaseDigest),
		"lease_owner_ref":  correlation.LeaseOwnerRef,
		"fence":            correlation.Fence,
		"signal":           string(correlation.Signal),
		"batch_ref":        correlation.BatchRef,
		"run_count":        correlation.RunCount,
	})...)
	logger := logging.InfrastructureLogger(ctx)
	if correlation.Retryable {
		logger.Warn("harness_commit_failed", fields...)
	} else {
		logger.Error("harness_commit_failed", fields...)
	}
	runtime.mu.Lock()
	runtime.commitFailures++
	runtime.mu.Unlock()
	return result, nil
}

func (runtime *RunExecutionRuntime) recoverFrom(ctx context.Context, sources []RunExecutionSource, next *atomic.Uint64) (workerplatform.TickResult, error) {
	if err := ctx.Err(); err != nil {
		return workerplatform.TickResult{}, err
	}
	if len(sources) == 0 || next == nil {
		return workerplatform.TickResult{}, nil
	}
	index := int((next.Add(1) - 1) % uint64(len(sources)))
	return runtime.recoverSource(ctx, sources[index])
}

func (runtime *RunExecutionRuntime) recoverSource(ctx context.Context, source RunExecutionSource) (workerplatform.TickResult, error) {
	if source == nil {
		return workerplatform.TickResult{}, nil
	}
	lane := "general"
	if source.Name() == interactiveRunExecutionSource {
		lane = "interactive"
	}
	if !runtime.beginOperation(lane) {
		return workerplatform.TickResult{}, nil
	}
	defer runtime.endOperation(lane)
	result, err := source.Recover(ctx)
	if err != nil {
		return result, fmt.Errorf("recover %s Run: %w", source.Name(), err)
	}
	return result, nil
}

func (runtime *RunExecutionRuntime) execute(ctx context.Context, locator RunExecutionLocator) (workerplatform.TickResult, error) {
	if err := ctx.Err(); err != nil {
		return workerplatform.TickResult{}, err
	}
	lane := "general"
	if locator.Source == interactiveRunExecutionSource {
		lane = "interactive"
	}
	if !runtime.beginOperation(lane) {
		return workerplatform.TickResult{}, nil
	}
	defer runtime.endOperation(lane)
	source, exists := runtime.sources[locator.Source]
	if !exists {
		return workerplatform.TickResult{}, fmt.Errorf("unknown Run execution source %q", locator.Source)
	}
	result, err := source.Execute(ctx, locator)
	if err != nil {
		return result, fmt.Errorf("execute %s Run %q: %w", source.Name(), locator.RunID, err)
	}
	return result, nil
}

func (runtime *RunExecutionRuntime) beginOperation(lane string) bool {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.phase != runExecutionRuntimeRunning {
		return false
	}
	if runtime.active == 0 {
		runtime.idle = make(chan struct{})
	}
	runtime.active++
	if lane == "interactive" {
		runtime.interactiveActive++
	} else {
		runtime.generalActive++
	}
	return true
}

func (runtime *RunExecutionRuntime) endOperation(lane string) {
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	if runtime.active <= 0 {
		panic("Run execution runtime active operation underflow")
	}
	runtime.active--
	if lane == "interactive" {
		if runtime.interactiveActive <= 0 {
			panic("Run execution runtime Interactive lane active operation underflow")
		}
		runtime.interactiveActive--
	} else {
		if runtime.generalActive <= 0 {
			panic("Run execution runtime General lane active operation underflow")
		}
		runtime.generalActive--
	}
	if runtime.active == 0 {
		close(runtime.idle)
	}
}

func closedSignal() chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

func (runtime *RunExecutionRuntime) AgentRuntimeMonitoringSnapshot() monitoringmodel.RuntimeSnapshot {
	if runtime == nil {
		return monitoringmodel.RuntimeSnapshot{}
	}
	runtime.mu.Lock()
	defer runtime.mu.Unlock()
	return monitoringmodel.RuntimeSnapshot{
		WorkerSlots: runtime.workers, WorkerRunning: runtime.phase != runExecutionRuntimeStopped,
		Draining: runtime.phase == runExecutionRuntimeDraining, ActiveExecution: runtime.active,
		GeneralLane: monitoringmodel.WorkerLaneSnapshot{
			Capacity: runtime.generalWorkers, Active: runtime.generalActive, Queued: len(runtime.generalWakeups),
		},
		InteractiveLane: monitoringmodel.WorkerLaneSnapshot{
			Capacity: runtime.interactiveWorkers, Active: runtime.interactiveActive, Queued: len(runtime.interactiveWakeups),
		},
		DrainTimeouts: runtime.drainTimeouts, HarnessCommitFailures: runtime.commitFailures,
	}
}
