package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-agent/internal/observability"
)

var (
	ErrEffectRuntimeInvalid    = errors.New("effect runtime invalid")
	ErrEffectPreparationFailed = errors.New("effect preparation failed")
	ErrEffectExecutionFailed   = errors.New("effect execution failed")
	ErrEffectAlreadySettled    = errors.New("effect collection already settled")
	ErrEffectRecoveryInvalid   = errors.New("effect recovery state invalid")
	ErrEffectExecutionDeferred = harnessports.ErrEffectExecutionDeferred
)

type effectRunPhase uint8

const (
	effectRunPhaseNew effectRunPhase = iota
	effectRunPhasePrepared
	effectRunPhaseReconcile
	effectRunPhaseSettled
)

// EffectDecisionParticipants lets a product adapter add its projections and
// events at each durable lifecycle boundary without taking ownership of the
// lifecycle ordering itself.
type EffectDecisionParticipants struct {
	Dispatch         DecisionParticipants
	Start            DecisionParticipants
	Settle           DecisionParticipants
	Compiler         EffectParticipantCompiler
	TerminalCompiler EffectTerminalParticipantCompiler
}

// EffectParticipantCompiler is a pure product adapter. It may only compile
// already-frozen facts into atomic projection/event/outbox participants; it
// must not perform Store, Provider, authorization or network I/O.
type EffectParticipantCompiler interface {
	CompileStartEffects(context.Context, []harness.PreparedEffect) (DecisionParticipants, error)
	CompileSettleEffects(context.Context, []harness.PreparedEffect, []harnessports.EffectExecutionOutcome, []harness.EffectSettlement) (DecisionParticipants, error)
}

// EffectTerminalParticipantCompiler may fuse a conclusive successful Effect
// settlement with the product Run's terminal projection. It is deliberately a
// separate capability: ordinary Effects settle without terminating their Run.
type EffectTerminalParticipantCompiler interface {
	CompileTerminalEffects(context.Context, []harness.PreparedEffect, []harnessports.EffectExecutionOutcome, []harness.EffectSettlement) (DecisionParticipants, bool, error)
}

// EffectBatchRun is an immutable report of the work observed by EffectRuntime.
// Item errors remain attached to stable Index + EffectID outcomes and are also
// returned through the method error so callers cannot accidentally ignore them.
type EffectBatchRun struct {
	preparation []harnessports.EffectPreparationOutcome
	execution   []harnessports.EffectExecutionOutcome
	settlements []harness.EffectSettlement
}

func (run EffectBatchRun) PreparationOutcomes() []harnessports.EffectPreparationOutcome {
	return clonePreparationOutcomes(run.preparation)
}

func (run EffectBatchRun) ExecutionOutcomes() []harnessports.EffectExecutionOutcome {
	return cloneExecutionOutcomes(run.execution)
}

func (run EffectBatchRun) Settlements() []harness.EffectSettlement {
	return cloneRuntimeSettlements(run.settlements)
}

// EffectRuntime owns the mandatory side-effect ordering around a RunSession:
// Prepare -> persist PreparedEffect -> mark executing -> Execute -> settle.
// A Handler cannot be invoked before its immutable authorization and call plan
// have committed. Settlement uses a short context detached from caller
// cancellation because stopping a caller cannot undo an external side effect.
type EffectRuntime struct {
	dispatcher        *EffectDispatcher
	settlementTimeout time.Duration
	extensions        *EffectExtensionPipeline
	specDigest        harness.Digest
}

func NewEffectRuntime(dispatcher *EffectDispatcher, settlementTimeout time.Duration) (*EffectRuntime, error) {
	extensions, err := EmptyEffectExtensionPipeline()
	if err != nil {
		return nil, err
	}
	return NewEffectRuntimeWithExtensions(dispatcher, settlementTimeout, extensions)
}

func NewEffectRuntimeWithExtensions(dispatcher *EffectDispatcher, settlementTimeout time.Duration, extensions *EffectExtensionPipeline) (*EffectRuntime, error) {
	if dispatcher == nil || dispatcher.registry == nil || settlementTimeout <= 0 || settlementTimeout > time.Minute || extensions == nil || !extensions.Digest().Valid() {
		return nil, ErrEffectRuntimeInvalid
	}
	registry, err := dispatcher.registry.Snapshot()
	if err != nil {
		return nil, fmt.Errorf("compile Effect Runtime Handler registry: %w", err)
	}
	specDigest, err := CompileEffectRuntimeSpecDigest(registry, extensions.Digest())
	if err != nil {
		return nil, err
	}
	return &EffectRuntime{dispatcher: dispatcher, settlementTimeout: settlementTimeout, extensions: extensions, specDigest: specDigest}, nil
}

func CompileEffectRuntimeSpecDigest(registry harnessports.EffectRegistrySnapshot, extensionDigest harness.Digest) (harness.Digest, error) {
	if !registry.Valid() || !extensionDigest.Valid() {
		return "", ErrEffectRuntimeInvalid
	}
	raw, err := json.Marshal(struct {
		HandlerRegistry harness.Digest `json:"handler_registry_digest"`
		Extensions      harness.Digest `json:"extension_pipeline_digest"`
	}{registry.Digest(), extensionDigest})
	if err != nil {
		return "", fmt.Errorf("compile Effect Runtime Spec digest: %w", err)
	}
	return harness.NewDigest(raw), nil
}

func (runtime *EffectRuntime) SpecDigest() harness.Digest {
	if runtime == nil {
		return ""
	}
	return runtime.specDigest
}

func (runtime *EffectRuntime) RunBatch(ctx context.Context, session *RunSession, requests []harness.EffectRequest, participants EffectDecisionParticipants) (EffectBatchRun, error) {
	if runtime == nil || runtime.dispatcher == nil || session == nil || len(requests) == 0 {
		return EffectBatchRun{}, ErrEffectRuntimeInvalid
	}
	if err := ctx.Err(); err != nil {
		return EffectBatchRun{}, err
	}
	traceEvidence, err := observability.NewTraceEvidence(observability.TraceEvidenceSpec{
		SpecDigest: string(runtime.specDigest), Fence: session.lease.Fence.Token,
	})
	if err != nil {
		return EffectBatchRun{}, fmt.Errorf("compile Effect Runtime trace evidence: %w", err)
	}
	ctx = observability.WithTraceEvidence(ctx, traceEvidence)
	planned, err := runtime.compileRuntimeRequests(session.State(), requests)
	if err != nil {
		return EffectBatchRun{}, err
	}
	requests = planned
	phase, err := existingEffectRunPhase(session.State(), requests)
	if err != nil {
		return EffectBatchRun{}, err
	}
	if session.State().Cancellation() != nil && phase != effectRunPhaseReconcile && phase != effectRunPhaseSettled {
		return EffectBatchRun{}, harness.ErrCancellationRequested
	}
	if err = validateRuntimeCompensationRequests(session.State(), requests); err != nil {
		return EffectBatchRun{}, err
	}
	if phase == effectRunPhaseSettled {
		return EffectBatchRun{}, ErrEffectAlreadySettled
	}
	if phase == effectRunPhasePrepared || phase == effectRunPhaseReconcile {
		prepared, preparation, loadErr := loadRuntimePreparedEffects(ctx, session, requests)
		run := EffectBatchRun{preparation: preparation}
		if loadErr != nil {
			return run, loadErr
		}
		return runtime.runPreparedBatch(ctx, session, prepared, run, participants, phase == effectRunPhasePrepared, phase == effectRunPhaseReconcile)
	}
	if phase == effectRunPhaseNew && runtime.extensions.HasPolicies() {
		report, admissionErr := runtime.extensions.Admit(ctx, requests)
		report.runtimeSpecDigest = runtime.specDigest
		snapshot, snapshotErr := report.Snapshot()
		if snapshotErr != nil {
			return EffectBatchRun{}, errors.Join(admissionErr, fmt.Errorf("freeze Effect Policy decision: %w", snapshotErr))
		}
		policyEvent := harness.DomainEvent{Kind: "effect.policy_decision", Payload: snapshot}
		if admissionErr != nil {
			failure := report.Failure()
			if failure == nil {
				value, failureErr := harness.NewEffectFailure(harness.FailureClassInternal, "effect_policy_failed")
				if failureErr != nil {
					return EffectBatchRun{}, errors.Join(admissionErr, failureErr)
				}
				failure = &value
			}
			_, failErr := session.Fail(ctx, *failure, DecisionParticipants{Events: []harness.DomainEvent{policyEvent}})
			return EffectBatchRun{}, errors.Join(admissionErr, failErr)
		}
		participants.Dispatch.Events = append(append([]harness.DomainEvent(nil), participants.Dispatch.Events...), policyEvent)
	}

	preparation, err := runtime.dispatcher.PrepareBatch(ctx, cloneRuntimeEffects(requests))
	run := EffectBatchRun{preparation: clonePreparationOutcomes(preparation)}
	if err != nil {
		return run, fmt.Errorf("prepare Effect collection: %w", err)
	}
	prepared := make([]harness.PreparedEffect, len(preparation))
	if itemErr := collectPreparationErrors(preparation); itemErr != nil {
		return run, errors.Join(ErrEffectPreparationFailed, itemErr)
	}
	for index, outcome := range preparation {
		prepared[index] = outcome.Prepared.Clone()
	}

	startParticipants := cloneDecisionParticipants(participants.Start)
	if participants.Compiler != nil {
		compiled, compileErr := participants.Compiler.CompileStartEffects(ctx, cloneRuntimePreparedEffects(prepared))
		if compileErr != nil {
			return run, fmt.Errorf("compile start Effect participants: %w", compileErr)
		}
		startParticipants = mergeDecisionParticipants(startParticipants, compiled)
	}
	dispatchParticipants := mergeDecisionParticipants(cloneDecisionParticipants(participants.Dispatch), startParticipants)
	if _, err = session.DispatchStarted(ctx, prepared, dispatchParticipants); err != nil {
		return run, fmt.Errorf("persist executing Effect collection: %w", err)
	}
	return runtime.runPreparedBatch(ctx, session, prepared, run, participants, false, false)
}

func (runtime *EffectRuntime) compileRuntimeRequests(state harness.State, requests []harness.EffectRequest) ([]harness.EffectRequest, error) {
	committed := make(map[harness.EffectID]harness.EffectRequest, len(state.Effects()))
	for _, effect := range state.Effects() {
		committed[effect.ID()] = effect.Request()
	}
	found, unscheduled := 0, true
	for _, request := range requests {
		if existing, ok := committed[request.ID]; ok {
			found++
			unscheduled = unscheduled && existing.Schedule == nil
		}
	}
	// Direct RunSession users that already persisted an unscheduled prepared
	// collection must recover that exact immutable identity. Normal Runtime new
	// work always takes the compiled path below.
	if found == len(requests) && unscheduled {
		return cloneRuntimeEffects(requests), nil
	}
	planned, err := runtime.dispatcher.CompileBatch(cloneRuntimeEffects(requests))
	if err != nil {
		return nil, fmt.Errorf("compile Effect DAG: %w", err)
	}
	return planned, nil
}

func (runtime *EffectRuntime) runPreparedBatch(ctx context.Context, session *RunSession, prepared []harness.PreparedEffect, run EffectBatchRun, participants EffectDecisionParticipants, start, reconcile bool) (EffectBatchRun, error) {
	if len(prepared) == 0 || start && reconcile {
		return run, ErrEffectRecoveryInvalid
	}
	compensations, compensate, err := runtimeCompensationBatch(session.State(), prepared)
	if err != nil {
		return run, err
	}
	ids := make([]harness.EffectID, len(prepared))
	for index, effect := range prepared {
		ids[index] = effect.Request().ID
	}
	if start {
		startParticipants := cloneDecisionParticipants(participants.Start)
		if participants.Compiler != nil {
			compiled, compileErr := participants.Compiler.CompileStartEffects(ctx, cloneRuntimePreparedEffects(prepared))
			if compileErr != nil {
				return run, fmt.Errorf("compile start Effect participants: %w", compileErr)
			}
			startParticipants = mergeDecisionParticipants(startParticipants, compiled)
		}
		if _, err := session.StartEffects(ctx, ids, startParticipants); err != nil {
			return run, fmt.Errorf("mark Effect collection executing: %w", err)
		}
	}
	adaptation, err := session.State().BudgetPolicy().AdaptExecution(session.State().BudgetUsage(), session.State().BudgetReserved(), len(prepared))
	if err != nil {
		return run, fmt.Errorf("adapt Effect execution to BudgetPolicy: %w", err)
	}
	ctx = withEffectConcurrencyLimit(ctx, adaptation.MaxConcurrency())

	var execution []harnessports.EffectExecutionOutcome
	var executionDiagnostic error
	if reconcile {
		execution, err = runtime.dispatcher.RecoverBatch(ctx, prepared)
	} else if compensate {
		execution, err = runtime.dispatcher.CompensateBatch(ctx, compensations)
	} else {
		execution, err = runtime.dispatcher.ExecuteBatch(ctx, prepared)
	}
	run.execution = cloneExecutionOutcomes(execution)
	if err != nil {
		var diagnostic *EffectBatchDiagnosticError
		if errors.As(err, &diagnostic) && len(execution) == len(prepared) {
			executionDiagnostic = err
			err = nil
		} else {
			// No complete, identity-stable outcome collection exists to settle. The
			// Effects deliberately remain executing for lease takeover/reconciliation.
			operation := "execute"
			if reconcile {
				operation = "recover"
			} else if compensate {
				operation = "compensate"
			}
			return run, fmt.Errorf("%s Effect collection: %w", operation, err)
		}
	}
	if deferredErr := deferredEffectExecutionError(execution); deferredErr != nil {
		// A deferred Handler has already committed the Run wait/projection that
		// explains why it stopped. Do not invent a terminal/uncertain settlement:
		// recovery must re-enter this exact prepared Effect continuation.
		return run, deferredErr
	}
	if interrupted := runtimeOwnerInterruption(ctx); interrupted != nil {
		// A plain context cancellation is the local Runtime owner stopping (for
		// example deploy shutdown), not a durable business cancellation. Even if
		// every Handler returned an identity-complete cancellation outcome, no
		// receipt may be committed from that ambiguous local signal. Keep the
		// collection executing so the next lease owner must recover/reconcile it.
		// Contexts cancelled with an explicit cause continue through settlement;
		// those causes represent intentional Run control such as user cancellation.
		return run, fmt.Errorf("Effect collection owner interrupted before durable settlement: %w", interrupted)
	}
	if reconcile {
		if itemErr := collectExecutionErrors(execution); itemErr != nil && !reconciliationFailuresAreConclusive(execution) {
			// Reconciliation is an observation, not the original Effect. A failed
			// query cannot prove that an external mutation failed, so preserve write
			// Effects in executing/uncertain state and keep their recovery obligation.
			// A replay-safe read is the Effect itself: its item outcome is conclusive
			// and may be settled, including a current authorization denial.
			return run, fmt.Errorf("recover Effect collection outcomes: %w", itemErr)
		}
	}
	settlements, itemErr, mappingErr := settlementsFromExecution(execution)
	if mappingErr != nil {
		return run, errors.Join(fmt.Errorf("compile Effect settlements: %w", mappingErr), itemErr)
	}
	run.settlements = cloneRuntimeSettlements(settlements)
	settlementCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), runtime.settlementTimeout)
	settleParticipants := cloneDecisionParticipants(participants.Settle)
	if participants.Compiler != nil {
		compiled, compileErr := participants.Compiler.CompileSettleEffects(settlementCtx, cloneRuntimePreparedEffects(prepared), cloneExecutionOutcomes(execution), cloneRuntimeSettlements(settlements))
		if compileErr != nil {
			cancel()
			return run, errors.Join(fmt.Errorf("compile settle Effect participants: %w", compileErr), itemErr)
		}
		settleParticipants = mergeDecisionParticipants(settleParticipants, compiled)
	}
	complete := false
	if participants.TerminalCompiler != nil {
		compiled, terminal, compileErr := participants.TerminalCompiler.CompileTerminalEffects(settlementCtx, cloneRuntimePreparedEffects(prepared), cloneExecutionOutcomes(execution), cloneRuntimeSettlements(settlements))
		if compileErr != nil {
			cancel()
			return run, errors.Join(fmt.Errorf("compile terminal Effect participants: %w", compileErr), itemErr)
		}
		settleParticipants = mergeDecisionParticipants(settleParticipants, compiled)
		complete = terminal
	}
	var settleErr error
	if complete {
		_, settleErr = session.SettleEffectsComplete(settlementCtx, settlements, settleParticipants)
	} else {
		_, settleErr = session.SettleEffects(settlementCtx, settlements, settleParticipants)
	}
	cancel()
	if settleErr != nil {
		return run, errors.Join(fmt.Errorf("settle Effect collection: %w", settleErr), itemErr)
	}
	var observerErr error
	if runtime.extensions.HasObservers() {
		observerCtx, observerCancel := context.WithTimeout(context.WithoutCancel(ctx), runtime.settlementTimeout)
		observerErr = runtime.extensions.ObserveCommitted(observerCtx, settlements)
		observerCancel()
	}
	if itemErr != nil {
		return run, errors.Join(ErrEffectExecutionFailed, itemErr, executionDiagnostic, observerErr)
	}
	if executionDiagnostic != nil {
		return run, errors.Join(ErrEffectExecutionFailed, executionDiagnostic, observerErr)
	}
	if observerErr != nil {
		return run, observerErr
	}
	if err = ctx.Err(); err != nil {
		return run, err
	}
	return run, nil
}

func runtimeOwnerInterruption(ctx context.Context) error {
	if ctx == nil || ctx.Err() == nil || context.Cause(ctx) != context.Canceled {
		return nil
	}
	return context.Canceled
}

func reconciliationFailuresAreConclusive(outcomes []harnessports.EffectExecutionOutcome) bool {
	found := false
	for _, outcome := range outcomes {
		if outcome.Err == nil {
			continue
		}
		found = true
		if !outcome.Descriptor.Valid() || outcome.Descriptor.Mutability() != harnessports.EffectMutabilityRead || !outcome.Descriptor.AutomaticRetrySafe() {
			return false
		}
	}
	return found
}

func deferredEffectExecutionError(outcomes []harnessports.EffectExecutionOutcome) error {
	var deferred error
	for _, outcome := range outcomes {
		if !errors.Is(outcome.Err, harnessports.ErrEffectExecutionDeferred) {
			continue
		}
		if outcome.Result.Valid() || deferred != nil || len(outcomes) != 1 {
			return errors.Join(ErrEffectExecutionDeferred, ErrEffectRecoveryInvalid)
		}
		deferred = outcome.Err
	}
	if deferred == nil {
		return nil
	}
	return errors.Join(ErrEffectExecutionDeferred, deferred)
}

func collectExecutionErrors(outcomes []harnessports.EffectExecutionOutcome) error {
	errorsByItem := make([]error, 0)
	for _, outcome := range outcomes {
		if outcome.Err != nil {
			errorsByItem = append(errorsByItem, fmt.Errorf("Effect %q at index %d: %w", outcome.EffectID, outcome.Index, outcome.Err))
		}
	}
	return errors.Join(errorsByItem...)
}

func existingEffectRunPhase(state harness.State, requests []harness.EffectRequest) (effectRunPhase, error) {
	if state.Validate() != nil || len(requests) == 0 {
		return 0, ErrEffectRecoveryInvalid
	}
	byID := make(map[harness.EffectID]harness.EffectSnapshot, len(state.Effects()))
	for _, effect := range state.Effects() {
		byID[effect.ID()] = effect
	}
	found := 0
	phase := effectRunPhaseNew
	for _, request := range requests {
		effect, exists := byID[request.ID]
		if !exists {
			continue
		}
		found++
		if !effect.Request().Equal(request) {
			return 0, ErrEffectRecoveryInvalid
		}
		itemPhase := effectRunPhaseSettled
		switch effect.State() {
		case harness.EffectStatePrepared, harness.EffectStateCompensationPending:
			itemPhase = effectRunPhasePrepared
		case harness.EffectStateExecuting, harness.EffectStateCompensating, harness.EffectStateUncertain:
			itemPhase = effectRunPhaseReconcile
		case harness.EffectStateSucceeded, harness.EffectStateFailed, harness.EffectStateCancelled, harness.EffectStateCompensated, harness.EffectStateCompensationFailed:
			itemPhase = effectRunPhaseSettled
		default:
			return 0, ErrEffectRecoveryInvalid
		}
		if found == 1 {
			phase = itemPhase
		} else if phase != itemPhase {
			// Settlement is atomic for one EffectRuntime collection. A mixed phase
			// means this request collection does not match the committed batch.
			return 0, ErrEffectAlreadySettled
		}
	}
	if found == 0 {
		return effectRunPhaseNew, nil
	}
	if found != len(requests) {
		return 0, ErrEffectRecoveryInvalid
	}
	return phase, nil
}

func validateRuntimeCompensationRequests(state harness.State, requests []harness.EffectRequest) error {
	if state.Validate() != nil || len(requests) == 0 {
		return ErrEffectRecoveryInvalid
	}
	byID := make(map[harness.EffectID]harness.EffectSnapshot, len(state.Effects()))
	for _, effect := range state.Effects() {
		byID[effect.ID()] = effect
	}
	compensation := requests[0].Compensates != ""
	for _, request := range requests {
		if (request.Compensates != "") != compensation {
			return ErrEffectRecoveryInvalid
		}
		if !compensation {
			continue
		}
		parent, found := byID[request.Compensates]
		if !found || parent.State() != harness.EffectStateSucceeded || parent.Receipt() == nil {
			return fmt.Errorf("%w: compensation Effect %q parent %q is not durably succeeded", ErrEffectRecoveryInvalid, request.ID, request.Compensates)
		}
	}
	return nil
}

func runtimeCompensationBatch(state harness.State, prepared []harness.PreparedEffect) ([]harnessports.EffectCompensation, bool, error) {
	requests := make([]harness.EffectRequest, len(prepared))
	for index, effect := range prepared {
		requests[index] = effect.Request()
	}
	if err := validateRuntimeCompensationRequests(state, requests); err != nil {
		return nil, false, err
	}
	if requests[0].Compensates == "" {
		return nil, false, nil
	}
	byID := make(map[harness.EffectID]harness.EffectSnapshot, len(state.Effects()))
	for _, effect := range state.Effects() {
		byID[effect.ID()] = effect
	}
	values := make([]harnessports.EffectCompensation, len(prepared))
	for index, effect := range prepared {
		parent := byID[requests[index].Compensates]
		receipt := parent.Receipt()
		original, err := harnessports.NewEffectResultFromReceipt(*receipt)
		if err != nil {
			return nil, false, fmt.Errorf("restore compensation Effect %q parent receipt: %w", requests[index].ID, err)
		}
		value, err := harnessports.NewEffectCompensation(effect, original)
		if err != nil {
			return nil, false, fmt.Errorf("build compensation Effect %q: %w", requests[index].ID, err)
		}
		values[index] = value
	}
	return values, true, nil
}

func loadRuntimePreparedEffects(ctx context.Context, session *RunSession, requests []harness.EffectRequest) ([]harness.PreparedEffect, []harnessports.EffectPreparationOutcome, error) {
	ids := make([]harness.EffectID, len(requests))
	for index, request := range requests {
		ids[index] = request.ID
	}
	records, err := session.LoadPreparedEffects(ctx, ids)
	if err != nil {
		return nil, nil, fmt.Errorf("recover prepared Effect collection: %w", err)
	}
	prepared := make([]harness.PreparedEffect, len(records))
	outcomes := make([]harnessports.EffectPreparationOutcome, len(records))
	for _, record := range records {
		prepared[record.Index] = record.Prepared.Clone()
		outcomes[record.Index] = harnessports.EffectPreparationOutcome{Index: record.Index, EffectID: record.EffectID, Prepared: record.Prepared.Clone()}
	}
	return prepared, outcomes, nil
}

func settlementsFromExecution(outcomes []harnessports.EffectExecutionOutcome) ([]harness.EffectSettlement, error, error) {
	settlements := make([]harness.EffectSettlement, len(outcomes))
	itemErrors := make([]error, 0)
	for index, outcome := range outcomes {
		settlement := harness.EffectSettlement{EffectID: outcome.EffectID}
		if outcome.Err != nil {
			var err error
			settlement.Outcome, settlement.Failure, err = runtimeFailureSettlement(outcome.Err, outcome.Descriptor)
			if err != nil {
				return nil, errors.Join(itemErrors...), fmt.Errorf("Effect %q at index %d failure mapping: %w", outcome.EffectID, outcome.Index, err)
			}
			if outcome.Result.Valid() {
				if outcome.Result.Outcome() != settlement.Outcome || !sameRuntimeFailure(outcome.Result.Failure(), settlement.Failure) {
					return nil, errors.Join(itemErrors...), fmt.Errorf("Effect %q at index %d result/error classification mismatch: %w", outcome.EffectID, outcome.Index, harnessports.ErrEffectExecutionInvalid)
				}
				receipt, receiptErr := outcome.Result.DurableReceipt()
				if receiptErr != nil {
					return nil, errors.Join(itemErrors...), fmt.Errorf("Effect %q at index %d durable uncertain receipt: %w", outcome.EffectID, outcome.Index, receiptErr)
				}
				settlement.Receipt = &receipt
			}
			itemErrors = append(itemErrors, fmt.Errorf("Effect %q at index %d: %w", outcome.EffectID, outcome.Index, outcome.Err))
		} else {
			settlement.Outcome = outcome.Result.Outcome()
			receipt, err := outcome.Result.DurableReceipt()
			if err != nil {
				return nil, errors.Join(itemErrors...), fmt.Errorf("Effect %q at index %d durable receipt: %w", outcome.EffectID, outcome.Index, err)
			}
			settlement.Receipt = &receipt
			settlement.Failure = outcome.Result.Failure()
		}
		settlements[index] = settlement
	}
	return settlements, errors.Join(itemErrors...), nil
}

func sameRuntimeFailure(result, mapped *harness.EffectFailure) bool {
	if result == nil || mapped == nil {
		return result == nil && mapped == nil
	}
	return result.Equal(*mapped)
}

func runtimeFailureSettlement(cause error, descriptor harnessports.EffectDescriptor) (harness.EffectOutcome, *harness.EffectFailure, error) {
	var classified harnessports.EffectExecutionError
	if errors.As(cause, &classified) {
		outcome, failure := classified.EffectOutcome(), classified.EffectFailure()
		if !failure.Valid() {
			return "", nil, harnessports.ErrEffectExecutionInvalid
		}
		return outcome, &failure, nil
	}
	outcome := harness.EffectOutcomeFailed
	class, code := harness.FailureClassInternal, "effect_handler_failed"
	switch {
	case errors.Is(cause, ErrEffectBatchUnsupported):
		class, code = harness.FailureClassInvalidContract, "effect_handler_contract_invalid"
	case errors.Is(cause, ErrEffectBatchResultInvalid) && descriptor.Valid() && descriptor.Mutability() == harnessports.EffectMutabilityWrite:
		outcome, class, code = harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_invalid"
	case errors.Is(cause, ErrEffectBatchResultInvalid):
		class, code = harness.FailureClassInvalidContract, "effect_handler_contract_invalid"
	case errors.Is(cause, context.Canceled) && descriptor.Valid() && descriptor.Cancellation() == harnessports.EffectCancellationUncertain:
		outcome, class, code = harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_unknown"
	case errors.Is(cause, context.Canceled):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassCanceled, "effect_cancelled"
	case errors.Is(cause, context.DeadlineExceeded) && descriptor.Valid() && descriptor.Timeout() == harnessports.EffectTimeoutUncertain:
		outcome, class, code = harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_unknown"
	case errors.Is(cause, context.DeadlineExceeded):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassDeadline, "effect_deadline_exceeded"
	case descriptor.Valid() && descriptor.Mutability() == harnessports.EffectMutabilityWrite:
		// Once Runtime has marked a write Effect executing, an unclassified
		// Handler failure cannot prove that the external commit point was not
		// crossed. Fail closed into reconciliation instead of enabling a blind
		// retry. Handlers must use ClassifiedEffectError for a proven pre-commit
		// rejection such as invalid input or denied authorization.
		outcome, class, code = harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_unknown"
	}
	failure, err := harness.NewEffectFailure(class, code)
	if err != nil {
		return "", nil, fmt.Errorf("build Effect failure %s/%s: %w", class, code, err)
	}
	return outcome, &failure, nil
}

func collectPreparationErrors(outcomes []harnessports.EffectPreparationOutcome) error {
	itemErrors := make([]error, 0)
	for _, outcome := range outcomes {
		if outcome.Err != nil {
			itemErrors = append(itemErrors, fmt.Errorf("Effect %q at index %d: %w", outcome.EffectID, outcome.Index, outcome.Err))
		}
	}
	return errors.Join(itemErrors...)
}

func clonePreparationOutcomes(values []harnessports.EffectPreparationOutcome) []harnessports.EffectPreparationOutcome {
	if len(values) == 0 {
		return nil
	}
	cloned := make([]harnessports.EffectPreparationOutcome, len(values))
	for index, value := range values {
		cloned[index] = value
		cloned[index].Prepared = value.Prepared.Clone()
	}
	return cloned
}

func cloneExecutionOutcomes(values []harnessports.EffectExecutionOutcome) []harnessports.EffectExecutionOutcome {
	return append([]harnessports.EffectExecutionOutcome(nil), values...)
}

func cloneDecisionParticipants(value DecisionParticipants) DecisionParticipants {
	return DecisionParticipants{
		Events: append([]harness.DomainEvent(nil), value.Events...), Projections: append([]harness.ProjectionMutation(nil), value.Projections...), Outbox: append([]harness.OutboxMessage(nil), value.Outbox...),
	}
}

func mergeDecisionParticipants(left, right DecisionParticipants) DecisionParticipants {
	left.Events = append(left.Events, right.Events...)
	left.Projections = append(left.Projections, right.Projections...)
	left.Outbox = append(left.Outbox, right.Outbox...)
	return left
}
