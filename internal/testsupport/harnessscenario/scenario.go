// Package harnessscenario provides the shared durable Harness acceptance DSL.
// It drives the real RunRuntime and swaps only the persistence backend, so a
// scenario cannot accidentally test a second state machine.
package harnessscenario

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var (
	ErrScenarioInvalid   = errors.New("Harness scenario invalid")
	ErrScenarioInvariant = errors.New("Harness scenario invariant violated")
)

// InitialRun is the complete durable identity supplied to each backend.
type InitialRun struct {
	Namespace string
	ScopeKey  string
	RunID     harness.RunID
	Fence     harness.LeaseFence
}

func (initial InitialRun) valid() bool {
	return strings.TrimSpace(initial.Namespace) == initial.Namespace && initial.Namespace != "" && len(initial.Namespace) <= 64 &&
		strings.TrimSpace(initial.ScopeKey) == initial.ScopeKey && initial.ScopeKey != "" && len(initial.ScopeKey) <= 255 &&
		strings.TrimSpace(string(initial.RunID)) == string(initial.RunID) && initial.RunID != "" && len(initial.RunID) <= 255 && initial.Fence.Valid()
}

// Observation contains only physical facts needed by the acceptance contract.
// Backends must not derive these counts from Kernel JSON.
type Observation struct {
	Committed       harness.CommittedState
	JournalEntries  int
	PreparedEffects int
}

// Backend owns persistence setup and physical observation for one scenario.
// Initialize returns the production ports consumed by RunRuntime.
type Backend interface {
	Name() string
	Initialize(context.Context, InitialRun) (harnessports.CommitDecisionStore, harnessports.PreparedEffectStore, error)
	ReplaceFence(context.Context, InitialRun, harness.LeaseFence) error
	Observe(context.Context, InitialRun) (Observation, error)
}

type Expectation struct {
	Status             harness.RunState
	Wait               harness.WaitState
	Revision           uint64
	ExactEffects       int
	ExactReceipts      int
	EffectStates       map[harness.EffectID]harness.EffectState
	ManualActionNeeded bool
	Usage              *harness.BudgetUsageSpec
}

func (expectation Expectation) clone() Expectation {
	cloned := expectation
	if expectation.Usage != nil {
		usage := *expectation.Usage
		cloned.Usage = &usage
	}
	cloned.EffectStates = make(map[harness.EffectID]harness.EffectState, len(expectation.EffectStates))
	for id, state := range expectation.EffectStates {
		cloned.EffectStates[id] = state
	}
	return cloned
}

func (expectation Expectation) valid() bool {
	if !expectation.Status.Valid() || !expectation.Wait.Valid() || expectation.ExactEffects < 0 || expectation.ExactReceipts < 0 || expectation.ExactReceipts > expectation.ExactEffects || len(expectation.EffectStates) > expectation.ExactEffects {
		return false
	}
	if expectation.ManualActionNeeded != (expectation.Status == harness.RunStateWaiting) {
		return false
	}
	for id, state := range expectation.EffectStates {
		if strings.TrimSpace(string(id)) != string(id) || id == "" || !state.Valid() {
			return false
		}
	}
	if expectation.Usage != nil {
		if _, err := harness.NewBudgetUsage(*expectation.Usage); err != nil {
			return false
		}
	}
	return true
}

// Scenario is immutable after Build. Actions are sealed by this package so
// every backend receives identical protocol operations.
type Scenario struct {
	name        string
	initial     InitialRun
	actions     []Action
	expectation Expectation
}

func (scenario Scenario) Name() string { return scenario.name }

type Builder struct {
	name        string
	initial     InitialRun
	actions     []Action
	expectation Expectation
}

func NewBuilder(name string) *Builder {
	name = strings.TrimSpace(name)
	return &Builder{
		name: name,
		initial: InitialRun{
			Namespace: "conversation", ScopeKey: "scenario:" + name, RunID: harness.RunID("scenario:" + name),
			Fence: harness.LeaseFence{Owner: "scenario-worker-1", Token: 1},
		},
	}
}

func (builder *Builder) Identity(initial InitialRun) *Builder {
	if builder != nil {
		builder.initial = initial
	}
	return builder
}

func (builder *Builder) Do(actions ...Action) *Builder {
	if builder != nil {
		builder.actions = append(builder.actions, actions...)
	}
	return builder
}

func (builder *Builder) Expect(expectation Expectation) *Builder {
	if builder != nil {
		builder.expectation = expectation.clone()
	}
	return builder
}

func (builder *Builder) Build() (Scenario, error) {
	if builder == nil || builder.name == "" || len(builder.name) > 128 || !builder.initial.valid() || len(builder.actions) == 0 || !builder.expectation.valid() {
		return Scenario{}, ErrScenarioInvalid
	}
	actions := append([]Action(nil), builder.actions...)
	for _, action := range actions {
		if action == nil || strings.TrimSpace(action.name()) == "" {
			return Scenario{}, ErrScenarioInvalid
		}
	}
	return Scenario{name: builder.name, initial: builder.initial, actions: actions, expectation: builder.expectation.clone()}, nil
}

type EffectSpec struct {
	ID             harness.EffectID
	Kind           harness.EffectKind
	HandlerKey     string
	HandlerVersion string
}

func Effect(id string, kind harness.EffectKind) EffectSpec {
	return EffectSpec{ID: harness.EffectID(id), Kind: kind, HandlerKey: string(kind), HandlerVersion: "v1"}
}

type SettlementSpec struct {
	EffectID harness.EffectID
	Outcome  harness.EffectOutcome
	Class    harness.FailureClass
	Code     string
	Usage    *harness.EffectUsageSpec
}

func Succeeded(id string) SettlementSpec {
	return SettlementSpec{EffectID: harness.EffectID(id), Outcome: harness.EffectOutcomeSucceeded}
}

func SucceededWithUsage(id string, usage harness.EffectUsageSpec) SettlementSpec {
	return SettlementSpec{EffectID: harness.EffectID(id), Outcome: harness.EffectOutcomeSucceeded, Usage: &usage}
}

func Failed(id string, class harness.FailureClass, code string) SettlementSpec {
	return SettlementSpec{EffectID: harness.EffectID(id), Outcome: harness.EffectOutcomeFailed, Class: class, Code: code}
}

func Uncertain(id, code string) SettlementSpec {
	return SettlementSpec{EffectID: harness.EffectID(id), Outcome: harness.EffectOutcomeUncertain, Class: harness.FailureClassUncertain, Code: code}
}

func Cancelled(id, code string) SettlementSpec {
	return SettlementSpec{EffectID: harness.EffectID(id), Outcome: harness.EffectOutcomeCancelled, Class: harness.FailureClassCanceled, Code: code}
}

type Action interface {
	name() string
	apply(context.Context, *runContext) (*harness.Decision, error)
}

type action struct {
	label string
	fn    func(context.Context, *runContext) (*harness.Decision, error)
}

func (value action) name() string { return value.label }
func (value action) apply(ctx context.Context, run *runContext) (*harness.Decision, error) {
	if value.fn == nil {
		return nil, ErrScenarioInvalid
	}
	return value.fn(ctx, run)
}

func Start() Action {
	return action{label: "start", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		decision, err := run.session.Start(ctx, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func Dispatch(effects ...EffectSpec) Action {
	owned := append([]EffectSpec(nil), effects...)
	return action{label: "dispatch", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		prepared := make([]harness.PreparedEffect, len(owned))
		for index, spec := range owned {
			input, err := harness.FreezeInputSnapshot("test.harness-scenario.effect", 1, map[string]any{"effect_id": spec.ID, "kind": spec.Kind})
			if err != nil {
				return nil, fmt.Errorf("freeze scenario Effect %q: %w", spec.ID, err)
			}
			request := harness.EffectRequest{
				ID: spec.ID, IdempotencyKey: string(run.initial.RunID) + ":" + string(spec.ID), Kind: spec.Kind,
				HandlerKey: spec.HandlerKey, HandlerVersion: spec.HandlerVersion, Input: input,
			}
			prepared[index], err = harness.NewPreparedEffect(request, harness.NewDigest([]byte(spec.HandlerKey+"@"+spec.HandlerVersion)), input, input)
			if err != nil {
				return nil, fmt.Errorf("prepare scenario Effect %q: %w", spec.ID, err)
			}
		}
		decision, err := run.session.Dispatch(ctx, prepared, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func StartEffects(effectIDs ...string) Action {
	ids := scenarioEffectIDs(effectIDs)
	return action{label: "start effects", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		decision, err := run.session.StartEffects(ctx, ids, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func Settle(settlements ...SettlementSpec) Action {
	owned := append([]SettlementSpec(nil), settlements...)
	return action{label: "settle effects", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		values, err := compileSettlements(owned)
		if err != nil {
			return nil, err
		}
		decision, err := run.session.SettleEffects(ctx, values, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func Wait(reason harness.WaitState) Action {
	return action{label: "wait", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		decision, err := run.session.Wait(ctx, reason, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func Resume(reason harness.WaitState) Action {
	return action{label: "resume", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		decision, err := run.session.Resume(ctx, reason, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func ScheduleRetry(delay time.Duration) Action {
	return action{label: "schedule retry", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		if delay <= 0 {
			return nil, ErrScenarioInvalid
		}
		readyAt := run.clock.Now().Add(delay)
		decision, err := run.session.ScheduleRetry(ctx, readyAt, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func RetryReady() Action {
	return action{label: "retry ready", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		decision, err := run.session.RetryReady(ctx, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func Complete() Action {
	return action{label: "complete", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		decision, err := run.session.Complete(ctx, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func CompleteWait(reason harness.WaitState) Action {
	return action{label: "complete wait", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		decision, err := run.session.CompleteWait(ctx, reason, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func Fail(class harness.FailureClass, code string) Action {
	return action{label: "fail", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		failure, err := harness.NewEffectFailure(class, code)
		if err != nil {
			return nil, fmt.Errorf("create scenario failure: %w", err)
		}
		decision, err := run.session.Fail(ctx, failure, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func RequestCancellation(kind harness.CancellationKind, code string) Action {
	return cancellationAction("request cancellation", kind, code, func(ctx context.Context, run *runContext, failure harness.EffectFailure, cause harness.CancellationCause) (harness.Decision, error) {
		return run.session.RequestCancellation(ctx, failure, cause, execution.DecisionParticipants{})
	})
}

func Cancel(kind harness.CancellationKind, code string) Action {
	return cancellationAction("cancel", kind, code, func(ctx context.Context, run *runContext, failure harness.EffectFailure, cause harness.CancellationCause) (harness.Decision, error) {
		return run.session.Cancel(ctx, failure, cause, execution.DecisionParticipants{})
	})
}

func Timeout(code string) Action {
	return action{label: "timeout", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		failure, err := harness.NewEffectFailure(harness.FailureClassDeadline, code)
		if err != nil {
			return nil, fmt.Errorf("create timeout failure: %w", err)
		}
		cause, err := harness.NewCancellationCause(harness.CancellationKindTimeout, run.clock.Now().UnixMilli())
		if err != nil {
			return nil, fmt.Errorf("create timeout cause: %w", err)
		}
		decision, err := run.session.Timeout(ctx, failure, cause, execution.DecisionParticipants{})
		return &decision, err
	}}
}

func Reopen() Action {
	return action{label: "reopen", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		session, err := run.runtime.Open(ctx, run.lease)
		if err != nil {
			return nil, fmt.Errorf("reopen scenario Run: %w", err)
		}
		run.session = session
		return nil, nil
	}}
}

func RecoverPrepared(effectIDs ...string) Action {
	ids := scenarioEffectIDs(effectIDs)
	return action{label: "recover prepared effects", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		records, err := run.session.LoadPreparedEffects(ctx, ids)
		if err != nil {
			return nil, fmt.Errorf("recover prepared Effect collection: %w", err)
		}
		if len(records) != len(ids) {
			return nil, fmt.Errorf("%w: recovered Effects=%d want=%d", ErrScenarioInvariant, len(records), len(ids))
		}
		for index, record := range records {
			if record.Index != index || record.EffectID != ids[index] || !record.Prepared.Valid() {
				return nil, fmt.Errorf("%w: recovered Effect %d is not stably associated", ErrScenarioInvariant, index)
			}
		}
		return nil, nil
	}}
}

func ReplayLastCommit() Action {
	return action{label: "replay last commit", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		receipt, err := run.store.replayLast(ctx)
		if err != nil {
			return nil, fmt.Errorf("replay last scenario commit: %w", err)
		}
		if !receipt.Duplicate {
			return nil, fmt.Errorf("%w: replay did not return duplicate receipt", ErrScenarioInvariant)
		}
		return nil, nil
	}}
}

func Takeover(owner string, token int64) Action {
	return action{label: "takeover", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		fence := harness.LeaseFence{Owner: owner, Token: token}
		if !fence.Valid() || token <= run.lease.Fence.Token {
			return nil, ErrScenarioInvalid
		}
		stale := run.session
		if err := run.backend.ReplaceFence(ctx, run.initial, fence); err != nil {
			return nil, fmt.Errorf("replace scenario fence: %w", err)
		}
		run.initial.Fence = fence
		run.lease.Fence = fence
		session, err := run.runtime.Open(ctx, run.lease)
		if err != nil {
			return nil, fmt.Errorf("open takeover session: %w", err)
		}
		run.staleSession = stale
		run.session = session
		return nil, nil
	}}
}

func StaleSettleRejected(settlements ...SettlementSpec) Action {
	owned := append([]SettlementSpec(nil), settlements...)
	return action{label: "reject stale settlement", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		if run.staleSession == nil {
			return nil, ErrScenarioInvalid
		}
		values, err := compileSettlements(owned)
		if err != nil {
			return nil, err
		}
		_, err = run.staleSession.SettleEffects(ctx, values, execution.DecisionParticipants{})
		if !errors.Is(err, harness.ErrFenceRejected) {
			return nil, fmt.Errorf("%w: stale settlement error=%v", ErrScenarioInvariant, err)
		}
		return nil, nil
	}}
}

func RaceSettle(settlements ...SettlementSpec) Action {
	owned := append([]SettlementSpec(nil), settlements...)
	return action{label: "race settlements", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		values, err := compileSettlements(owned)
		if err != nil {
			return nil, err
		}
		return raceSessions(ctx, run, func(ctx context.Context, session *execution.RunSession) (harness.Decision, error) {
			return session.SettleEffects(ctx, values, execution.DecisionParticipants{})
		})
	}}
}

func RaceRetryReady() Action {
	return action{label: "race retry ready", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		return raceSessionCount(ctx, run, 16, func(ctx context.Context, session *execution.RunSession) (harness.Decision, error) {
			return session.RetryReady(ctx, execution.DecisionParticipants{})
		})
	}}
}

func raceSessions(ctx context.Context, run *runContext, execute func(context.Context, *execution.RunSession) (harness.Decision, error)) (*harness.Decision, error) {
	return raceSessionCount(ctx, run, 2, execute)
}

func raceSessionCount(ctx context.Context, run *runContext, count int, execute func(context.Context, *execution.RunSession) (harness.Decision, error)) (*harness.Decision, error) {
	if count < 2 || count > 64 {
		return nil, ErrScenarioInvalid
	}
	type raceResult struct {
		session  *execution.RunSession
		decision harness.Decision
		err      error
	}
	sessions := make([]*execution.RunSession, count)
	sessions[0] = run.session
	for index := 1; index < count; index++ {
		var err error
		sessions[index], err = run.runtime.Open(ctx, run.lease)
		if err != nil {
			return nil, fmt.Errorf("open competing scenario Session %d: %w", index, err)
		}
	}
	results := make(chan raceResult, count)
	for _, session := range sessions {
		session := session
		go func() {
			decision, executeErr := execute(ctx, session)
			results <- raceResult{session: session, decision: decision, err: executeErr}
		}()
	}
	var winner *raceResult
	conflicts := 0
	for index := 0; index < count; index++ {
		result := <-results
		if result.err == nil {
			if winner != nil {
				return nil, fmt.Errorf("%w: both competing Sessions committed", ErrScenarioInvariant)
			}
			copyResult := result
			winner = &copyResult
			continue
		}
		if errors.Is(result.err, harness.ErrRevisionConflict) {
			conflicts++
			continue
		}
		return nil, fmt.Errorf("competing scenario Session: %w", result.err)
	}
	if winner == nil || conflicts != count-1 {
		return nil, fmt.Errorf("%w: winner=%t conflicts=%d", ErrScenarioInvariant, winner != nil, conflicts)
	}
	run.session = winner.session
	return &winner.decision, nil
}

func FailNextCommit(cause error) Action {
	return action{label: "inject commit failure", fn: func(_ context.Context, run *runContext) (*harness.Decision, error) {
		if cause == nil {
			return nil, ErrScenarioInvalid
		}
		run.store.failNext(cause)
		return nil, nil
	}}
}

func ExpectFailure(inner Action, cause error) Action {
	return action{label: "expect " + inner.name() + " failure", fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		if inner == nil || cause == nil {
			return nil, ErrScenarioInvalid
		}
		before := run.session.State()
		_, err := inner.apply(ctx, run)
		if !errors.Is(err, cause) {
			return nil, fmt.Errorf("%w: action %q error=%v", ErrScenarioInvariant, inner.name(), err)
		}
		if !run.session.State().Equal(before) {
			return nil, fmt.Errorf("%w: failed action %q mutated Session", ErrScenarioInvariant, inner.name())
		}
		return nil, nil
	}}
}

func cancellationAction(label string, kind harness.CancellationKind, code string, execute func(context.Context, *runContext, harness.EffectFailure, harness.CancellationCause) (harness.Decision, error)) Action {
	return action{label: label, fn: func(ctx context.Context, run *runContext) (*harness.Decision, error) {
		failure, err := harness.NewEffectFailure(harness.FailureClassCanceled, code)
		if err != nil {
			return nil, fmt.Errorf("create cancellation failure: %w", err)
		}
		var cause harness.CancellationCause
		if run.cancellation != nil {
			cause = *run.cancellation
			if cause.Kind() != kind {
				return nil, fmt.Errorf("%w: cancellation kind changed from %s to %s", ErrScenarioInvariant, cause.Kind(), kind)
			}
		} else {
			cause, err = harness.NewCancellationCause(kind, run.clock.Now().UnixMilli())
			if err != nil {
				return nil, fmt.Errorf("create cancellation cause: %w", err)
			}
		}
		decision, err := execute(ctx, run, failure, cause)
		if err == nil && run.cancellation == nil {
			stored := cause
			run.cancellation = &stored
		}
		return &decision, err
	}}
}

func scenarioEffectIDs(values []string) []harness.EffectID {
	ids := make([]harness.EffectID, len(values))
	for index, value := range values {
		ids[index] = harness.EffectID(value)
	}
	return ids
}

func compileSettlements(specs []SettlementSpec) ([]harness.EffectSettlement, error) {
	values := make([]harness.EffectSettlement, len(specs))
	for index, spec := range specs {
		values[index] = harness.EffectSettlement{EffectID: spec.EffectID, Outcome: spec.Outcome}
		if spec.Outcome == harness.EffectOutcomeSucceeded {
			result, err := harness.FreezeInputSnapshot("test.harness-scenario.result", 1, map[string]any{"effect_id": spec.EffectID})
			if err != nil {
				return nil, fmt.Errorf("freeze scenario result %q: %w", spec.EffectID, err)
			}
			var usage *harness.EffectUsage
			if spec.Usage != nil {
				value, usageErr := harness.NewEffectUsage(*spec.Usage)
				if usageErr != nil {
					return nil, fmt.Errorf("create scenario usage %q: %w", spec.EffectID, usageErr)
				}
				usage = &value
			}
			receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result, IdempotencyReceipt: "receipt:" + string(spec.EffectID), Usage: usage})
			if err != nil {
				return nil, fmt.Errorf("create scenario receipt %q: %w", spec.EffectID, err)
			}
			values[index].Receipt = &receipt
			continue
		}
		failure, err := harness.NewEffectFailure(spec.Class, spec.Code)
		if err != nil {
			return nil, fmt.Errorf("create scenario settlement failure %q: %w", spec.EffectID, err)
		}
		values[index].Failure = &failure
	}
	return values, nil
}

type stepClock struct {
	mu    sync.Mutex
	value int64
}

func (clock *stepClock) Now() time.Time {
	clock.mu.Lock()
	defer clock.mu.Unlock()
	clock.value++
	return time.UnixMilli(clock.value)
}

type recordingStore struct {
	mu          sync.Mutex
	commits     harnessports.CommitDecisionStore
	prepared    harnessports.PreparedEffectStore
	lastRequest *harness.CommitRequest
	failure     error
	commitCalls int
	duplicates  int
}

func (store *recordingStore) CommitDecision(ctx context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	store.mu.Lock()
	store.commitCalls++
	if store.failure != nil {
		failure := store.failure
		store.failure = nil
		store.mu.Unlock()
		return harness.CommitReceipt{}, failure
	}
	store.mu.Unlock()
	receipt, err := store.commits.CommitDecision(ctx, request)
	if err != nil {
		return harness.CommitReceipt{}, err
	}
	cloned := cloneCommitRequest(request)
	store.mu.Lock()
	store.lastRequest = &cloned
	if receipt.Duplicate {
		store.duplicates++
	}
	store.mu.Unlock()
	return receipt, nil
}

func (store *recordingStore) LoadCommittedState(ctx context.Context, namespace, scope string, runID harness.RunID) (harness.CommittedState, bool, error) {
	return store.commits.LoadCommittedState(ctx, namespace, scope, runID)
}

func (store *recordingStore) LoadPreparedEffects(ctx context.Context, namespace, scope string, runID harness.RunID, ids []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	return store.prepared.LoadPreparedEffects(ctx, namespace, scope, runID, ids)
}

func (store *recordingStore) failNext(cause error) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.failure = cause
}

func (store *recordingStore) replayLast(ctx context.Context) (harness.CommitReceipt, error) {
	store.mu.Lock()
	if store.lastRequest == nil {
		store.mu.Unlock()
		return harness.CommitReceipt{}, ErrScenarioInvalid
	}
	request := cloneCommitRequest(*store.lastRequest)
	store.mu.Unlock()
	return store.CommitDecision(ctx, request)
}

func cloneCommitRequest(request harness.CommitRequest) harness.CommitRequest {
	request.Decision = request.Decision.Clone()
	request.PreparedEffects = clonePrepared(request.PreparedEffects)
	request.Events = append([]harness.DomainEvent(nil), request.Events...)
	request.Projections = append([]harness.ProjectionMutation(nil), request.Projections...)
	request.Outbox = append([]harness.OutboxMessage(nil), request.Outbox...)
	return request
}

func clonePrepared(values []harness.PreparedEffect) []harness.PreparedEffect {
	cloned := make([]harness.PreparedEffect, len(values))
	for index, value := range values {
		cloned[index] = value.Clone()
	}
	return cloned
}

type runContext struct {
	initial      InitialRun
	backend      Backend
	store        *recordingStore
	runtime      *execution.RunRuntime
	session      *execution.RunSession
	staleSession *execution.RunSession
	lease        execution.RunLease
	clock        *stepClock
	cancellation *harness.CancellationCause
}

type Result struct {
	Backend       string
	State         harness.State
	Observation   Observation
	CommitCalls   int
	DuplicateAcks int
}

type Runner struct{}

func NewRunner() *Runner { return &Runner{} }

func (*Runner) Run(ctx context.Context, scenario Scenario, backend Backend) (Result, error) {
	if backend == nil || scenario.name == "" || !scenario.initial.valid() || len(scenario.actions) == 0 || !scenario.expectation.valid() {
		return Result{}, ErrScenarioInvalid
	}
	commits, prepared, err := backend.Initialize(ctx, scenario.initial)
	if err != nil {
		return Result{}, fmt.Errorf("initialize %s scenario backend: %w", backend.Name(), err)
	}
	store := &recordingStore{commits: commits, prepared: prepared}
	stores, err := harnessports.NewRunStores(store, store)
	if err != nil {
		return Result{}, fmt.Errorf("compile %s scenario stores: %w", backend.Name(), err)
	}
	clock := &stepClock{value: 1000}
	runtime, err := execution.NewRunRuntime(harness.NewStateMachineKernel(), stores, clock)
	if err != nil {
		return Result{}, fmt.Errorf("create %s scenario runtime: %w", backend.Name(), err)
	}
	lease := execution.RunLease{Namespace: scenario.initial.Namespace, ScopeKey: scenario.initial.ScopeKey, RunID: scenario.initial.RunID, Fence: scenario.initial.Fence}
	session, err := runtime.Open(ctx, lease)
	if err != nil {
		return Result{}, fmt.Errorf("open %s scenario: %w", backend.Name(), err)
	}
	run := &runContext{initial: scenario.initial, backend: backend, store: store, runtime: runtime, session: session, lease: lease, clock: clock}
	for index, action := range scenario.actions {
		before := run.session.State()
		decision, actionErr := action.apply(ctx, run)
		if actionErr != nil {
			return Result{}, fmt.Errorf("scenario %q backend %q action %d %q: %w", scenario.name, backend.Name(), index, action.name(), actionErr)
		}
		if decision != nil {
			if err = validateDecisionInvariant(before, *decision, run.session.State()); err != nil {
				return Result{}, fmt.Errorf("scenario %q backend %q action %d %q: %w", scenario.name, backend.Name(), index, action.name(), err)
			}
		}
	}
	state := run.session.State()
	observation, err := backend.Observe(ctx, run.initial)
	if err != nil {
		return Result{}, fmt.Errorf("observe %s scenario: %w", backend.Name(), err)
	}
	if err = validateResultInvariant(run.initial, state, observation, scenario.expectation); err != nil {
		return Result{}, fmt.Errorf("scenario %q backend %q: %w", scenario.name, backend.Name(), err)
	}
	store.mu.Lock()
	result := Result{Backend: backend.Name(), State: state, Observation: observation, CommitCalls: store.commitCalls, DuplicateAcks: store.duplicates}
	store.mu.Unlock()
	return result, nil
}

func validateDecisionInvariant(before harness.State, decision harness.Decision, session harness.State) error {
	if decision.Validate() != nil || !decision.Transition.Before.Equal(before) || !decision.Transition.After.Equal(session) || decision.Transition.After.Sequence() != before.Sequence()+1 || decision.Transition.After.UpdatedAtUnixMilli() < before.UpdatedAtUnixMilli() {
		return ErrScenarioInvariant
	}
	digest, err := decision.Digest()
	if err != nil || !digest.Valid() {
		return fmt.Errorf("%w: decision digest: %v", ErrScenarioInvariant, err)
	}
	if err = session.Validate(); err != nil {
		return fmt.Errorf("%w: after state: %v", ErrScenarioInvariant, err)
	}
	return nil
}

func validateResultInvariant(initial InitialRun, state harness.State, observation Observation, expectation Expectation) error {
	if !observation.Committed.Valid() || observation.Committed.RunNamespace != initial.Namespace || observation.Committed.ScopeKey != initial.ScopeKey || observation.Committed.Fence != initial.Fence || !observation.Committed.State.Equal(state) || observation.Committed.Revision != state.Sequence() || observation.JournalEntries != int(state.Sequence()) {
		return fmt.Errorf("%w: durable state/journal mismatch", ErrScenarioInvariant)
	}
	effects := state.Effects()
	if state.Status() != expectation.Status || state.Wait() != expectation.Wait || state.Sequence() != expectation.Revision || len(effects) != expectation.ExactEffects || observation.PreparedEffects != expectation.ExactEffects {
		return fmt.Errorf("%w: final state status=%s wait=%s revision=%d effects=%d prepared=%d", ErrScenarioInvariant, state.Status(), state.Wait(), state.Sequence(), len(effects), observation.PreparedEffects)
	}
	receipts := 0
	states := make(map[harness.EffectID]harness.EffectState, len(effects))
	for _, effect := range effects {
		states[effect.ID()] = effect.State()
		if receipt := effect.Receipt(); receipt != nil {
			receipts++
			if receipt.IdempotencyReceipt() != "receipt:"+string(effect.ID()) {
				return fmt.Errorf("%w: Effect %s idempotency receipt=%q", ErrScenarioInvariant, effect.ID(), receipt.IdempotencyReceipt())
			}
		}
	}
	if receipts != expectation.ExactReceipts {
		return fmt.Errorf("%w: receipts=%d want=%d", ErrScenarioInvariant, receipts, expectation.ExactReceipts)
	}
	for id, want := range expectation.EffectStates {
		if states[id] != want {
			return fmt.Errorf("%w: Effect %s state=%s want=%s", ErrScenarioInvariant, id, states[id], want)
		}
	}
	manual := state.Status() == harness.RunStateWaiting
	if manual != expectation.ManualActionNeeded {
		return fmt.Errorf("%w: manual action=%t want=%t", ErrScenarioInvariant, manual, expectation.ManualActionNeeded)
	}
	if expectation.Usage != nil && state.BudgetUsage().Spec() != *expectation.Usage {
		return fmt.Errorf("%w: usage=%+v want=%+v", ErrScenarioInvariant, state.BudgetUsage().Spec(), *expectation.Usage)
	}
	return nil
}
