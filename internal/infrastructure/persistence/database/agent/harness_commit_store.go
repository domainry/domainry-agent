package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-orm/query"
)

// HarnessProjectionHandler executes one Enterprise-owned synchronous
// projection batch inside the same SQL transaction as the Kernel decision.
// Implementations must use a real batch write rather than call a single-item
// method once per mutation.
type HarnessProjectionHandler interface {
	HandlerKey() string
	ApplyHarnessProjections(context.Context, modulehost.Executor, []harness.ProjectionMutation) error
}

// HarnessCommitStore is the SQL adapter for the atomic Harness commit
// boundary. The pure Kernel never imports this package or database/sql.
type HarnessCommitStore struct {
	store         *Store
	handlers      map[string]HarnessProjectionHandler
	retryObserver harnessCommitRetryObserver
}

// harnessCommitRetryObserver observes a complete transaction attempt only
// after the database profile has classified its failure as transient. The
// observer is intentionally synchronous and read-only: retry evidence must
// describe the exact attempt that just failed without changing commit
// behavior or swallowing the original error.
type harnessCommitRetryObserver interface {
	ObserveHarnessCommitRetry(harnessCommitRetryEvent)
}

type harnessCommitRetryEvent struct {
	Attempt int
	Err     error
}

func NewHarnessCommitStore(store *Store, handlers ...HarnessProjectionHandler) (*HarnessCommitStore, error) {
	if store == nil {
		return nil, fmt.Errorf("Harness commit store is required")
	}
	value := &HarnessCommitStore{store: store, handlers: make(map[string]HarnessProjectionHandler, len(handlers)+1)}
	builtin := harnessChildDeliveryProjectionHandler{store: store}
	value.handlers[builtin.HandlerKey()] = builtin
	for _, handler := range handlers {
		if handler == nil || !stableHarnessKey(handler.HandlerKey()) || value.handlers[handler.HandlerKey()] != nil {
			return nil, fmt.Errorf("Harness projection handler registry is invalid")
		}
		value.handlers[handler.HandlerKey()] = handler
	}
	return value, nil
}

func (s *HarnessCommitStore) CommitDecision(ctx context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	if s == nil || s.store == nil {
		return harness.CommitReceipt{}, fmt.Errorf("Harness commit store is unavailable")
	}
	receipt, err := retryHarnessCommitObserved(ctx, s.store.IsTransientError, s.retryObserver, func() (harness.CommitReceipt, error) {
		return s.commitDecisionOnce(ctx, request)
	})
	if err != nil {
		correlation := harnessCommitCorrelationFromError(err, newHarnessCommitCorrelation(request))
		correlation.Retryable = s.store.IsTransientError(err)
		return harness.CommitReceipt{}, correlateHarnessCommitError(err, correlation)
	}
	return receipt, nil
}

func (s *HarnessCommitStore) commitDecisionOnce(ctx context.Context, request harness.CommitRequest) (receipt harness.CommitReceipt, returnErr error) {
	if s == nil || s.store == nil {
		return harness.CommitReceipt{}, fmt.Errorf("Harness commit store is unavailable")
	}
	item, err := newHarnessBatchCommitItem(0, request)
	if err != nil {
		return harness.CommitReceipt{}, err
	}
	if atomicReceipt, handled, atomicErr := s.tryCommitDecisionAtomically(ctx, request, item); handled {
		return atomicReceipt, atomicErr
	}
	var releaseDigest harness.Digest
	defer func() {
		if returnErr != nil {
			correlation := newHarnessCommitCorrelation(request)
			correlation.ReleaseDigest = releaseDigest
			returnErr = correlateHarnessCommitError(returnErr, correlation)
		}
	}()
	projectionBatches, err := s.compileProjectionBatches(request.Projections)
	if err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("compile Harness projection batches: %w", err)
	}

	// The Run revision, lease owner and fencing token form the physical CAS.
	// READ COMMITTED avoids PostgreSQL SSI aborting independent Runs that touch
	// the same Journal/Effect indexes; the complete transaction is still retried
	// for deadlocks, connection failures and any remaining transient errors.
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("begin Harness decision transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback Harness decision transaction: %w", rollbackErr))
		}
	}()

	current, found, err := s.loadCommittedState(ctx, tx, request.RunNamespace, request.ScopeKey, request.Decision.Transition.After.RunID())
	if err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("load committed Harness state for run %q: %w", request.Decision.Transition.After.RunID(), err)
	}
	if !found {
		return harness.CommitReceipt{}, fmt.Errorf("load committed Harness state for run %q: %w", request.Decision.Transition.After.RunID(), harness.ErrRevisionConflict)
	}
	releaseDigest = current.ReleaseDigest
	if current.Fence != request.Fence {
		return harness.CommitReceipt{}, fmt.Errorf("commit Harness run %q with stale fence: %w", current.State.RunID(), harness.ErrFenceRejected)
	}
	if current.Revision == request.ExpectedRevision+1 && current.Digest == item.commitDigest {
		return harness.CommitReceipt{RunID: current.State.RunID(), Revision: current.Revision, Digest: current.Digest, Duplicate: true}, nil
	}
	if current.Revision != request.ExpectedRevision || !sameHarnessState(current.State, request.Decision.Transition.Before) {
		return harness.CommitReceipt{}, fmt.Errorf("commit Harness run %q at revision %d: %w", current.State.RunID(), request.ExpectedRevision, harness.ErrRevisionConflict)
	}
	childResults, err := s.loadHarnessChildResults(ctx, tx, []harnessBatchCommitItem{item})
	if err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("load Harness child results for run %q: %w", current.State.RunID(), err)
	}
	childControls, err := s.loadHarnessChildControls(ctx, tx, []harnessBatchCommitItem{item})
	if err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("load Harness child controls for run %q: %w", current.State.RunID(), err)
	}

	// Fence the Kernel row before Enterprise projections are allowed to clear or
	// transfer the lease. The transaction still rolls this CAS back with every
	// later participant on any failure.
	if err = s.updateRunState(ctx, tx, request, item.commitDigest, item.stateJSON); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("update Harness state for run %q: %w", current.State.RunID(), err)
	}
	if err = s.insertJournal(ctx, tx, request, item.decisionDigest, item.commitDigest, item.commitJSON); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("insert Harness Journal for run %q: %w", current.State.RunID(), err)
	}
	if err = s.commitEffects(ctx, tx, request); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("commit Harness Effects for run %q: %w", current.State.RunID(), err)
	}
	if err = s.insertOutbox(ctx, tx, request); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("insert Harness Outbox for run %q: %w", current.State.RunID(), err)
	}
	if err = s.insertHarnessChildResults(ctx, tx, childResults); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("insert Harness child results for run %q: %w", current.State.RunID(), err)
	}
	if err = s.insertHarnessChildControls(ctx, tx, childControls); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("insert Harness child controls for run %q: %w", current.State.RunID(), err)
	}
	if err = s.settleHarnessChildControls(ctx, tx, []harnessBatchCommitItem{item}); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("settle Harness child controls for run %q: %w", current.State.RunID(), err)
	}
	for _, batch := range projectionBatches {
		if err = batch.handler.ApplyHarnessProjections(ctx, tx, batch.mutations); err != nil {
			return harness.CommitReceipt{}, fmt.Errorf("apply Harness projection %q for run %q: %w", batch.handler.HandlerKey(), current.State.RunID(), err)
		}
	}
	if err = tx.Commit(); err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("commit Harness decision transaction for run %q: %w", current.State.RunID(), err)
	}
	return harness.CommitReceipt{RunID: request.Decision.Transition.After.RunID(), Revision: request.ExpectedRevision + 1, Digest: item.commitDigest}, nil
}

type harnessBatchCommitItem struct {
	index          int
	request        harness.CommitRequest
	commitDigest   harness.Digest
	decisionDigest harness.Digest
	commitJSON     []byte
	stateJSON      []byte
}

// newHarnessBatchCommitItem is the one encoding boundary for a durable
// decision. The commit digest is calculated from the exact JSON stored in the
// Journal, so callers never validate and marshal the complete request twice.
func newHarnessBatchCommitItem(index int, request harness.CommitRequest) (harnessBatchCommitItem, error) {
	if err := request.Validate(); err != nil {
		return harnessBatchCommitItem{}, fmt.Errorf("validate Harness commit item %d: %w", index, err)
	}
	commitJSON, err := json.Marshal(request)
	if err != nil {
		return harnessBatchCommitItem{}, fmt.Errorf("encode Harness commit item %d: %w", index, err)
	}
	decisionJSON, err := json.Marshal(request.Decision)
	if err != nil {
		return harnessBatchCommitItem{}, fmt.Errorf("encode Harness decision item %d: %w", index, err)
	}
	stateJSON, err := json.Marshal(request.Decision.Transition.After)
	if err != nil {
		return harnessBatchCommitItem{}, fmt.Errorf("encode Harness state item %d: %w", index, err)
	}
	return harnessBatchCommitItem{
		index: index, request: request,
		commitDigest: harness.NewDigest(commitJSON), decisionDigest: harness.NewDigest(decisionJSON),
		commitJSON: commitJSON, stateJSON: stateJSON,
	}, nil
}

// CommitDecisionBatch is the set-based boundary used when one policy resolves
// many independent Runs at once. Effects and Outbox have their own collection
// protocols; this method deliberately accepts only lifecycle/projection/event
// decisions so it cannot hide a loop of external or single-Effect work.
func (s *HarnessCommitStore) CommitDecisionBatch(ctx context.Context, requests []harness.CommitRequest) ([]harness.CommitReceipt, error) {
	if s == nil || s.store == nil {
		return nil, fmt.Errorf("Harness commit store is unavailable")
	}
	receipts, err := retryHarnessCommitObserved(ctx, s.store.IsTransientError, s.retryObserver, func() ([]harness.CommitReceipt, error) {
		return s.commitDecisionBatchOnce(ctx, requests)
	})
	if err != nil {
		correlation := harnessCommitBatchCorrelation(requests)
		correlation.Retryable = s.store.IsTransientError(err)
		return nil, correlateHarnessCommitError(err, correlation)
	}
	return receipts, nil
}

func (s *HarnessCommitStore) commitDecisionBatchOnce(ctx context.Context, requests []harness.CommitRequest) (receipts []harness.CommitReceipt, returnErr error) {
	if s == nil || s.store == nil || len(requests) == 0 || len(requests) > 500 {
		return nil, harness.ErrCommitInvalid
	}
	items := make([]harnessBatchCommitItem, len(requests))
	allMutations := make([]harness.ProjectionMutation, 0, len(requests))
	seenRuns := make(map[string]bool, len(requests))
	seenProjections := make(map[string]bool, len(requests))
	for index, request := range requests {
		if len(request.PreparedEffects) != 0 || len(request.Decision.Effects) != 0 || len(request.Outbox) != 0 {
			return nil, fmt.Errorf("validate Harness commit batch item %d: %w", index, harness.ErrCommitInvalid)
		}
		key := harnessCommitRunKey(request.RunNamespace, request.ScopeKey, request.Decision.Transition.After.RunID())
		if seenRuns[key] {
			return nil, fmt.Errorf("validate Harness commit batch item %d duplicate Run: %w", index, harness.ErrCommitInvalid)
		}
		seenRuns[key] = true
		for _, mutation := range request.Projections {
			projectionKey := mutation.HandlerKey + "\x00" + mutation.IdempotencyKey
			if seenProjections[projectionKey] {
				return nil, fmt.Errorf("validate Harness commit batch item %d duplicate projection: %w", index, harness.ErrCommitInvalid)
			}
			seenProjections[projectionKey] = true
		}
		item, err := newHarnessBatchCommitItem(index, request)
		if err != nil {
			return nil, err
		}
		items[index] = item
		allMutations = append(allMutations, request.Projections...)
	}
	if _, err := s.compileProjectionBatches(allMutations); err != nil {
		return nil, fmt.Errorf("compile Harness batch projections: %w", err)
	}

	// The set-based UPDATE verifies every Run CAS and rolls the transaction back
	// unless all pending rows match their revision and fence.
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, fmt.Errorf("begin Harness decision batch transaction: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback Harness decision batch transaction: %w", rollbackErr))
		}
	}()
	committed, err := s.loadCommittedStateBatch(ctx, tx, items)
	if err != nil {
		return nil, fmt.Errorf("load committed Harness state batch: %w", err)
	}
	receipts = make([]harness.CommitReceipt, len(items))
	pending := make([]harnessBatchCommitItem, 0, len(items))
	pendingMutations := make([]harness.ProjectionMutation, 0, len(allMutations))
	for _, item := range items {
		request := item.request
		key := harnessCommitRunKey(request.RunNamespace, request.ScopeKey, request.Decision.Transition.After.RunID())
		current, found := committed[key]
		if !found {
			return nil, fmt.Errorf("load Harness batch item %d run %q: %w", item.index, request.Decision.Transition.After.RunID(), harness.ErrRevisionConflict)
		}
		if current.Fence != request.Fence {
			return nil, fmt.Errorf("commit Harness batch item %d run %q with stale fence: %w", item.index, current.State.RunID(), harness.ErrFenceRejected)
		}
		if current.Revision == request.ExpectedRevision+1 && current.Digest == item.commitDigest {
			receipts[item.index] = harness.CommitReceipt{RunID: current.State.RunID(), Revision: current.Revision, Digest: current.Digest, Duplicate: true}
			continue
		}
		if current.Revision != request.ExpectedRevision || !sameHarnessState(current.State, request.Decision.Transition.Before) {
			return nil, fmt.Errorf("commit Harness batch item %d run %q at revision %d: %w", item.index, current.State.RunID(), request.ExpectedRevision, harness.ErrRevisionConflict)
		}
		pending = append(pending, item)
		pendingMutations = append(pendingMutations, request.Projections...)
		receipts[item.index] = harness.CommitReceipt{
			RunID: request.Decision.Transition.After.RunID(), Revision: request.ExpectedRevision + 1, Digest: item.commitDigest,
		}
	}
	if len(pending) == 0 {
		return receipts, nil
	}
	childResults, err := s.loadHarnessChildResults(ctx, tx, pending)
	if err != nil {
		return nil, fmt.Errorf("load Harness child result batch: %w", err)
	}
	childControls, err := s.loadHarnessChildControls(ctx, tx, pending)
	if err != nil {
		return nil, fmt.Errorf("load Harness child control batch: %w", err)
	}
	if err = s.updateRunStateBatch(ctx, tx, pending); err != nil {
		return nil, fmt.Errorf("update Harness state batch: %w", err)
	}
	if err = s.insertJournalBatch(ctx, tx, pending); err != nil {
		return nil, fmt.Errorf("insert Harness Journal batch: %w", err)
	}
	if err = s.insertHarnessChildResults(ctx, tx, childResults); err != nil {
		return nil, fmt.Errorf("insert Harness child result batch: %w", err)
	}
	if err = s.insertHarnessChildControls(ctx, tx, childControls); err != nil {
		return nil, fmt.Errorf("insert Harness child control batch: %w", err)
	}
	if err = s.settleHarnessChildControls(ctx, tx, pending); err != nil {
		return nil, fmt.Errorf("settle Harness child control batch: %w", err)
	}
	projectionBatches, err := s.compileProjectionBatches(pendingMutations)
	if err != nil {
		return nil, fmt.Errorf("compile pending Harness projection batches: %w", err)
	}
	for _, batch := range projectionBatches {
		if err = batch.handler.ApplyHarnessProjections(ctx, tx, batch.mutations); err != nil {
			return nil, fmt.Errorf("apply Harness projection batch %q: %w", batch.handler.HandlerKey(), err)
		}
	}
	if err = tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit Harness decision batch transaction: %w", err)
	}
	return receipts, nil
}

const harnessCommitMaxTransientAttempts = 64

func retryHarnessCommit[T any](ctx context.Context, isTransient func(error) bool, operation func() (T, error)) (T, error) {
	return retryHarnessCommitObserved(ctx, isTransient, nil, operation)
}

func retryHarnessCommitObserved[T any](ctx context.Context, isTransient func(error) bool, observer harnessCommitRetryObserver, operation func() (T, error)) (T, error) {
	var zero T
	if ctx == nil || isTransient == nil || operation == nil {
		return zero, fmt.Errorf("Harness commit retry is invalid")
	}
	var lastErr error
	for attempt := 0; attempt < harnessCommitMaxTransientAttempts; attempt++ {
		value, err := operation()
		if err == nil {
			return value, nil
		}
		if !isTransient(err) {
			return zero, err
		}
		lastErr = err
		if observer != nil {
			observer.ObserveHarnessCommitRetry(harnessCommitRetryEvent{Attempt: attempt + 1, Err: err})
		}
		baseMillis := int64(1) << min(attempt, 6)
		jitterMillis := time.Now().UnixNano() % baseMillis
		delay := time.Duration(baseMillis+jitterMillis) * time.Millisecond
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return zero, fmt.Errorf("Harness commit retry cancelled: %w", errors.Join(ctx.Err(), lastErr))
		case <-timer.C:
		}
	}
	return zero, fmt.Errorf("Harness commit transient retry exhausted after %d attempts: %w", harnessCommitMaxTransientAttempts, lastErr)
}

type harnessRunIdentity struct {
	namespace string
	scopeKey  string
	runID     harness.RunID
}

type loadedHarnessCommittedState struct {
	harness.CommittedState
	ReleaseDigest harness.Digest
}

func (state loadedHarnessCommittedState) Valid() bool {
	// Release identity is an observability fact owned by formal Harness
	// admission and the active-Runtime gate. This loader is also used while
	// constructing and inspecting non-active Kernel state, so logging must not
	// change the commit-validity contract.
	return state.CommittedState.Valid()
}

type harnessQueryContext interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func (s *HarnessCommitStore) loadCommittedStateBatch(ctx context.Context, tx *sql.Tx, items []harnessBatchCommitItem) (map[string]loadedHarnessCommittedState, error) {
	identities := make([]harnessRunIdentity, len(items))
	for index, item := range items {
		identities[index] = harnessRunIdentity{
			namespace: item.request.RunNamespace, scopeKey: item.request.ScopeKey, runID: item.request.Decision.Transition.After.RunID(),
		}
	}
	return s.loadCommittedStates(ctx, tx, identities)
}

func (s *HarnessCommitStore) loadCommittedStates(ctx context.Context, database harnessQueryContext, identities []harnessRunIdentity) (map[string]loadedHarnessCommittedState, error) {
	if len(identities) == 0 || len(identities) > 500 {
		return nil, harness.ErrCommitInvalid
	}
	predicates := make([]query.Predicate, len(identities))
	seen := make(map[string]bool, len(identities))
	for index, identity := range identities {
		key := harnessCommitRunKey(identity.namespace, identity.scopeKey, identity.runID)
		if !stableHarnessKey(identity.namespace) || !stableHarnessKey(identity.scopeKey) || strings.TrimSpace(string(identity.runID)) == "" || seen[key] {
			return nil, harness.ErrCommitInvalid
		}
		seen[key] = true
		predicates[index] = query.And(
			query.Equal("run_kind", identity.namespace), query.Equal("scope_key", identity.scopeKey), query.Equal("run_id", string(identity.runID)),
		)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns(
			"run_kind", "scope_key", "run_id", "harness_release_digest", "harness_memory_read", "kernel_state_json", "kernel_revision", "kernel_commit_digest", "kernel_lease_owner", "kernel_fencing_token",
			"kernel_status", "kernel_step_state", "kernel_attempt_state", "kernel_wait_state", "kernel_attempt_number", "kernel_protocol_corrections",
			"kernel_retry_max_attempts", "kernel_retry_base_delay_ms", "kernel_retry_max_delay_ms", "kernel_retry_jitter_basis_points", "kernel_retry_max_elapsed_ms",
			"kernel_budget_max_steps", "kernel_budget_max_model_attempts", "kernel_budget_max_tool_calls", "kernel_budget_max_input_tokens", "kernel_budget_max_output_tokens",
			"kernel_budget_max_cost_micros", "kernel_budget_max_cost_units", "kernel_budget_max_duration_ms", "kernel_budget_max_delegated_cost_units",
			"kernel_budget_usage_steps", "kernel_budget_usage_model_attempts", "kernel_budget_usage_tool_calls", "kernel_budget_usage_input_tokens", "kernel_budget_usage_output_tokens",
			"kernel_budget_usage_cost_micros", "kernel_budget_usage_cost_units", "kernel_budget_usage_duration_ms", "kernel_budget_usage_delegated_cost_units",
			"kernel_budget_reserved_steps", "kernel_budget_reserved_model_attempts", "kernel_budget_reserved_tool_calls", "kernel_budget_reserved_input_tokens", "kernel_budget_reserved_output_tokens",
			"kernel_budget_reserved_cost_micros", "kernel_budget_reserved_cost_units", "kernel_budget_reserved_duration_ms", "kernel_budget_reserved_delegated_cost_units",
			"kernel_failure_class", "kernel_failure_code", "kernel_cancellation_kind", "kernel_cancellation_requested_at", "kernel_updated_at", "kernel_retry_at",
		).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, err
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	states := make(map[string]loadedHarnessCommittedState, len(identities))
	for rows.Next() {
		var namespace, scopeKey, runID string
		var raw []byte
		var revision, fenceToken, attemptNumber, protocolCorrections, kernelUpdatedAt, nextAttemptAt int64
		var retryMaxAttempts, retryBaseDelay, retryMaxDelay, retryJitterBPS, retryMaxElapsed int64
		var budget harnessBudgetProjection
		var budgetUsage harnessBudgetUsageProjection
		var budgetReserved harnessBudgetUsageProjection
		var releaseDigest, digest, owner, status, step, attempt, wait string
		var failureClass, failureCode, cancellationKind sql.NullString
		var cancellationRequestedAt sql.NullInt64
		var memoryRead bool
		if err = rows.Scan(
			&namespace, &scopeKey, &runID, &releaseDigest, &memoryRead, &raw, &revision, &digest, &owner, &fenceToken,
			&status, &step, &attempt, &wait, &attemptNumber, &protocolCorrections,
			&retryMaxAttempts, &retryBaseDelay, &retryMaxDelay, &retryJitterBPS, &retryMaxElapsed,
			&budget.maxSteps, &budget.maxModelAttempts, &budget.maxToolCalls, &budget.maxInputTokens, &budget.maxOutputTokens,
			&budget.maxCostMicros, &budget.maxCostUnits, &budget.maxDuration, &budget.maxDelegatedCostUnits,
			&budgetUsage.steps, &budgetUsage.modelAttempts, &budgetUsage.toolCalls, &budgetUsage.inputTokens, &budgetUsage.outputTokens,
			&budgetUsage.costMicros, &budgetUsage.costUnits, &budgetUsage.duration, &budgetUsage.delegatedCostUnits,
			&budgetReserved.steps, &budgetReserved.modelAttempts, &budgetReserved.toolCalls, &budgetReserved.inputTokens, &budgetReserved.outputTokens,
			&budgetReserved.costMicros, &budgetReserved.costUnits, &budgetReserved.duration, &budgetReserved.delegatedCostUnits,
			&failureClass, &failureCode, &cancellationKind, &cancellationRequestedAt, &kernelUpdatedAt, &nextAttemptAt,
		); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if revision < 0 || len(raw) == 0 {
			return nil, errorsJoinClose(harness.ErrCommitInvalid, rows)
		}
		var state harness.State
		if err = json.Unmarshal(raw, &state); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("decode committed Kernel state for run %q: %w", runID, err), rows)
		}
		if !sameHarnessStateProjection(state, status, step, attempt, wait, attemptNumber, protocolCorrections, retryMaxAttempts, retryBaseDelay, retryMaxDelay, retryJitterBPS, retryMaxElapsed, budget, budgetUsage, budgetReserved, failureClass, failureCode, cancellationKind, cancellationRequestedAt, kernelUpdatedAt, nextAttemptAt) {
			return nil, errorsJoinClose(fmt.Errorf("%w: Kernel state projection drift for run %q", harness.ErrCommitInvalid, runID), rows)
		}
		committed := loadedHarnessCommittedState{
			CommittedState: harness.CommittedState{RunNamespace: namespace, ScopeKey: scopeKey, Revision: uint64(revision), Fence: harness.LeaseFence{Owner: owner, Token: fenceToken}, Digest: harness.Digest(digest), MemoryRead: memoryRead, State: state},
			ReleaseDigest:  harness.Digest(releaseDigest),
		}
		key := harnessCommitRunKey(namespace, scopeKey, harness.RunID(runID))
		if !committed.Valid() || state.RunID() != harness.RunID(runID) || states[key].Valid() {
			return nil, errorsJoinClose(harness.ErrCommitInvalid, rows)
		}
		states[key] = committed
	}
	if err = rows.Err(); err != nil {
		return nil, errorsJoinClose(err, rows)
	}
	return states, rows.Close()
}

func (s *HarnessCommitStore) updateRunStateBatch(ctx context.Context, tx *sql.Tx, items []harnessBatchCommitItem) error {
	matches := make([]query.Predicate, len(items))
	after := make([]harness.State, len(items))
	failureClass, failureCode := make([]any, len(items)), make([]any, len(items))
	cancellationKind, cancellationRequestedAt := make([]any, len(items)), make([]any, len(items))
	for index, item := range items {
		after[index] = item.request.Decision.Transition.After
		matches[index] = query.And(
			query.Equal("run_kind", item.request.RunNamespace), query.Equal("scope_key", item.request.ScopeKey), query.Equal("run_id", string(after[index].RunID())),
			query.Equal("kernel_revision", int64(item.request.ExpectedRevision)), query.Equal("kernel_lease_owner", item.request.Fence.Owner), query.Equal("kernel_fencing_token", item.request.Fence.Token),
		)
		if failure := after[index].Failure(); failure != nil {
			failureClass[index], failureCode[index] = string(failure.Class()), failure.Code()
		}
		if cancellation := after[index].Cancellation(); cancellation != nil {
			cancellationKind[index], cancellationRequestedAt[index] = string(cancellation.Kind()), cancellation.RequestedAtUnixMilli()
		}
	}
	builder := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).
		SetExpression("kernel_commit_digest", harnessBatchCase(matches, func(index int) any { return string(items[index].commitDigest) }, "kernel_commit_digest")).
		SetExpression("kernel_revision", harnessBatchCase(matches, func(index int) any { return int64(after[index].Sequence()) }, "kernel_revision")).
		SetExpression("kernel_state_json", harnessBatchCase(matches, func(index int) any { return items[index].stateJSON }, "kernel_state_json")).
		SetExpression("kernel_status", harnessBatchCase(matches, func(index int) any { return string(after[index].Status()) }, "kernel_status")).
		SetExpression("kernel_step_state", harnessBatchCase(matches, func(index int) any { return string(after[index].Step()) }, "kernel_step_state")).
		SetExpression("kernel_attempt_state", harnessBatchCase(matches, func(index int) any { return string(after[index].Attempt()) }, "kernel_attempt_state")).
		SetExpression("kernel_wait_state", harnessBatchCase(matches, func(index int) any { return string(after[index].Wait()) }, "kernel_wait_state")).
		SetExpression("kernel_attempt_number", harnessBatchCase(matches, func(index int) any { return int64(after[index].AttemptNumber()) }, "kernel_attempt_number")).
		SetExpression("kernel_protocol_corrections", harnessBatchCase(matches, func(index int) any { return int64(after[index].ProtocolCorrections()) }, "kernel_protocol_corrections")).
		SetExpression("kernel_budget_usage_steps", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().Steps() }, "kernel_budget_usage_steps")).
		SetExpression("kernel_budget_usage_model_attempts", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().ModelAttempts() }, "kernel_budget_usage_model_attempts")).
		SetExpression("kernel_budget_usage_tool_calls", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().ToolCalls() }, "kernel_budget_usage_tool_calls")).
		SetExpression("kernel_budget_usage_input_tokens", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().InputTokens() }, "kernel_budget_usage_input_tokens")).
		SetExpression("kernel_budget_usage_output_tokens", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().OutputTokens() }, "kernel_budget_usage_output_tokens")).
		SetExpression("kernel_budget_usage_cost_micros", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().CostMicros() }, "kernel_budget_usage_cost_micros")).
		SetExpression("kernel_budget_usage_cost_units", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().CostUnits() }, "kernel_budget_usage_cost_units")).
		SetExpression("kernel_budget_usage_duration_ms", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().DurationMilliseconds() }, "kernel_budget_usage_duration_ms")).
		SetExpression("kernel_budget_usage_delegated_cost_units", harnessBatchCase(matches, func(index int) any { return after[index].BudgetUsage().DelegatedCostUnits() }, "kernel_budget_usage_delegated_cost_units")).
		SetExpression("kernel_budget_reserved_steps", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().Steps() }, "kernel_budget_reserved_steps")).
		SetExpression("kernel_budget_reserved_model_attempts", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().ModelAttempts() }, "kernel_budget_reserved_model_attempts")).
		SetExpression("kernel_budget_reserved_tool_calls", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().ToolCalls() }, "kernel_budget_reserved_tool_calls")).
		SetExpression("kernel_budget_reserved_input_tokens", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().InputTokens() }, "kernel_budget_reserved_input_tokens")).
		SetExpression("kernel_budget_reserved_output_tokens", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().OutputTokens() }, "kernel_budget_reserved_output_tokens")).
		SetExpression("kernel_budget_reserved_cost_micros", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().CostMicros() }, "kernel_budget_reserved_cost_micros")).
		SetExpression("kernel_budget_reserved_cost_units", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().CostUnits() }, "kernel_budget_reserved_cost_units")).
		SetExpression("kernel_budget_reserved_duration_ms", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().DurationMilliseconds() }, "kernel_budget_reserved_duration_ms")).
		SetExpression("kernel_budget_reserved_delegated_cost_units", harnessBatchCase(matches, func(index int) any { return after[index].BudgetReserved().DelegatedCostUnits() }, "kernel_budget_reserved_delegated_cost_units")).
		SetExpression("kernel_failure_class", harnessBatchCase(matches, func(index int) any { return failureClass[index] }, "kernel_failure_class")).
		SetExpression("kernel_failure_code", harnessBatchCase(matches, func(index int) any { return failureCode[index] }, "kernel_failure_code")).
		SetExpression("kernel_cancellation_kind", harnessBatchCase(matches, func(index int) any { return cancellationKind[index] }, "kernel_cancellation_kind")).
		SetExpression("kernel_cancellation_requested_at", harnessBatchCase(matches, func(index int) any { return cancellationRequestedAt[index] }, "kernel_cancellation_requested_at")).
		SetExpression("kernel_updated_at", harnessBatchCase(matches, func(index int) any { return after[index].UpdatedAtUnixMilli() }, "kernel_updated_at")).
		SetExpression("kernel_retry_at", harnessBatchCase(matches, func(index int) any { return after[index].RetryAtUnixMilli() }, "kernel_retry_at")).
		SetExpression("ready_at", harnessBatchCase(matches, func(index int) any { return after[index].RetryAtUnixMilli() }, "ready_at")).
		SetExpression("harness_child_admission_closed", harnessBatchCase(matches, func(index int) any {
			if after[index].Status().Terminal() {
				return true
			}
			return query.Column("harness_child_admission_closed")
		}, "harness_child_admission_closed"))
	statement, args, err := builder.Where(query.Or(matches...)).Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != int64(len(items)) {
		return harness.ErrRevisionConflict
	}
	return nil
}

func (s *HarnessCommitStore) insertJournalBatch(ctx context.Context, tx *sql.Tx, items []harnessBatchCommitItem) error {
	builder := query.NewInsertBuilder(s.store.Renderer(), harnessRunJournalTable).Columns(
		"run_namespace", "scope_key", "run_id", "sequence", "signal_kind", "decision_digest", "commit_digest", "commit_json", "occurred_at",
	)
	for _, item := range items {
		transition := item.request.Decision.Transition
		builder.Values(item.request.RunNamespace, item.request.ScopeKey, string(transition.After.RunID()), int64(transition.Sequence), string(transition.Signal), string(item.decisionDigest), string(item.commitDigest), item.commitJSON, transition.OccurredAt)
	}
	statement, args, err := builder.Build()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, statement, args...)
	return err
}

func harnessBatchCase(matches []query.Predicate, value func(int) any, fallback string) query.Expression {
	expression := query.CaseWhen(matches[0], value(0))
	for index := 1; index < len(matches); index++ {
		expression = expression.When(matches[index], value(index))
	}
	return expression.Else(query.Column(fallback))
}

func harnessCommitRunKey(namespace, scopeKey string, runID harness.RunID) string {
	return namespace + "\x00" + scopeKey + "\x00" + string(runID)
}

func (s *HarnessCommitStore) LoadCommittedState(ctx context.Context, runNamespace, scopeKey string, runID harness.RunID) (harness.CommittedState, bool, error) {
	if s == nil || s.store == nil || !stableHarnessKey(runNamespace) || !stableHarnessKey(scopeKey) || strings.TrimSpace(string(runID)) == "" {
		return harness.CommittedState{}, false, harness.ErrCommitInvalid
	}
	committed, found, err := s.loadCommittedState(ctx, s.store.Database(), runNamespace, scopeKey, runID)
	return committed.CommittedState, found, err
}

func (s *HarnessCommitStore) LoadPreparedEffects(ctx context.Context, runNamespace, scopeKey string, runID harness.RunID, effectIDs []harness.EffectID) (records []harnessports.PreparedEffectRecord, returnErr error) {
	if s == nil || s.store == nil || !stableHarnessKey(runNamespace) || !stableHarnessKey(scopeKey) || strings.TrimSpace(string(runID)) == "" || len(effectIDs) == 0 || len(effectIDs) > 128 {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	values := make([]any, len(effectIDs))
	indexes := make(map[harness.EffectID]int, len(effectIDs))
	for index, effectID := range effectIDs {
		if strings.TrimSpace(string(effectID)) == "" || len(effectID) > 255 || indexes[effectID] != 0 {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		indexes[effectID] = index + 1
		values[index] = string(effectID)
	}
	dependencies, err := s.loadPreparedEffectDependencies(ctx, runNamespace, scopeKey, runID, values, indexes)
	if err != nil {
		return nil, err
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectTable).
		Columns(
			"effect_id", "idempotency_key", "effect_kind", "handler_key", "handler_version",
			"effect_mutability", "conflict_key", "conflict_predecessor_effect_id", "dependency_count",
			"cache_identity_present", "cache_actor_key", "cache_tenant_key", "cache_parameters_digest", "cache_lineage_digest", "cache_source_revision", "cache_authorization_epoch",
			"price_present", "price_version", "price_digest", "price_currency", "price_input_micros_per_million", "price_output_micros_per_million", "price_cache_read_micros_per_million", "price_cache_write_micros_per_million", "price_basis_digest", "price_updated_at",
			"resource_pool", "resource_class", "execution_timeout_ms", "max_input_bytes", "max_authorization_bytes", "max_plan_bytes", "max_result_bytes",
			"cpu_time_limit_ms", "memory_limit_bytes", "filesystem_policy", "network_policy", "compensates_effect_id",
			"operation_present", "operation_scope", "operation_kind", "operation_run_attempt", "operation_step", "operation_attempt",
			"reservation_steps", "reservation_model_attempts", "reservation_tool_calls", "reservation_input_tokens", "reservation_output_tokens",
			"reservation_cost_micros", "reservation_cost_units", "reservation_duration_milliseconds", "reservation_delegated_cost_units",
			"input_json", "input_bytes", "descriptor_digest", "authorization_json", "authorization_contract", "authorization_version", "authorization_digest", "authorization_bytes", "plan_json", "plan_bytes",
		).
		Where(query.And(
			query.Equal("run_namespace", runNamespace), query.Equal("scope_key", scopeKey), query.Equal("run_id", string(runID)),
			query.In("effect_id", values...),
		)).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close prepared Effect rows: %w", closeErr))
		}
	}()
	records = make([]harnessports.PreparedEffectRecord, len(effectIDs))
	seen := make(map[harness.EffectID]bool, len(effectIDs))
	for rows.Next() {
		var effectID, idempotencyKey, effectKind, handlerKey, handlerVersion, descriptorDigest string
		var effectMutability string
		var conflictKey, conflictPredecessor sql.NullString
		var dependencyCount int64
		var cacheIdentityPresent bool
		var cacheActor, cacheTenant, cacheParameters, cacheLineage, cacheSourceRevision, cacheAuthorizationEpoch sql.NullString
		var pricePresent bool
		var priceVersion int64
		var priceDigest, priceCurrency, priceBasisDigest sql.NullString
		var priceInputRate, priceOutputRate, priceCacheReadRate, priceCacheWriteRate, priceUpdatedAt int64
		var resourcePool, resourceClass, filesystemPolicy, networkPolicy string
		var executionTimeout, maxInputBytes, maxAuthorizationBytes, maxPlanBytes, maxResultBytes int64
		var cpuTimeLimit, memoryLimit int64
		var compensates, operationScope, operationKind sql.NullString
		var operationPresent bool
		var operationRunAttempt, operationStep, operationAttempt int64
		var reservation harnessBudgetUsageProjection
		var inputJSON, authorizationJSON, planJSON []byte
		var inputBytes, authorizationVersion, authorizationBytes, planBytes int64
		var authorizationContract, authorizationDigest string
		if err = rows.Scan(
			&effectID, &idempotencyKey, &effectKind, &handlerKey, &handlerVersion,
			&effectMutability, &conflictKey, &conflictPredecessor, &dependencyCount,
			&cacheIdentityPresent, &cacheActor, &cacheTenant, &cacheParameters, &cacheLineage, &cacheSourceRevision, &cacheAuthorizationEpoch,
			&pricePresent, &priceVersion, &priceDigest, &priceCurrency, &priceInputRate, &priceOutputRate, &priceCacheReadRate, &priceCacheWriteRate, &priceBasisDigest, &priceUpdatedAt,
			&resourcePool, &resourceClass, &executionTimeout, &maxInputBytes, &maxAuthorizationBytes, &maxPlanBytes, &maxResultBytes,
			&cpuTimeLimit, &memoryLimit, &filesystemPolicy, &networkPolicy, &compensates,
			&operationPresent, &operationScope, &operationKind, &operationRunAttempt, &operationStep, &operationAttempt,
			&reservation.steps, &reservation.modelAttempts, &reservation.toolCalls, &reservation.inputTokens, &reservation.outputTokens,
			&reservation.costMicros, &reservation.costUnits, &reservation.duration, &reservation.delegatedCostUnits,
			&inputJSON, &inputBytes, &descriptorDigest, &authorizationJSON, &authorizationContract, &authorizationVersion, &authorizationDigest, &authorizationBytes, &planJSON, &planBytes,
		); err != nil {
			return nil, fmt.Errorf("scan prepared Effect: %w", err)
		}
		id := harness.EffectID(effectID)
		position, exists := indexes[id]
		if !exists || seen[id] {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		var input, authorization, plan harness.InputSnapshot
		if err = json.Unmarshal(inputJSON, &input); err != nil {
			return nil, fmt.Errorf("decode prepared Effect %q input: %w", id, err)
		}
		if err = json.Unmarshal(authorizationJSON, &authorization); err != nil {
			return nil, fmt.Errorf("decode prepared Effect %q authorization: %w", id, err)
		}
		if err = json.Unmarshal(planJSON, &plan); err != nil {
			return nil, fmt.Errorf("decode prepared Effect %q plan: %w", id, err)
		}
		if inputBytes != int64(len(input.Payload())) || authorizationBytes != int64(len(authorization.Payload())) || planBytes != int64(len(plan.Payload())) ||
			authorizationContract != authorization.Contract() || authorizationVersion != int64(authorization.Version()) || authorizationDigest != string(authorization.Digest()) {
			return nil, fmt.Errorf("%w: prepared Effect %q physical snapshot projection drift", harnessports.ErrPreparedEffectLoadInvalid, id)
		}
		boundary, boundaryErr := harness.NewEffectExecutionBoundary(harness.EffectExecutionBoundarySpec{
			ResourcePool: resourcePool, ResourceClass: resourceClass, TimeoutMilliseconds: executionTimeout,
			MaxInputBytes: int(maxInputBytes), MaxAuthorizationBytes: int(maxAuthorizationBytes), MaxPlanBytes: int(maxPlanBytes), MaxResultBytes: int(maxResultBytes),
			CPUTimeMilliseconds: cpuTimeLimit, MemoryBytes: memoryLimit,
			FilesystemPolicy: harness.EffectFilesystemPolicy(filesystemPolicy), NetworkPolicy: harness.EffectNetworkPolicy(networkPolicy),
		})
		if boundaryErr != nil {
			return nil, fmt.Errorf("decode prepared Effect %q execution boundary: %w", id, boundaryErr)
		}
		operation, operationErr := decodeHarnessEffectOperationProjection(operationPresent, operationScope, operationKind, operationRunAttempt, operationStep, operationAttempt)
		if operationErr != nil {
			return nil, fmt.Errorf("decode prepared Effect %q operation: %w", id, operationErr)
		}
		budgetReservation, reservationErr := harness.NewBudgetUsage(harness.BudgetUsageSpec{
			Steps: reservation.steps, ModelAttempts: reservation.modelAttempts, ToolCalls: reservation.toolCalls,
			InputTokens: reservation.inputTokens, OutputTokens: reservation.outputTokens, CostMicros: reservation.costMicros,
			CostUnits: reservation.costUnits, DurationMilliseconds: reservation.duration, DelegatedCostUnits: reservation.delegatedCostUnits,
		})
		if reservationErr != nil {
			return nil, fmt.Errorf("decode prepared Effect %q reservation: %w", id, reservationErr)
		}
		var schedule *harness.EffectSchedule
		if effectMutability != "unspecified" {
			dependencyValues := dependencies[id]
			if dependencyCount != int64(len(dependencyValues)) {
				return nil, fmt.Errorf("%w: prepared Effect %q dependency projection drift", harnessports.ErrPreparedEffectLoadInvalid, id)
			}
			value, scheduleErr := harness.NewEffectSchedule(harness.EffectScheduleSpec{
				Mutability: harness.EffectMutability(effectMutability), ConflictKey: conflictKey.String,
				ConflictPredecessor: harness.EffectID(conflictPredecessor.String), Dependencies: dependencyValues,
			})
			if scheduleErr != nil || conflictKey.Valid != (conflictKey.String != "") || conflictPredecessor.Valid != (conflictPredecessor.String != "") {
				return nil, fmt.Errorf("decode prepared Effect %q schedule: %w", id, errors.Join(harnessports.ErrPreparedEffectLoadInvalid, scheduleErr))
			}
			schedule = &value
		} else if dependencyCount != 0 || conflictKey.Valid || conflictPredecessor.Valid || len(dependencies[id]) != 0 {
			return nil, fmt.Errorf("%w: unscheduled Effect %q has scheduling projections", harnessports.ErrPreparedEffectLoadInvalid, id)
		}
		cacheIdentity, cacheErr := decodeHarnessEffectCacheIdentityProjection(cacheIdentityPresent, cacheActor, cacheTenant, cacheParameters, cacheLineage, cacheSourceRevision, cacheAuthorizationEpoch)
		if cacheErr != nil {
			return nil, fmt.Errorf("decode prepared Effect %q cache identity: %w", id, cacheErr)
		}
		price, priceErr := decodeHarnessEffectPriceProjection(pricePresent, priceVersion, priceDigest, priceCurrency, priceInputRate, priceOutputRate, priceCacheReadRate, priceCacheWriteRate, priceBasisDigest, priceUpdatedAt)
		if priceErr != nil {
			return nil, fmt.Errorf("decode prepared Effect %q price: %w", id, priceErr)
		}
		request := harness.EffectRequest{
			ID: id, IdempotencyKey: idempotencyKey, Kind: harness.EffectKind(effectKind), HandlerKey: handlerKey,
			HandlerVersion: handlerVersion, Compensates: harness.EffectID(compensates.String), Operation: operation, Schedule: schedule, CacheIdentity: cacheIdentity, Price: price, Reservation: budgetReservation, Input: input,
		}
		prepared, prepareErr := harness.NewPreparedEffectWithBoundary(request, harness.Digest(descriptorDigest), boundary, authorization, plan)
		if prepareErr != nil {
			return nil, fmt.Errorf("rebuild prepared Effect %q: %w", id, prepareErr)
		}
		index := position - 1
		if !prepared.Valid() || prepared.Request().ID != id {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		records[index] = harnessports.PreparedEffectRecord{Index: index, EffectID: id, Prepared: prepared.Clone()}
		seen[id] = true
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(seen) != len(effectIDs) {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	return records, nil
}

func decodeHarnessEffectCacheIdentityProjection(present bool, actor, tenant, parameters, lineage, sourceRevision, authorizationEpoch sql.NullString) (*harness.EffectCacheIdentity, error) {
	values := [...]sql.NullString{actor, tenant, parameters, lineage, sourceRevision, authorizationEpoch}
	if !present {
		for _, value := range values {
			if value.Valid {
				return nil, harness.ErrEffectCacheIdentityInvalid
			}
		}
		return nil, nil
	}
	for _, value := range values {
		if !value.Valid || strings.TrimSpace(value.String) == "" {
			return nil, harness.ErrEffectCacheIdentityInvalid
		}
	}
	value, err := harness.NewEffectCacheIdentity(harness.EffectCacheIdentitySpec{
		PrincipalScope: actor.String, IsolationScope: tenant.String, ParametersDigest: harness.Digest(parameters.String), LineageDigest: harness.Digest(lineage.String),
		SourceRevision: sourceRevision.String, AuthorizationEpoch: authorizationEpoch.String,
	})
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func decodeHarnessEffectPriceProjection(present bool, version int64, digest, currency sql.NullString, inputRate, outputRate, cacheReadRate, cacheWriteRate int64, basisDigest sql.NullString, updatedAt int64) (*harness.EffectPriceSnapshot, error) {
	if !present {
		if version != 0 || digest.Valid || currency.Valid || basisDigest.Valid || inputRate != 0 || outputRate != 0 || cacheReadRate != 0 || cacheWriteRate != 0 || updatedAt != 0 {
			return nil, harness.ErrEffectPriceInvalid
		}
		return nil, nil
	}
	if !digest.Valid || !currency.Valid || !basisDigest.Valid {
		return nil, harness.ErrEffectPriceInvalid
	}
	value, err := harness.NewEffectPriceSnapshot(harness.EffectPriceSpec{
		Currency: currency.String, InputMicrosPerMillion: inputRate, OutputMicrosPerMillion: outputRate,
		CacheReadMicrosPerMillion: cacheReadRate, CacheWriteMicrosPerMillion: cacheWriteRate,
		BasisDigest: harness.Digest(basisDigest.String), UpdatedAtUnixMilli: updatedAt,
	})
	if err != nil || version != int64(value.Version()) || value.Digest() != harness.Digest(digest.String) {
		return nil, errors.Join(harness.ErrEffectPriceInvalid, err)
	}
	return &value, nil
}

func (s *HarnessCommitStore) loadPreparedEffectDependencies(ctx context.Context, runNamespace, scopeKey string, runID harness.RunID, effectIDs []any, indexes map[harness.EffectID]int) (result map[harness.EffectID][]harness.EffectID, returnErr error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectDependencyTable).
		Columns("effect_id", "dependency_effect_id", "dependency_index").
		Where(query.And(
			query.Equal("run_namespace", runNamespace), query.Equal("scope_key", scopeKey), query.Equal("run_id", string(runID)),
			query.In("effect_id", effectIDs...),
		)).OrderBy(query.Ascending("effect_id"), query.Ascending("dependency_index")).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close prepared Effect dependency rows: %w", closeErr))
		}
	}()
	result = make(map[harness.EffectID][]harness.EffectID, len(effectIDs))
	for rows.Next() {
		var effectID, dependencyID string
		var dependencyIndex int64
		if err = rows.Scan(&effectID, &dependencyID, &dependencyIndex); err != nil {
			return nil, fmt.Errorf("scan prepared Effect dependency: %w", err)
		}
		id := harness.EffectID(effectID)
		if _, exists := indexes[id]; !exists || dependencyIndex != int64(len(result[id])) || strings.TrimSpace(dependencyID) == "" {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		result[id] = append(result[id], harness.EffectID(dependencyID))
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return result, nil
}

func decodeHarnessEffectOperationProjection(present bool, scope, kind sql.NullString, runAttempt, step, attempt int64) (*harness.EffectOperation, error) {
	if !present {
		if scope.Valid || kind.Valid || runAttempt != 0 || step != 0 || attempt != 0 {
			return nil, harness.ErrEffectOperationInvalid
		}
		return nil, nil
	}
	if !scope.Valid || !kind.Valid || runAttempt <= 0 || runAttempt > math.MaxUint32 || step < math.MinInt32 || step > math.MaxInt32 || attempt <= 0 || attempt > math.MaxUint32 {
		return nil, harness.ErrEffectOperationInvalid
	}
	value, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: scope.String, Kind: kind.String, RunAttempt: uint32(runAttempt), Step: int32(step), Attempt: uint32(attempt),
	})
	if err != nil {
		return nil, err
	}
	return &value, nil
}

func (s *HarnessCommitStore) loadCommittedState(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, runNamespace, scopeKey string, runID harness.RunID) (loadedHarnessCommittedState, bool, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns(
			"harness_release_digest", "harness_memory_read", "kernel_state_json", "kernel_revision", "kernel_commit_digest", "kernel_lease_owner", "kernel_fencing_token",
			"kernel_status", "kernel_step_state", "kernel_attempt_state", "kernel_wait_state", "kernel_attempt_number", "kernel_protocol_corrections",
			"kernel_retry_max_attempts", "kernel_retry_base_delay_ms", "kernel_retry_max_delay_ms", "kernel_retry_jitter_basis_points", "kernel_retry_max_elapsed_ms",
			"kernel_budget_max_steps", "kernel_budget_max_model_attempts", "kernel_budget_max_tool_calls", "kernel_budget_max_input_tokens", "kernel_budget_max_output_tokens",
			"kernel_budget_max_cost_micros", "kernel_budget_max_cost_units", "kernel_budget_max_duration_ms", "kernel_budget_max_delegated_cost_units",
			"kernel_budget_usage_steps", "kernel_budget_usage_model_attempts", "kernel_budget_usage_tool_calls", "kernel_budget_usage_input_tokens", "kernel_budget_usage_output_tokens",
			"kernel_budget_usage_cost_micros", "kernel_budget_usage_cost_units", "kernel_budget_usage_duration_ms", "kernel_budget_usage_delegated_cost_units",
			"kernel_budget_reserved_steps", "kernel_budget_reserved_model_attempts", "kernel_budget_reserved_tool_calls", "kernel_budget_reserved_input_tokens", "kernel_budget_reserved_output_tokens",
			"kernel_budget_reserved_cost_micros", "kernel_budget_reserved_cost_units", "kernel_budget_reserved_duration_ms", "kernel_budget_reserved_delegated_cost_units",
			"kernel_failure_class", "kernel_failure_code", "kernel_cancellation_kind", "kernel_cancellation_requested_at", "kernel_updated_at", "kernel_retry_at",
		).
		Where(query.And(query.Equal("run_kind", runNamespace), query.Equal("scope_key", scopeKey), query.Equal("run_id", string(runID)))).Limit(1).Build()
	if err != nil {
		return loadedHarnessCommittedState{}, false, err
	}
	var raw []byte
	var revision, fenceToken, attemptNumber, protocolCorrections, kernelUpdatedAt, nextAttemptAt int64
	var retryMaxAttempts, retryBaseDelay, retryMaxDelay, retryJitterBPS, retryMaxElapsed int64
	var budget harnessBudgetProjection
	var budgetUsage harnessBudgetUsageProjection
	var budgetReserved harnessBudgetUsageProjection
	var releaseDigest, digest, owner, status, step, attempt, wait string
	var failureClass, failureCode, cancellationKind sql.NullString
	var cancellationRequestedAt sql.NullInt64
	var memoryRead bool
	if err = db.QueryRowContext(ctx, statement, args...).Scan(
		&releaseDigest, &memoryRead, &raw, &revision, &digest, &owner, &fenceToken, &status, &step, &attempt, &wait, &attemptNumber, &protocolCorrections,
		&retryMaxAttempts, &retryBaseDelay, &retryMaxDelay, &retryJitterBPS, &retryMaxElapsed,
		&budget.maxSteps, &budget.maxModelAttempts, &budget.maxToolCalls, &budget.maxInputTokens, &budget.maxOutputTokens,
		&budget.maxCostMicros, &budget.maxCostUnits, &budget.maxDuration, &budget.maxDelegatedCostUnits,
		&budgetUsage.steps, &budgetUsage.modelAttempts, &budgetUsage.toolCalls, &budgetUsage.inputTokens, &budgetUsage.outputTokens,
		&budgetUsage.costMicros, &budgetUsage.costUnits, &budgetUsage.duration, &budgetUsage.delegatedCostUnits,
		&budgetReserved.steps, &budgetReserved.modelAttempts, &budgetReserved.toolCalls, &budgetReserved.inputTokens, &budgetReserved.outputTokens,
		&budgetReserved.costMicros, &budgetReserved.costUnits, &budgetReserved.duration, &budgetReserved.delegatedCostUnits,
		&failureClass, &failureCode, &cancellationKind, &cancellationRequestedAt, &kernelUpdatedAt, &nextAttemptAt,
	); err == sql.ErrNoRows {
		return loadedHarnessCommittedState{}, false, nil
	} else if err != nil {
		return loadedHarnessCommittedState{}, false, err
	}
	if revision < 0 || len(raw) == 0 {
		return loadedHarnessCommittedState{}, false, harness.ErrCommitInvalid
	}
	var state harness.State
	if err = json.Unmarshal(raw, &state); err != nil {
		return loadedHarnessCommittedState{}, false, fmt.Errorf("decode committed Kernel state for run %q: %w", runID, err)
	}
	if !sameHarnessStateProjection(state, status, step, attempt, wait, attemptNumber, protocolCorrections, retryMaxAttempts, retryBaseDelay, retryMaxDelay, retryJitterBPS, retryMaxElapsed, budget, budgetUsage, budgetReserved, failureClass, failureCode, cancellationKind, cancellationRequestedAt, kernelUpdatedAt, nextAttemptAt) {
		return loadedHarnessCommittedState{}, false, fmt.Errorf("%w: Kernel state projection drift for run %q", harness.ErrCommitInvalid, runID)
	}
	committed := loadedHarnessCommittedState{
		CommittedState: harness.CommittedState{RunNamespace: runNamespace, ScopeKey: scopeKey, Revision: uint64(revision), Fence: harness.LeaseFence{Owner: owner, Token: fenceToken}, Digest: harness.Digest(digest), MemoryRead: memoryRead, State: state},
		ReleaseDigest:  harness.Digest(releaseDigest),
	}
	if !committed.Valid() || state.RunID() != runID {
		return loadedHarnessCommittedState{}, false, harness.ErrCommitInvalid
	}
	return committed, true, nil
}

func sameHarnessState(left, right harness.State) bool {
	return left.Equal(right)
}

type harnessBudgetProjection struct {
	maxSteps, maxModelAttempts, maxToolCalls, maxInputTokens, maxOutputTokens int64
	maxCostMicros, maxCostUnits, maxDuration, maxDelegatedCostUnits           int64
}

type harnessBudgetUsageProjection struct {
	steps, modelAttempts, toolCalls, inputTokens, outputTokens int64
	costMicros, costUnits, duration, delegatedCostUnits        int64
}

func sameHarnessStateProjection(state harness.State, status, step, attempt, wait string, attemptNumber, protocolCorrections, retryMaxAttempts, retryBaseDelay, retryMaxDelay, retryJitterBPS, retryMaxElapsed int64, budget harnessBudgetProjection, usage, reserved harnessBudgetUsageProjection, failureClass, failureCode, cancellationKind sql.NullString, cancellationRequestedAt sql.NullInt64, updatedAt, nextAttemptAt int64) bool {
	if string(state.Status()) != status || string(state.Step()) != step || string(state.Attempt()) != attempt || string(state.Wait()) != wait || int64(state.AttemptNumber()) != attemptNumber || int64(state.ProtocolCorrections()) != protocolCorrections || state.UpdatedAtUnixMilli() != updatedAt || state.RetryAtUnixMilli() != nextAttemptAt {
		return false
	}
	retryPolicy := state.RetryPolicy()
	if int64(retryPolicy.MaxAttempts()) != retryMaxAttempts || retryPolicy.BaseDelayMillis() != retryBaseDelay || retryPolicy.MaxDelayMillis() != retryMaxDelay || int64(retryPolicy.JitterBasisPoints()) != retryJitterBPS || retryPolicy.MaxElapsedMillis() != retryMaxElapsed {
		return false
	}
	budgetPolicy := state.BudgetPolicy()
	if budgetPolicy.MaxSteps() != budget.maxSteps || budgetPolicy.MaxModelAttempts() != budget.maxModelAttempts || budgetPolicy.MaxToolCalls() != budget.maxToolCalls ||
		budgetPolicy.MaxInputTokens() != budget.maxInputTokens || budgetPolicy.MaxOutputTokens() != budget.maxOutputTokens || budgetPolicy.MaxCostMicros() != budget.maxCostMicros ||
		budgetPolicy.MaxCostUnits() != budget.maxCostUnits || budgetPolicy.MaxDurationMilliseconds() != budget.maxDuration || budgetPolicy.MaxDelegatedCostUnits() != budget.maxDelegatedCostUnits {
		return false
	}
	budgetUsage := state.BudgetUsage()
	if budgetUsage.Steps() != usage.steps || budgetUsage.ModelAttempts() != usage.modelAttempts || budgetUsage.ToolCalls() != usage.toolCalls ||
		budgetUsage.InputTokens() != usage.inputTokens || budgetUsage.OutputTokens() != usage.outputTokens || budgetUsage.CostMicros() != usage.costMicros ||
		budgetUsage.CostUnits() != usage.costUnits || budgetUsage.DurationMilliseconds() != usage.duration || budgetUsage.DelegatedCostUnits() != usage.delegatedCostUnits {
		return false
	}
	budgetReserved := state.BudgetReserved()
	if budgetReserved.Steps() != reserved.steps || budgetReserved.ModelAttempts() != reserved.modelAttempts || budgetReserved.ToolCalls() != reserved.toolCalls ||
		budgetReserved.InputTokens() != reserved.inputTokens || budgetReserved.OutputTokens() != reserved.outputTokens || budgetReserved.CostMicros() != reserved.costMicros ||
		budgetReserved.CostUnits() != reserved.costUnits || budgetReserved.DurationMilliseconds() != reserved.duration || budgetReserved.DelegatedCostUnits() != reserved.delegatedCostUnits {
		return false
	}
	failure := state.Failure()
	if failure == nil {
		if failureClass.Valid || failureCode.Valid {
			return false
		}
	} else if !failureClass.Valid || !failureCode.Valid || string(failure.Class()) != failureClass.String || failure.Code() != failureCode.String {
		return false
	}
	cancellation := state.Cancellation()
	if cancellation == nil {
		return !cancellationKind.Valid && !cancellationRequestedAt.Valid
	}
	return cancellationKind.Valid && cancellationRequestedAt.Valid && string(cancellation.Kind()) == cancellationKind.String && cancellation.RequestedAtUnixMilli() == cancellationRequestedAt.Int64
}

func (s *HarnessCommitStore) updateRunState(ctx context.Context, tx *sql.Tx, request harness.CommitRequest, digest harness.Digest, stateJSON []byte) error {
	after := request.Decision.Transition.After
	var failureClass, failureCode any
	if failure := after.Failure(); failure != nil {
		failureClass = string(failure.Class())
		failureCode = failure.Code()
	}
	var cancellationKind, cancellationRequestedAt any
	if cancellation := after.Cancellation(); cancellation != nil {
		cancellationKind, cancellationRequestedAt = string(cancellation.Kind()), cancellation.RequestedAtUnixMilli()
	}
	builder := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).
		Set("kernel_commit_digest", string(digest)).Set("kernel_revision", int64(after.Sequence())).Set("kernel_state_json", stateJSON).
		Set("kernel_status", string(after.Status())).Set("kernel_step_state", string(after.Step())).Set("kernel_attempt_state", string(after.Attempt())).Set("kernel_wait_state", string(after.Wait())).
		Set("kernel_attempt_number", int64(after.AttemptNumber())).Set("kernel_protocol_corrections", int64(after.ProtocolCorrections())).Set("kernel_failure_class", failureClass).Set("kernel_failure_code", failureCode).
		Set("kernel_cancellation_kind", cancellationKind).Set("kernel_cancellation_requested_at", cancellationRequestedAt).Set("kernel_updated_at", after.UpdatedAtUnixMilli()).
		Set("kernel_retry_at", after.RetryAtUnixMilli()).Set("ready_at", after.RetryAtUnixMilli())
	usage := after.BudgetUsage()
	builder.Set("kernel_budget_usage_steps", usage.Steps()).Set("kernel_budget_usage_model_attempts", usage.ModelAttempts()).Set("kernel_budget_usage_tool_calls", usage.ToolCalls()).
		Set("kernel_budget_usage_input_tokens", usage.InputTokens()).Set("kernel_budget_usage_output_tokens", usage.OutputTokens()).Set("kernel_budget_usage_cost_micros", usage.CostMicros()).
		Set("kernel_budget_usage_cost_units", usage.CostUnits()).Set("kernel_budget_usage_duration_ms", usage.DurationMilliseconds()).Set("kernel_budget_usage_delegated_cost_units", usage.DelegatedCostUnits())
	reserved := after.BudgetReserved()
	builder.Set("kernel_budget_reserved_steps", reserved.Steps()).Set("kernel_budget_reserved_model_attempts", reserved.ModelAttempts()).Set("kernel_budget_reserved_tool_calls", reserved.ToolCalls()).
		Set("kernel_budget_reserved_input_tokens", reserved.InputTokens()).Set("kernel_budget_reserved_output_tokens", reserved.OutputTokens()).Set("kernel_budget_reserved_cost_micros", reserved.CostMicros()).
		Set("kernel_budget_reserved_cost_units", reserved.CostUnits()).Set("kernel_budget_reserved_duration_ms", reserved.DurationMilliseconds()).Set("kernel_budget_reserved_delegated_cost_units", reserved.DelegatedCostUnits())
	if after.Status().Terminal() {
		builder.Set("harness_child_admission_closed", true)
	}
	statement, args, err := builder.Where(query.And(
		query.Equal("run_kind", request.RunNamespace), query.Equal("scope_key", request.ScopeKey), query.Equal("run_id", string(after.RunID())),
		query.Equal("kernel_revision", int64(request.ExpectedRevision)), query.Equal("kernel_lease_owner", request.Fence.Owner), query.Equal("kernel_fencing_token", request.Fence.Token),
	)).Build()
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows != 1 {
		return harness.ErrRevisionConflict
	}
	return nil
}

func (s *HarnessCommitStore) insertJournal(ctx context.Context, tx *sql.Tx, request harness.CommitRequest, decisionDigest, commitDigest harness.Digest, raw []byte) error {
	transition := request.Decision.Transition
	statement, args, err := query.NewInsertBuilder(s.store.Renderer(), harnessRunJournalTable).Columns(
		"run_namespace", "scope_key", "run_id", "sequence", "signal_kind", "decision_digest", "commit_digest", "commit_json", "occurred_at",
	).Values(request.RunNamespace, request.ScopeKey, string(transition.After.RunID()), int64(transition.Sequence), string(transition.Signal), string(decisionDigest), string(commitDigest), raw, transition.OccurredAt).Build()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, statement, args...)
	return err
}

type harnessProjectionBatch struct {
	handler   HarnessProjectionHandler
	mutations []harness.ProjectionMutation
}

func (s *HarnessCommitStore) compileProjectionBatches(mutations []harness.ProjectionMutation) ([]harnessProjectionBatch, error) {
	batches := make([]harnessProjectionBatch, 0)
	indexes := make(map[string]int, len(s.handlers))
	for _, mutation := range mutations {
		handler := s.handlers[mutation.HandlerKey]
		if handler == nil {
			return nil, fmt.Errorf("%w: projection handler %q is not registered", harness.ErrCommitInvalid, mutation.HandlerKey)
		}
		index, ok := indexes[mutation.HandlerKey]
		if !ok {
			index = len(batches)
			indexes[mutation.HandlerKey] = index
			batches = append(batches, harnessProjectionBatch{handler: handler})
		}
		batches[index].mutations = append(batches[index].mutations, mutation)
	}
	return batches, nil
}

type harnessSQLStatement struct {
	query string
	args  []any
}

type harnessEffectInsert struct {
	request           harness.EffectRequest
	boundary          harness.EffectExecutionBoundary
	state             harness.EffectState
	attemptNumber     uint32
	preparedAt        int64
	startedAt         int64
	inputJSON         []byte
	descriptor        harness.Digest
	inputBytes        int
	authorizationJSON []byte
	authorization     harness.InputSnapshot
	planJSON          []byte
	planBytes         int
	completion        harnessEffectCompletionColumns
}

type harnessEffectUpdate struct {
	effectID      harness.EffectID
	previousState harness.EffectState
	nextState     harness.EffectState
	startedAt     any
	uncertainAt   any
	settledAt     any
	completion    harnessEffectCompletionColumns
}

// harnessEffectCompletionColumns contains only the scalar/query projection of
// an Effect settlement plus its immutable value snapshots. Keeping this data
// out of one receipt JSON makes reconciliation and diagnostics queryable
// without decoding every row while the Kernel journal remains canonical.
type harnessEffectCompletionColumns struct {
	failureClass               any
	failureCode                any
	resultJSON                 any
	resultBytes                int64
	providerOperationID        any
	providerIdempotencyReceipt any
	externalVersion            any
	usageJSON                  any
	usagePresent               bool
	usageSteps                 int64
	usageModelAttempts         int64
	usageInputTokens           int64
	usageOutputTokens          int64
	usageCacheReadTokens       int64
	usageCacheWriteTokens      int64
	usageCacheCostPresent      bool
	usageUncachedInputCost     int64
	usageActualInputCost       int64
	usageCacheWriteCost        int64
	usageCacheNetSavings       int64
	usageCostMicros            int64
	usageToolCalls             int64
	usageCostUnits             int64
	usageDurationMilliseconds  int64
	usageDelegatedCostUnits    int64
}

// harnessEffectMutationBatch is a pure in-memory plan. It separates
// canonicalization from I/O so CommitDecision performs at most one INSERT and
// one UPDATE for every changed Effect collection, independent of batch size.
type harnessEffectMutationBatch struct {
	inserts []harnessEffectInsert
	updates []harnessEffectUpdate
}

func newHarnessEffectMutationBatch(request harness.CommitRequest) (harnessEffectMutationBatch, error) {
	previousEffects := request.Decision.Transition.Before.Effects()
	previousByID := make(map[harness.EffectID]harness.EffectSnapshot, len(previousEffects))
	for _, effect := range previousEffects {
		previousByID[effect.ID()] = effect
	}
	batch := harnessEffectMutationBatch{}
	preparedByID := make(map[harness.EffectID]harness.PreparedEffect, len(request.PreparedEffects))
	for _, prepared := range request.PreparedEffects {
		preparedByID[prepared.Request().ID] = prepared
	}
	for _, effect := range request.Decision.Transition.After.Effects() {
		previous, existed := previousByID[effect.ID()]
		if existed && previous.Equal(effect) {
			continue
		}
		completion, err := newHarnessEffectCompletionColumns(effect)
		if err != nil {
			return harnessEffectMutationBatch{}, err
		}
		if existed {
			startedAt, uncertainAt, settledAt := harnessEffectTransitionTimes(request.Decision.Transition, previous.State(), effect.State())
			batch.updates = append(batch.updates, harnessEffectUpdate{
				effectID: effect.ID(), previousState: previous.State(), nextState: effect.State(),
				startedAt: startedAt, uncertainAt: uncertainAt, settledAt: settledAt, completion: completion,
			})
			continue
		}
		effectRequest := effect.Request()
		if effect.AttemptNumber() != request.Decision.Transition.After.AttemptNumber() {
			return harnessEffectMutationBatch{}, fmt.Errorf("Effect %q Kernel attempt projection drift: %w", effect.ID(), harness.ErrCommitInvalid)
		}
		inputJSON, err := json.Marshal(effectRequest.Input)
		if err != nil {
			return harnessEffectMutationBatch{}, fmt.Errorf("encode Effect %q input: %w", effect.ID(), err)
		}
		prepared, found := preparedByID[effect.ID()]
		// CommitRequest.Validate already proved the PreparedEffect collection is
		// complete, unique, immutable, and matched to Decision.Effects. Repeating
		// Matches here would hash and clone every payload a second time.
		if !found {
			return harnessEffectMutationBatch{}, harness.ErrCommitInvalid
		}
		authorization := prepared.Authorization()
		authorizationJSON, err := json.Marshal(authorization)
		if err != nil {
			return harnessEffectMutationBatch{}, fmt.Errorf("encode Effect %q authorization: %w", effect.ID(), err)
		}
		plan := prepared.Plan()
		planJSON, err := json.Marshal(plan)
		if err != nil {
			return harnessEffectMutationBatch{}, fmt.Errorf("encode Effect %q plan: %w", effect.ID(), err)
		}
		startedAt := int64(0)
		if effect.State() == harness.EffectStateExecuting || effect.State() == harness.EffectStateCompensating {
			startedAt = request.Decision.Transition.OccurredAt
		}
		batch.inserts = append(batch.inserts, harnessEffectInsert{
			request: effectRequest, boundary: prepared.ExecutionBoundary(), state: effect.State(), attemptNumber: effect.AttemptNumber(),
			preparedAt: request.Decision.Transition.OccurredAt, startedAt: startedAt, inputJSON: inputJSON, descriptor: prepared.DescriptorDigest(),
			inputBytes: effectRequest.Input.SizeBytes(), authorizationJSON: authorizationJSON, authorization: authorization,
			planJSON: planJSON, planBytes: plan.SizeBytes(), completion: completion,
		})
	}
	return batch, nil
}

func harnessEffectTransitionTimes(transition harness.Transition, previous, next harness.EffectState) (startedAt, uncertainAt, settledAt any) {
	switch transition.Signal {
	case harness.SignalKindEffectStarted, harness.SignalKindEffectsStarted:
		startedAt = transition.OccurredAt
	case harness.SignalKindEffectSettled, harness.SignalKindEffectsSettled, harness.SignalKindEffectsSettledComplete:
		if next == harness.EffectStateUncertain && previous != harness.EffectStateUncertain {
			uncertainAt = transition.OccurredAt
		} else {
			settledAt = transition.OccurredAt
		}
	case harness.SignalKindCancel, harness.SignalKindFail:
		// Kernel may settle a prepared collection while terminating the Run.
		// updated_at still records the transition; settled_at makes the Effect
		// lifecycle queryable without decoding Kernel state.
		settledAt = transition.OccurredAt
	}
	return startedAt, uncertainAt, settledAt
}

func newHarnessEffectCompletionColumns(effect harness.EffectSnapshot) (harnessEffectCompletionColumns, error) {
	columns := harnessEffectCompletionColumns{}
	if failure := effect.Failure(); failure != nil {
		columns.failureClass = string(failure.Class())
		columns.failureCode = failure.Code()
	}
	receipt := effect.Receipt()
	if receipt == nil {
		return columns, nil
	}
	resultJSON, err := json.Marshal(receipt.Result())
	if err != nil {
		return harnessEffectCompletionColumns{}, fmt.Errorf("encode Effect %q result: %w", effect.ID(), err)
	}
	columns.resultJSON = resultJSON
	columns.resultBytes = int64(len(receipt.Result().Payload()))
	columns.providerOperationID = nullableHarnessText(receipt.ProviderOperationID())
	columns.providerIdempotencyReceipt = nullableHarnessText(receipt.IdempotencyReceipt())
	columns.externalVersion = nullableHarnessText(receipt.ExternalVersion())
	if usage := receipt.Usage(); usage != nil {
		usageJSON, encodeErr := json.Marshal(usage)
		if encodeErr != nil {
			return harnessEffectCompletionColumns{}, fmt.Errorf("encode Effect %q usage: %w", effect.ID(), encodeErr)
		}
		columns.usageJSON = usageJSON
		columns.usagePresent = true
		columns.usageSteps = usage.Steps()
		columns.usageModelAttempts = usage.ModelAttempts()
		columns.usageInputTokens = usage.InputTokens()
		columns.usageOutputTokens = usage.OutputTokens()
		columns.usageCacheReadTokens = usage.CacheReadTokens()
		columns.usageCacheWriteTokens = usage.CacheWriteTokens()
		if price := effect.Request().Price; price != nil {
			cacheCost, costErr := price.CacheCost(usage.InputTokens(), usage.CacheReadTokens(), usage.CacheWriteTokens())
			if costErr != nil {
				return harnessEffectCompletionColumns{}, fmt.Errorf("derive Effect %q cache cost: %w", effect.ID(), costErr)
			}
			columns.usageCacheCostPresent = true
			columns.usageUncachedInputCost = cacheCost.UncachedInputMicros
			columns.usageActualInputCost = cacheCost.ActualInputMicros
			columns.usageCacheWriteCost = cacheCost.CacheWriteMicros
			columns.usageCacheNetSavings = cacheCost.NetSavingsMicros
		}
		columns.usageCostMicros = usage.CostMicros()
		columns.usageToolCalls = usage.ToolCalls()
		columns.usageCostUnits = usage.CostUnits()
		columns.usageDurationMilliseconds = usage.DurationMilliseconds()
		columns.usageDelegatedCostUnits = usage.DelegatedCostUnits()
	}
	return columns, nil
}

func nullableHarnessText(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func harnessEffectInsertColumns() []string {
	return []string{
		"run_namespace", "scope_key", "run_id", "effect_id", "idempotency_key", "effect_kind", "handler_key", "handler_version",
		"effect_mutability", "conflict_key", "conflict_predecessor_effect_id", "dependency_count",
		"cache_identity_present", "cache_actor_key", "cache_tenant_key", "cache_parameters_digest", "cache_lineage_digest", "cache_source_revision", "cache_authorization_epoch",
		"price_present", "price_version", "price_digest", "price_currency", "price_input_micros_per_million", "price_output_micros_per_million", "price_cache_read_micros_per_million", "price_cache_write_micros_per_million", "price_basis_digest", "price_updated_at",
		"resource_pool", "resource_class", "execution_timeout_ms", "max_input_bytes", "max_authorization_bytes", "max_plan_bytes", "max_result_bytes",
		"cpu_time_limit_ms", "memory_limit_bytes", "filesystem_policy", "network_policy", "compensates_effect_id",
		"attempt_number", "operation_present", "operation_scope", "operation_kind", "operation_run_attempt", "operation_step", "operation_attempt",
		"reservation_steps", "reservation_model_attempts", "reservation_tool_calls", "reservation_input_tokens", "reservation_output_tokens",
		"reservation_cost_micros", "reservation_cost_units", "reservation_duration_milliseconds", "reservation_delegated_cost_units",
		"status", "input_json", "input_bytes", "descriptor_digest", "authorization_json", "authorization_contract", "authorization_version", "authorization_digest", "authorization_bytes", "plan_json", "plan_bytes",
		"failure_class", "failure_code", "result_json", "result_bytes",
		"provider_operation_id", "provider_idempotency_receipt", "external_version", "usage_json",
		"usage_present", "usage_steps", "usage_model_attempts", "usage_input_tokens", "usage_output_tokens", "usage_cache_read_tokens", "usage_cache_write_tokens",
		"usage_cache_cost_present", "usage_uncached_input_cost_micros", "usage_actual_input_cost_micros", "usage_cache_write_cost_micros", "usage_cache_net_savings_micros",
		"usage_cost_micros", "usage_tool_calls", "usage_cost_units", "usage_duration_milliseconds", "usage_delegated_cost_units", "revision", "updated_at",
		"prepared_at", "started_at", "uncertain_at", "settled_at",
	}
}

func harnessEffectInsertValues(request harness.CommitRequest, row harnessEffectInsert) []any {
	operationPresent, operationScope, operationKind, operationRunAttempt, operationStep, operationAttempt := harnessEffectOperationColumns(row.request.Operation)
	mutability, conflictKey, conflictPredecessor, dependencyCount := harnessEffectScheduleColumns(row.request.Schedule)
	cachePresent, cacheActor, cacheTenant, cacheParameters, cacheLineage, cacheSourceRevision, cacheAuthorizationEpoch := harnessEffectCacheIdentityColumns(row.request.CacheIdentity)
	pricePresent, priceVersion, priceDigest, priceCurrency, priceInputRate, priceOutputRate, priceCacheReadRate, priceCacheWriteRate, priceBasisDigest, priceUpdatedAt := harnessEffectPriceColumns(row.request.Price)
	reservation := row.request.Reservation
	return []any{
		request.RunNamespace, request.ScopeKey, string(request.Decision.Transition.After.RunID()), string(row.request.ID), row.request.IdempotencyKey,
		string(row.request.Kind), row.request.HandlerKey, row.request.HandlerVersion,
		mutability, conflictKey, conflictPredecessor, dependencyCount,
		cachePresent, cacheActor, cacheTenant, cacheParameters, cacheLineage, cacheSourceRevision, cacheAuthorizationEpoch,
		pricePresent, priceVersion, priceDigest, priceCurrency, priceInputRate, priceOutputRate, priceCacheReadRate, priceCacheWriteRate, priceBasisDigest, priceUpdatedAt,
		string(row.boundary.ResourcePool()), row.boundary.ResourceClass(), row.boundary.TimeoutMilliseconds(), row.boundary.MaxInputBytes(), row.boundary.MaxAuthorizationBytes(), row.boundary.MaxPlanBytes(), row.boundary.MaxResultBytes(),
		row.boundary.CPUTimeMilliseconds(), row.boundary.MemoryBytes(), string(row.boundary.FilesystemPolicy()), string(row.boundary.NetworkPolicy()), nullableHarnessText(string(row.request.Compensates)),
		int64(row.attemptNumber), operationPresent, operationScope, operationKind, operationRunAttempt, operationStep, operationAttempt,
		reservation.Steps(), reservation.ModelAttempts(), reservation.ToolCalls(), reservation.InputTokens(), reservation.OutputTokens(),
		reservation.CostMicros(), reservation.CostUnits(), reservation.DurationMilliseconds(), reservation.DelegatedCostUnits(),
		string(row.state), row.inputJSON, row.inputBytes, string(row.descriptor), row.authorizationJSON,
		row.authorization.Contract(), int64(row.authorization.Version()), string(row.authorization.Digest()), len(row.authorization.Payload()), row.planJSON, row.planBytes,
		row.completion.failureClass, row.completion.failureCode, row.completion.resultJSON, row.completion.resultBytes, row.completion.providerOperationID,
		row.completion.providerIdempotencyReceipt, row.completion.externalVersion, row.completion.usageJSON,
		row.completion.usagePresent, row.completion.usageSteps, row.completion.usageModelAttempts, row.completion.usageInputTokens, row.completion.usageOutputTokens,
		row.completion.usageCacheReadTokens, row.completion.usageCacheWriteTokens,
		row.completion.usageCacheCostPresent, row.completion.usageUncachedInputCost, row.completion.usageActualInputCost, row.completion.usageCacheWriteCost, row.completion.usageCacheNetSavings,
		row.completion.usageCostMicros, row.completion.usageToolCalls, row.completion.usageCostUnits, row.completion.usageDurationMilliseconds, row.completion.usageDelegatedCostUnits,
		int64(request.Decision.Transition.After.Sequence()), request.Decision.Transition.OccurredAt,
		row.preparedAt, row.startedAt, int64(0), int64(0),
	}
}

func (batch harnessEffectMutationBatch) statements(renderer modulehost.Dialect, request harness.CommitRequest) ([]harnessSQLStatement, error) {
	statements := make([]harnessSQLStatement, 0, 3)
	if len(batch.inserts) > 0 {
		builder := query.NewInsertBuilder(renderer, harnessRunEffectTable).Columns(harnessEffectInsertColumns()...)
		for _, row := range batch.inserts {
			builder.Values(harnessEffectInsertValues(request, row)...)
		}
		statement, args, err := builder.Build()
		if err != nil {
			return nil, err
		}
		statements = append(statements, harnessSQLStatement{query: statement, args: args})
		dependencyBuilder := query.NewInsertBuilder(renderer, harnessRunEffectDependencyTable).Columns(
			"run_namespace", "scope_key", "run_id", "effect_id", "dependency_effect_id", "dependency_index",
		)
		dependencyRows := 0
		for _, row := range batch.inserts {
			if row.request.Schedule == nil {
				continue
			}
			for index, dependencyID := range row.request.Schedule.Dependencies() {
				dependencyBuilder.Values(request.RunNamespace, request.ScopeKey, string(request.Decision.Transition.After.RunID()), string(row.request.ID), string(dependencyID), int64(index))
				dependencyRows++
			}
		}
		if dependencyRows > 0 {
			dependencyStatement, dependencyArgs, dependencyErr := dependencyBuilder.Build()
			if dependencyErr != nil {
				return nil, dependencyErr
			}
			statements = append(statements, harnessSQLStatement{query: dependencyStatement, args: dependencyArgs})
		}
	}
	if len(batch.updates) > 0 {
		matches := make([]query.Predicate, 0, len(batch.updates))
		first := batch.updates[0]
		firstMatch := harnessEffectUpdateMatch(first)
		matches = append(matches, firstMatch)
		status := query.CaseWhen(firstMatch, string(first.nextState))
		failureClass := query.CaseWhen(firstMatch, first.completion.failureClass)
		failureCode := query.CaseWhen(firstMatch, first.completion.failureCode)
		result := query.CaseWhen(firstMatch, first.completion.resultJSON)
		resultBytes := query.CaseWhen(firstMatch, first.completion.resultBytes)
		providerOperation := query.CaseWhen(firstMatch, first.completion.providerOperationID)
		providerReceipt := query.CaseWhen(firstMatch, first.completion.providerIdempotencyReceipt)
		externalVersion := query.CaseWhen(firstMatch, first.completion.externalVersion)
		usage := query.CaseWhen(firstMatch, first.completion.usageJSON)
		usagePresent := query.CaseWhen(firstMatch, first.completion.usagePresent)
		usageSteps := query.CaseWhen(firstMatch, first.completion.usageSteps)
		usageModelAttempts := query.CaseWhen(firstMatch, first.completion.usageModelAttempts)
		usageInputTokens := query.CaseWhen(firstMatch, first.completion.usageInputTokens)
		usageOutputTokens := query.CaseWhen(firstMatch, first.completion.usageOutputTokens)
		usageCacheReadTokens := query.CaseWhen(firstMatch, first.completion.usageCacheReadTokens)
		usageCacheWriteTokens := query.CaseWhen(firstMatch, first.completion.usageCacheWriteTokens)
		usageCacheCostPresent := query.CaseWhen(firstMatch, first.completion.usageCacheCostPresent)
		usageUncachedInputCost := query.CaseWhen(firstMatch, first.completion.usageUncachedInputCost)
		usageActualInputCost := query.CaseWhen(firstMatch, first.completion.usageActualInputCost)
		usageCacheWriteCost := query.CaseWhen(firstMatch, first.completion.usageCacheWriteCost)
		usageCacheNetSavings := query.CaseWhen(firstMatch, first.completion.usageCacheNetSavings)
		usageCostMicros := query.CaseWhen(firstMatch, first.completion.usageCostMicros)
		usageToolCalls := query.CaseWhen(firstMatch, first.completion.usageToolCalls)
		usageCostUnits := query.CaseWhen(firstMatch, first.completion.usageCostUnits)
		usageDurationMilliseconds := query.CaseWhen(firstMatch, first.completion.usageDurationMilliseconds)
		usageDelegatedCostUnits := query.CaseWhen(firstMatch, first.completion.usageDelegatedCostUnits)
		startedAt := query.CaseWhen(firstMatch, harnessEffectTimestampValue(first.startedAt, "started_at"))
		uncertainAt := query.CaseWhen(firstMatch, harnessEffectTimestampValue(first.uncertainAt, "uncertain_at"))
		settledAt := query.CaseWhen(firstMatch, harnessEffectTimestampValue(first.settledAt, "settled_at"))
		for _, row := range batch.updates[1:] {
			match := harnessEffectUpdateMatch(row)
			matches = append(matches, match)
			status.When(match, string(row.nextState))
			failureClass.When(match, row.completion.failureClass)
			failureCode.When(match, row.completion.failureCode)
			result.When(match, row.completion.resultJSON)
			resultBytes.When(match, row.completion.resultBytes)
			providerOperation.When(match, row.completion.providerOperationID)
			providerReceipt.When(match, row.completion.providerIdempotencyReceipt)
			externalVersion.When(match, row.completion.externalVersion)
			usage.When(match, row.completion.usageJSON)
			usagePresent.When(match, row.completion.usagePresent)
			usageSteps.When(match, row.completion.usageSteps)
			usageModelAttempts.When(match, row.completion.usageModelAttempts)
			usageInputTokens.When(match, row.completion.usageInputTokens)
			usageOutputTokens.When(match, row.completion.usageOutputTokens)
			usageCacheReadTokens.When(match, row.completion.usageCacheReadTokens)
			usageCacheWriteTokens.When(match, row.completion.usageCacheWriteTokens)
			usageCacheCostPresent.When(match, row.completion.usageCacheCostPresent)
			usageUncachedInputCost.When(match, row.completion.usageUncachedInputCost)
			usageActualInputCost.When(match, row.completion.usageActualInputCost)
			usageCacheWriteCost.When(match, row.completion.usageCacheWriteCost)
			usageCacheNetSavings.When(match, row.completion.usageCacheNetSavings)
			usageCostMicros.When(match, row.completion.usageCostMicros)
			usageToolCalls.When(match, row.completion.usageToolCalls)
			usageCostUnits.When(match, row.completion.usageCostUnits)
			usageDurationMilliseconds.When(match, row.completion.usageDurationMilliseconds)
			usageDelegatedCostUnits.When(match, row.completion.usageDelegatedCostUnits)
			startedAt.When(match, harnessEffectTimestampValue(row.startedAt, "started_at"))
			uncertainAt.When(match, harnessEffectTimestampValue(row.uncertainAt, "uncertain_at"))
			settledAt.When(match, harnessEffectTimestampValue(row.settledAt, "settled_at"))
		}
		statement, args, err := query.NewUpdateBuilder(renderer, harnessRunEffectTable).
			SetExpression("status", status.Else(query.Column("status"))).
			SetExpression("failure_class", failureClass.Else(query.Column("failure_class"))).
			SetExpression("failure_code", failureCode.Else(query.Column("failure_code"))).
			SetExpression("result_json", result.Else(query.Column("result_json"))).
			SetExpression("result_bytes", resultBytes.Else(query.Column("result_bytes"))).
			SetExpression("provider_operation_id", providerOperation.Else(query.Column("provider_operation_id"))).
			SetExpression("provider_idempotency_receipt", providerReceipt.Else(query.Column("provider_idempotency_receipt"))).
			SetExpression("external_version", externalVersion.Else(query.Column("external_version"))).
			SetExpression("usage_json", usage.Else(query.Column("usage_json"))).
			SetExpression("usage_present", usagePresent.Else(query.Column("usage_present"))).
			SetExpression("usage_steps", usageSteps.Else(query.Column("usage_steps"))).
			SetExpression("usage_model_attempts", usageModelAttempts.Else(query.Column("usage_model_attempts"))).
			SetExpression("usage_input_tokens", usageInputTokens.Else(query.Column("usage_input_tokens"))).
			SetExpression("usage_output_tokens", usageOutputTokens.Else(query.Column("usage_output_tokens"))).
			SetExpression("usage_cache_read_tokens", usageCacheReadTokens.Else(query.Column("usage_cache_read_tokens"))).
			SetExpression("usage_cache_write_tokens", usageCacheWriteTokens.Else(query.Column("usage_cache_write_tokens"))).
			SetExpression("usage_cache_cost_present", usageCacheCostPresent.Else(query.Column("usage_cache_cost_present"))).
			SetExpression("usage_uncached_input_cost_micros", usageUncachedInputCost.Else(query.Column("usage_uncached_input_cost_micros"))).
			SetExpression("usage_actual_input_cost_micros", usageActualInputCost.Else(query.Column("usage_actual_input_cost_micros"))).
			SetExpression("usage_cache_write_cost_micros", usageCacheWriteCost.Else(query.Column("usage_cache_write_cost_micros"))).
			SetExpression("usage_cache_net_savings_micros", usageCacheNetSavings.Else(query.Column("usage_cache_net_savings_micros"))).
			SetExpression("usage_cost_micros", usageCostMicros.Else(query.Column("usage_cost_micros"))).
			SetExpression("usage_tool_calls", usageToolCalls.Else(query.Column("usage_tool_calls"))).
			SetExpression("usage_cost_units", usageCostUnits.Else(query.Column("usage_cost_units"))).
			SetExpression("usage_duration_milliseconds", usageDurationMilliseconds.Else(query.Column("usage_duration_milliseconds"))).
			SetExpression("usage_delegated_cost_units", usageDelegatedCostUnits.Else(query.Column("usage_delegated_cost_units"))).
			SetExpression("started_at", startedAt.Else(query.Column("started_at"))).
			SetExpression("uncertain_at", uncertainAt.Else(query.Column("uncertain_at"))).
			SetExpression("settled_at", settledAt.Else(query.Column("settled_at"))).
			Set("revision", int64(request.Decision.Transition.After.Sequence())).
			Set("updated_at", request.Decision.Transition.OccurredAt).
			Where(query.And(
				query.Equal("run_namespace", request.RunNamespace),
				query.Equal("scope_key", request.ScopeKey),
				query.Equal("run_id", string(request.Decision.Transition.After.RunID())),
				query.Or(matches...),
			)).Build()
		if err != nil {
			return nil, err
		}
		statements = append(statements, harnessSQLStatement{query: statement, args: args})
	}
	return statements, nil
}

func harnessEffectScheduleColumns(schedule *harness.EffectSchedule) (mutability string, conflictKey, conflictPredecessor any, dependencyCount int64) {
	if schedule == nil {
		return "unspecified", nil, nil, 0
	}
	return string(schedule.Mutability()), nullableHarnessText(schedule.ConflictKey()), nullableHarnessText(string(schedule.ConflictPredecessor())), int64(len(schedule.Dependencies()))
}

func harnessEffectCacheIdentityColumns(identity *harness.EffectCacheIdentity) (bool, any, any, any, any, any, any) {
	if identity == nil {
		return false, nil, nil, nil, nil, nil, nil
	}
	return true, identity.PrincipalScope(), identity.IsolationScope(), string(identity.ParametersDigest()), string(identity.LineageDigest()), identity.SourceRevision(), identity.AuthorizationEpoch()
}

func harnessEffectPriceColumns(price *harness.EffectPriceSnapshot) (bool, int64, any, any, int64, int64, int64, int64, any, int64) {
	if price == nil {
		return false, 0, nil, nil, 0, 0, 0, 0, nil, 0
	}
	return true, int64(price.Version()), string(price.Digest()), price.Currency(), price.InputMicrosPerMillion(), price.OutputMicrosPerMillion(), price.CacheReadMicrosPerMillion(), price.CacheWriteMicrosPerMillion(), string(price.BasisDigest()), price.UpdatedAtUnixMilli()
}

func harnessEffectOperationColumns(operation *harness.EffectOperation) (bool, any, any, int64, int64, int64) {
	if operation == nil {
		return false, nil, nil, 0, 0, 0
	}
	return true, operation.Scope(), operation.Kind(), int64(operation.RunAttempt()), int64(operation.Step()), int64(operation.Attempt())
}

func harnessEffectTimestampValue(value any, column string) any {
	if value == nil {
		return query.Column(column)
	}
	return value
}

func harnessEffectUpdateMatch(row harnessEffectUpdate) query.Predicate {
	return query.And(query.Equal("effect_id", string(row.effectID)), query.Equal("status", string(row.previousState)))
}

func (s *HarnessCommitStore) commitEffects(ctx context.Context, tx *sql.Tx, request harness.CommitRequest) error {
	batch, err := newHarnessEffectMutationBatch(request)
	if err != nil {
		return err
	}
	statements, err := batch.statements(s.store.Renderer(), request)
	if err != nil {
		return err
	}
	for index, statement := range statements {
		result, execErr := tx.ExecContext(ctx, statement.query, statement.args...)
		if execErr != nil {
			return execErr
		}
		if index == len(statements)-1 && len(batch.updates) > 0 {
			rows, rowsErr := result.RowsAffected()
			if rowsErr != nil {
				return rowsErr
			}
			if rows != int64(len(batch.updates)) {
				return harness.ErrRevisionConflict
			}
		}
	}
	return nil
}

func newHarnessOutboxStatement(renderer modulehost.Dialect, request harness.CommitRequest) (harnessSQLStatement, bool, error) {
	if len(request.Outbox) == 0 {
		return harnessSQLStatement{}, false, nil
	}
	builder := query.NewInsertBuilder(renderer, harnessRunOutboxTable).Columns(
		"run_namespace", "scope_key", "run_id", "message_id", "topic", "payload_json", "created_revision", "created_at",
	)
	for _, message := range request.Outbox {
		payload, err := json.Marshal(message.Payload)
		if err != nil {
			return harnessSQLStatement{}, false, err
		}
		builder.Values(request.RunNamespace, request.ScopeKey, string(request.Decision.Transition.After.RunID()), message.ID, message.Topic, payload, int64(request.Decision.Transition.After.Sequence()), request.Decision.Transition.OccurredAt)
	}
	statement, args, err := builder.Build()
	if err != nil {
		return harnessSQLStatement{}, false, err
	}
	return harnessSQLStatement{query: statement, args: args}, true, nil
}

func (s *HarnessCommitStore) insertOutbox(ctx context.Context, tx *sql.Tx, request harness.CommitRequest) error {
	statement, exists, err := newHarnessOutboxStatement(s.store.Renderer(), request)
	if err != nil || !exists {
		return err
	}
	_, err = tx.ExecContext(ctx, statement.query, statement.args...)
	return err
}

func stableHarnessKey(value string) bool {
	return value != "" && strings.TrimSpace(value) == value && len(value) <= 255
}

var _ harnessports.CommitDecisionStore = (*HarnessCommitStore)(nil)
var _ harnessports.CommitDecisionBatchStore = (*HarnessCommitStore)(nil)
