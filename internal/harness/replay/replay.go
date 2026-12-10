// Package replay verifies a durable Harness Run without invoking a Model,
// Tool, Effect Handler or Enterprise projection. It consumes only the frozen
// Kernel snapshot and ordered Journal decisions.
package replay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
)

const maximumJournalEntries = 100_000

var (
	ErrTraceInvalid           = errors.New("replay trace invalid")
	ErrDecisionDigestMismatch = errors.New("replay decision digest mismatch")
	ErrCommitDigestMismatch   = errors.New("replay commit digest mismatch")
	ErrTransitionMismatch     = errors.New("replay transition mismatch")
	ErrSnapshotMismatch       = errors.New("replay snapshot mismatch")
	ErrInjectionInvalid       = errors.New("replay injection invalid")
)

// TraceReader loads one Run snapshot and its ordered Journal in a fixed set
// read. Implementations must not issue one query per Journal entry.
type TraceReader interface {
	LoadReplayTrace(context.Context, string, string, harness.RunID) (Trace, error)
}

type Locator struct {
	RunNamespace string
	ScopeKey     string
	RunID        harness.RunID
}

func (locator Locator) valid() bool {
	return strings.TrimSpace(locator.RunNamespace) != "" && len(locator.RunNamespace) <= 64 &&
		strings.TrimSpace(locator.ScopeKey) != "" && len(locator.ScopeKey) <= 255 &&
		strings.TrimSpace(string(locator.RunID)) != "" && len(locator.RunID) <= 255
}

// Service is the I/O boundary around the pure Replayer. Reading a trace and
// validating it are separate capabilities, so tests can replay in memory and
// adapters can provide one consistent Snapshot+Journal read.
type Service struct {
	reader   TraceReader
	replayer *Replayer
}

func NewService(reader TraceReader, kernel harness.Kernel) (*Service, error) {
	if reader == nil {
		return nil, ErrTraceInvalid
	}
	replayer, err := NewReplayer(kernel)
	if err != nil {
		return nil, err
	}
	return &Service{reader: reader, replayer: replayer}, nil
}

func (service *Service) Replay(ctx context.Context, locator Locator, injection *Injection) (Report, error) {
	if service == nil || service.reader == nil || service.replayer == nil || !locator.valid() {
		return Report{}, ErrTraceInvalid
	}
	trace, err := service.reader.LoadReplayTrace(ctx, locator.RunNamespace, locator.ScopeKey, locator.RunID)
	if err != nil {
		return Report{}, fmt.Errorf("load deterministic Replay trace: %w", err)
	}
	report, err := service.replayer.Replay(trace, injection)
	if err != nil {
		return Report{}, fmt.Errorf("replay deterministic Run %q: %w", locator.RunID, err)
	}
	return report, nil
}

type JournalEntrySpec struct {
	RunNamespace   string
	ScopeKey       string
	RunID          harness.RunID
	Sequence       uint64
	Signal         harness.SignalKind
	DecisionDigest harness.Digest
	CommitDigest   harness.Digest
	OccurredAt     int64
	Request        harness.CommitRequest
}

// JournalEntry keeps the immutable commit snapshot private. Public replay
// reports expose only structural fields and digests, never snapshot payloads.
type JournalEntry struct {
	runNamespace   string
	scopeKey       string
	runID          harness.RunID
	sequence       uint64
	signal         harness.SignalKind
	decisionDigest harness.Digest
	commitDigest   harness.Digest
	occurredAt     int64
	request        harness.CommitRequest
}

func NewJournalEntry(spec JournalEntrySpec) (JournalEntry, error) {
	entry := JournalEntry{
		runNamespace: strings.TrimSpace(spec.RunNamespace), scopeKey: strings.TrimSpace(spec.ScopeKey), runID: spec.RunID,
		sequence: spec.Sequence, signal: spec.Signal, decisionDigest: spec.DecisionDigest, commitDigest: spec.CommitDigest,
		occurredAt: spec.OccurredAt, request: cloneCommitRequest(spec.Request),
	}
	if !entry.validIdentity() {
		return JournalEntry{}, ErrTraceInvalid
	}
	return entry, nil
}

func (entry JournalEntry) validIdentity() bool {
	return entry.runNamespace != "" && len(entry.runNamespace) <= 64 && entry.scopeKey != "" && len(entry.scopeKey) <= 255 &&
		strings.TrimSpace(string(entry.runID)) != "" && len(entry.runID) <= 255 && entry.sequence > 0 && entry.signal.Valid() &&
		entry.decisionDigest.Valid() && entry.commitDigest.Valid() && entry.occurredAt > 0
}

func (entry JournalEntry) clone() JournalEntry {
	entry.request = cloneCommitRequest(entry.request)
	return entry
}

type Trace struct {
	snapshot harness.CommittedState
	entries  []JournalEntry
}

func NewTrace(snapshot harness.CommittedState, entries []JournalEntry) (Trace, error) {
	trace := Trace{snapshot: cloneCommittedState(snapshot), entries: make([]JournalEntry, len(entries))}
	for index, entry := range entries {
		trace.entries[index] = entry.clone()
	}
	if !trace.valid() {
		return Trace{}, ErrTraceInvalid
	}
	return trace, nil
}

func (trace Trace) valid() bool {
	if !trace.snapshot.Valid() || len(trace.entries) > maximumJournalEntries {
		return false
	}
	if len(trace.entries) == 0 {
		return trace.snapshot.Revision == 0
	}
	for index, entry := range trace.entries {
		if !entry.validIdentity() || entry.runNamespace != trace.snapshot.RunNamespace || entry.scopeKey != trace.snapshot.ScopeKey || entry.runID != trace.snapshot.State.RunID() || entry.sequence != uint64(index+1) {
			return false
		}
	}
	return true
}

func cloneCommittedState(value harness.CommittedState) harness.CommittedState {
	value.State = value.State.Clone()
	return value
}

func cloneCommitRequest(value harness.CommitRequest) harness.CommitRequest {
	value.Decision = value.Decision.Clone()
	value.PreparedEffects = append([]harness.PreparedEffect(nil), value.PreparedEffects...)
	for index := range value.PreparedEffects {
		value.PreparedEffects[index] = value.PreparedEffects[index].Clone()
	}
	value.Events = append([]harness.DomainEvent(nil), value.Events...)
	for index := range value.Events {
		value.Events[index].Payload = value.Events[index].Payload.Clone()
	}
	value.Projections = append([]harness.ProjectionMutation(nil), value.Projections...)
	for index := range value.Projections {
		value.Projections[index].Payload = value.Projections[index].Payload.Clone()
	}
	value.Outbox = append([]harness.OutboxMessage(nil), value.Outbox...)
	for index := range value.Outbox {
		value.Outbox[index].Payload = value.Outbox[index].Payload.Clone()
	}
	return value
}

type InjectionKind string

const (
	InjectionCrash             InjectionKind = "crash"
	InjectionTimeout           InjectionKind = "timeout"
	InjectionLeaseLost         InjectionKind = "lease_lost"
	InjectionDuplicateDelivery InjectionKind = "duplicate_delivery"
)

type InjectionPosition string

const (
	InjectionBeforeCommit InjectionPosition = "before_commit"
	InjectionAfterCommit  InjectionPosition = "after_commit"
)

type Injection struct {
	Kind       InjectionKind
	Position   InjectionPosition
	Sequence   uint64
	OccurredAt int64
}

func (injection Injection) valid() bool {
	switch injection.Kind {
	case InjectionCrash, InjectionTimeout, InjectionLeaseLost:
	case InjectionDuplicateDelivery:
		if injection.Position != InjectionAfterCommit {
			return false
		}
	default:
		return false
	}
	return injection.Sequence > 0 && (injection.Position == InjectionBeforeCommit || injection.Position == InjectionAfterCommit) && injection.OccurredAt >= 0
}

type Step struct {
	Sequence       uint64             `json:"sequence"`
	Signal         harness.SignalKind `json:"signal"`
	DecisionDigest harness.Digest     `json:"decision_digest"`
	CommitDigest   harness.Digest     `json:"commit_digest"`
	BeforeDigest   harness.Digest     `json:"before_digest"`
	AfterDigest    harness.Digest     `json:"after_digest"`
	EffectCount    int                `json:"effect_count"`
}

type InjectionResult struct {
	Kind                    InjectionKind     `json:"kind"`
	Position                InjectionPosition `json:"position"`
	Sequence                uint64            `json:"sequence"`
	StateDigest             harness.Digest    `json:"state_digest"`
	SyntheticDecisionDigest harness.Digest    `json:"synthetic_decision_digest,omitempty"`
}

type Report struct {
	runNamespace string
	scopeKey     string
	runID        harness.RunID
	revision     uint64
	status       harness.RunState
	stateDigest  harness.Digest
	complete     bool
	steps        []Step
	injection    *InjectionResult
}

func (report Report) Revision() uint64            { return report.revision }
func (report Report) Status() harness.RunState    { return report.status }
func (report Report) StateDigest() harness.Digest { return report.stateDigest }
func (report Report) Complete() bool              { return report.complete }
func (report Report) Steps() []Step               { return append([]Step(nil), report.steps...) }
func (report Report) Injection() *InjectionResult {
	if report.injection == nil {
		return nil
	}
	value := *report.injection
	return &value
}

func (report Report) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		RunNamespace string           `json:"run_namespace"`
		ScopeKey     string           `json:"scope_key"`
		RunID        harness.RunID    `json:"run_id"`
		Revision     uint64           `json:"revision"`
		Status       harness.RunState `json:"status"`
		StateDigest  harness.Digest   `json:"state_digest"`
		Complete     bool             `json:"complete"`
		Steps        []Step           `json:"steps"`
		Injection    *InjectionResult `json:"injection,omitempty"`
	}{
		RunNamespace: report.runNamespace, ScopeKey: report.scopeKey, RunID: report.runID, Revision: report.revision,
		Status: report.status, StateDigest: report.stateDigest, Complete: report.complete,
		Steps: append([]Step(nil), report.steps...), Injection: report.Injection(),
	})
}

type Replayer struct {
	kernel harness.Kernel
}

func NewReplayer(kernel harness.Kernel) (*Replayer, error) {
	if kernel == nil {
		return nil, ErrTraceInvalid
	}
	return &Replayer{kernel: kernel}, nil
}

func (replayer *Replayer) Replay(trace Trace, injection *Injection) (Report, error) {
	if replayer == nil || replayer.kernel == nil || !trace.valid() {
		return Report{}, ErrTraceInvalid
	}
	if injection != nil && !injection.valid() {
		return Report{}, ErrInjectionInvalid
	}
	if len(trace.entries) == 0 {
		digest, err := stateDigest(trace.snapshot.State)
		if err != nil {
			return Report{}, err
		}
		return Report{runNamespace: trace.snapshot.RunNamespace, scopeKey: trace.snapshot.ScopeKey, runID: trace.snapshot.State.RunID(), revision: 0, status: trace.snapshot.State.Status(), stateDigest: digest, complete: true, steps: []Step{}}, nil
	}
	current := trace.entries[0].request.Decision.Transition.Before.Clone()
	report := Report{runNamespace: trace.snapshot.RunNamespace, scopeKey: trace.snapshot.ScopeKey, runID: trace.snapshot.State.RunID(), steps: make([]Step, 0, len(trace.entries))}
	injected := false
	for _, entry := range trace.entries {
		if err := validateEntry(entry, current); err != nil {
			return Report{}, err
		}
		if injection != nil && entry.sequence == injection.Sequence {
			if !effectBoundary(entry.signal) {
				return Report{}, ErrInjectionInvalid
			}
			injected = true
			if injection.Position == InjectionBeforeCommit {
				return replayer.interrupt(report, current, entry, *injection)
			}
		}
		beforeDigest, err := stateDigest(current)
		if err != nil {
			return Report{}, err
		}
		current = entry.request.Decision.Transition.After.Clone()
		afterDigest, err := stateDigest(current)
		if err != nil {
			return Report{}, err
		}
		report.steps = append(report.steps, Step{
			Sequence: entry.sequence, Signal: entry.signal, DecisionDigest: entry.decisionDigest, CommitDigest: entry.commitDigest,
			BeforeDigest: beforeDigest, AfterDigest: afterDigest, EffectCount: len(current.Effects()),
		})
		if injection != nil && entry.sequence == injection.Sequence {
			if injection.Kind == InjectionDuplicateDelivery {
				// An exact duplicate commit observes the already-applied after state
				// and the same commit digest. It produces no new transition.
				continue
			}
			return replayer.interrupt(report, current, entry, *injection)
		}
	}
	if injection != nil && !injected {
		return Report{}, ErrInjectionInvalid
	}
	last := trace.entries[len(trace.entries)-1]
	if trace.snapshot.Revision != current.Sequence() || trace.snapshot.Revision != uint64(len(trace.entries)) || trace.snapshot.Digest != last.commitDigest || !trace.snapshot.State.Equal(current) {
		return Report{}, ErrSnapshotMismatch
	}
	digest, err := stateDigest(current)
	if err != nil {
		return Report{}, err
	}
	report.revision, report.status, report.stateDigest, report.complete = current.Sequence(), current.Status(), digest, true
	if injection != nil {
		injectionResult := InjectionResult{Kind: injection.Kind, Position: injection.Position, Sequence: injection.Sequence, StateDigest: digest}
		report.injection = &injectionResult
	}
	return report, nil
}

func validateEntry(entry JournalEntry, current harness.State) error {
	request := entry.request
	if err := request.Validate(); err != nil {
		return errors.Join(ErrTraceInvalid, err)
	}
	transition := request.Decision.Transition
	if request.RunNamespace != entry.runNamespace || request.ScopeKey != entry.scopeKey || transition.After.RunID() != entry.runID ||
		transition.Sequence != entry.sequence || transition.Signal != entry.signal || transition.OccurredAt != entry.occurredAt ||
		request.ExpectedRevision+1 != entry.sequence || !transition.Before.Equal(current) {
		return ErrTransitionMismatch
	}
	decisionDigest, err := request.Decision.Digest()
	if err != nil {
		return errors.Join(ErrTraceInvalid, err)
	}
	if decisionDigest != entry.decisionDigest {
		return ErrDecisionDigestMismatch
	}
	commitDigest, err := request.Digest()
	if err != nil {
		return errors.Join(ErrTraceInvalid, err)
	}
	if commitDigest != entry.commitDigest {
		return ErrCommitDigestMismatch
	}
	return nil
}

func (replayer *Replayer) interrupt(report Report, state harness.State, entry JournalEntry, injection Injection) (Report, error) {
	result := InjectionResult{Kind: injection.Kind, Position: injection.Position, Sequence: injection.Sequence}
	if injection.Kind == InjectionTimeout {
		occurredAt := injection.OccurredAt
		if occurredAt <= state.UpdatedAtUnixMilli() {
			occurredAt = state.UpdatedAtUnixMilli() + 1
		}
		var err error
		state, result.SyntheticDecisionDigest, err = replayer.injectTimeout(state, occurredAt)
		if err != nil {
			return Report{}, fmt.Errorf("%w: inject timeout after sequence %d: %v", ErrInjectionInvalid, entry.sequence, err)
		}
	}
	digest, err := stateDigest(state)
	if err != nil {
		return Report{}, err
	}
	result.StateDigest = digest
	report.revision, report.status, report.stateDigest, report.complete, report.injection = state.Sequence(), state.Status(), digest, false, &result
	return report, nil
}

// injectTimeout models the Runtime protocol rather than skipping directly to a
// terminal state: record the timeout request, settle active Effects as
// cancelled with the same deadline cause, then fail the Run. No Handler is
// invoked and no receipt payload is fabricated.
func (replayer *Replayer) injectTimeout(state harness.State, occurredAt int64) (harness.State, harness.Digest, error) {
	failure, err := harness.NewEffectFailure(harness.FailureClassDeadline, "replay_injected_timeout")
	if err != nil {
		return harness.State{}, "", err
	}
	cancellation, err := harness.NewCancellationCause(harness.CancellationKindTimeout, occurredAt)
	if err != nil {
		return harness.State{}, "", err
	}
	digests := make([]harness.Digest, 0, 3)
	advance := func(signal harness.Signal) error {
		decision, advanceErr := replayer.kernel.Advance(state, signal)
		if advanceErr != nil {
			return advanceErr
		}
		digest, digestErr := decision.Digest()
		if digestErr != nil {
			return digestErr
		}
		digests = append(digests, digest)
		state = decision.Transition.After
		return nil
	}
	if err = advance(harness.RequestCancellationSignal{Sequence: state.Sequence() + 1, OccurredAt: occurredAt, Cause: failure, Cancellation: cancellation}); err != nil {
		return harness.State{}, "", err
	}
	settlements := make([]harness.EffectSettlement, 0)
	pendingCompensation := false
	for _, effect := range state.Effects() {
		switch effect.State() {
		case harness.EffectStatePrepared, harness.EffectStateExecuting, harness.EffectStateUncertain, harness.EffectStateCompensating:
			cause := failure
			settlements = append(settlements, harness.EffectSettlement{EffectID: effect.ID(), Outcome: harness.EffectOutcomeCancelled, Failure: &cause})
		case harness.EffectStateCompensationPending:
			// The Kernel deliberately cannot claim an unstarted compensation
			// failed. Preserve the injected timeout request and stop at the
			// reconciliation boundary instead of inventing an Effect outcome.
			pendingCompensation = true
		}
	}
	if len(settlements) != 0 {
		occurredAt++
		if err = advance(harness.EffectsSettledSignal{Sequence: state.Sequence() + 1, OccurredAt: occurredAt, Settlements: settlements}); err != nil {
			return harness.State{}, "", err
		}
	}
	if !pendingCompensation {
		occurredAt++
		if err = advance(harness.TimeoutSignal{Sequence: state.Sequence() + 1, OccurredAt: occurredAt, Cause: failure, Cancellation: cancellation}); err != nil {
			return harness.State{}, "", err
		}
	}
	raw, err := json.Marshal(digests)
	if err != nil {
		return harness.State{}, "", fmt.Errorf("encode replay timeout decision digests: %w", err)
	}
	return state, harness.NewDigest(raw), nil
}

func effectBoundary(kind harness.SignalKind) bool {
	switch kind {
	case harness.SignalKindDispatch, harness.SignalKindDispatchStarted, harness.SignalKindEffectStarted, harness.SignalKindEffectsStarted, harness.SignalKindEffectSettled, harness.SignalKindEffectsSettled, harness.SignalKindEffectsSettledComplete:
		return true
	default:
		return false
	}
}

func stateDigest(state harness.State) (harness.Digest, error) {
	raw, err := json.Marshal(state)
	if err != nil {
		return "", fmt.Errorf("encode replay state digest: %w", err)
	}
	return harness.NewDigest(raw), nil
}
