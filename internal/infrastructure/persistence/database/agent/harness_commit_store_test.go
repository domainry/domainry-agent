package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-orm/query"
)

type harnessProjectionTestHandler struct {
	renderer modulehost.Dialect
	fail     bool
	calls    *int
}

var errInjectedHarnessProjection = errors.New("injected projection failure")

type leaseClearingProjectionTestHandler struct {
	renderer modulehost.Dialect
	scope    string
	runID    harness.RunID
}

func (leaseClearingProjectionTestHandler) HandlerKey() string { return "clear_product_lease" }

func (handler leaseClearingProjectionTestHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.renderer == nil || len(mutations) != 1 {
		return errors.New("invalid lease-clearing projection batch")
	}
	statement, args, err := query.NewUpdateBuilder(handler.renderer, agentRunTable).
		Set("lease_owner", "").Set("fencing_token", int64(0)).
		Where(query.And(query.Equal("run_kind", agentRunKindConversation), query.Equal("scope_key", handler.scope), query.Equal("run_id", string(handler.runID)))).Build()
	if err != nil {
		return err
	}
	_, err = executor.ExecContext(ctx, statement, args...)
	return err
}

func (handler harnessProjectionTestHandler) HandlerKey() string { return "test_projection" }

func (handler harnessProjectionTestHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.calls != nil {
		(*handler.calls)++
	}
	if handler.renderer == nil || len(mutations) == 0 {
		return errors.New("invalid projection test batch")
	}
	builder := query.NewInsertBuilder(handler.renderer, "_harness_projection_test").Columns("idempotency_key", "payload_digest")
	for _, mutation := range mutations {
		builder.Values(mutation.IdempotencyKey, string(mutation.Payload.Digest()))
	}
	statement, args, err := builder.Build()
	if err != nil {
		return err
	}
	if _, err = executor.ExecContext(ctx, statement, args...); err != nil {
		return err
	}
	if handler.fail {
		return errInjectedHarnessProjection
	}
	return nil
}

func harnessCommitTestInput(t testing.TB, contract string, value any) harness.InputSnapshot {
	t.Helper()
	snapshot, err := harness.FreezeInputSnapshot(contract, 1, value)
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func harnessCommitTestRequest(scope string, fence harness.LeaseFence, decision harness.Decision) harness.CommitRequest {
	request := harness.CommitRequest{RunNamespace: agentRunKindConversation, ScopeKey: scope, ExpectedRevision: decision.Transition.Before.Sequence(), Fence: fence, Decision: decision}
	if decision.Transition.Signal == harness.SignalKindDispatch || decision.Transition.Signal == harness.SignalKindDispatchStarted {
		request.PreparedEffects = make([]harness.PreparedEffect, len(decision.Effects))
		for index, effect := range decision.Effects {
			prepared, err := harness.NewPreparedEffect(effect, harness.NewDigest([]byte(effect.HandlerKey+"@"+effect.HandlerVersion)), effect.Input, effect.Input)
			if err != nil {
				panic(err)
			}
			request.PreparedEffects[index] = prepared
		}
	}
	return request
}

func seedHarnessCommitRun(t testing.TB, store *Store, scope string, runID harness.RunID, fence harness.LeaseFence) {
	t.Helper()
	state, err := harness.NewState(runID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	statement, args, err := query.NewInsertBuilder(store.Renderer(), agentRunTable).Columns(
		"run_kind", "scope_key", "tenant_id", "run_id", "idempotency_key", "status", "lease_owner", "fencing_token", "harness_envelope_json", "harness_release_digest", "kernel_revision", "kernel_state_json", "kernel_commit_digest", "kernel_lease_owner", "kernel_fencing_token", "payload_json", "created_at", "updated_at",
	).Values(
		agentRunKindConversation, scope, scope, string(runID), string(runID), "running", fence.Owner, fence.Token, []byte(`{}`), string(harness.DevelopmentReleaseDigest()), int64(0), raw, string(harness.NewDigest(raw)), fence.Owner, fence.Token, []byte(`{}`), int64(1), int64(1),
	).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Database().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
}

func harnessTestCancellation(t *testing.T, kind harness.CancellationKind, requestedAt int64) harness.CancellationCause {
	t.Helper()
	cause, err := harness.NewCancellationCause(kind, requestedAt)
	if err != nil {
		t.Fatal(err)
	}
	return cause
}

func assertHarnessAdmissionState(t *testing.T, store *Store, runNamespace, scope string, runID harness.RunID, retryPolicies ...harness.RetryPolicy) {
	t.Helper()
	var revision int64
	var raw []byte
	var digest, status, step, attempt, wait string
	var attemptNumber, protocolCorrections, updatedAt, nextAttemptAt int64
	var retryMaxAttempts, retryBaseDelay, retryMaxDelay, retryJitterBPS, retryMaxElapsed int64
	var budget harnessBudgetProjection
	var budgetUsage harnessBudgetUsageProjection
	var budgetReserved harnessBudgetUsageProjection
	var failureClass, failureCode, cancellationKind sql.NullString
	var cancellationRequestedAt sql.NullInt64
	statement, args, err := query.NewSelectBuilder(store.Renderer(), agentRunTable).
		Columns(
			"kernel_revision", "kernel_state_json", "kernel_commit_digest", "kernel_status", "kernel_step_state", "kernel_attempt_state",
			"kernel_wait_state", "kernel_attempt_number", "kernel_protocol_corrections",
			"kernel_retry_max_attempts", "kernel_retry_base_delay_ms", "kernel_retry_max_delay_ms", "kernel_retry_jitter_basis_points", "kernel_retry_max_elapsed_ms",
			"kernel_budget_max_steps", "kernel_budget_max_model_attempts", "kernel_budget_max_tool_calls", "kernel_budget_max_input_tokens", "kernel_budget_max_output_tokens",
			"kernel_budget_max_cost_micros", "kernel_budget_max_cost_units", "kernel_budget_max_duration_ms", "kernel_budget_max_delegated_cost_units",
			"kernel_budget_usage_steps", "kernel_budget_usage_model_attempts", "kernel_budget_usage_tool_calls", "kernel_budget_usage_input_tokens", "kernel_budget_usage_output_tokens",
			"kernel_budget_usage_cost_micros", "kernel_budget_usage_cost_units", "kernel_budget_usage_duration_ms", "kernel_budget_usage_delegated_cost_units",
			"kernel_budget_reserved_steps", "kernel_budget_reserved_model_attempts", "kernel_budget_reserved_tool_calls", "kernel_budget_reserved_input_tokens", "kernel_budget_reserved_output_tokens",
			"kernel_budget_reserved_cost_micros", "kernel_budget_reserved_cost_units", "kernel_budget_reserved_duration_ms", "kernel_budget_reserved_delegated_cost_units",
			"kernel_failure_class", "kernel_failure_code", "kernel_cancellation_kind", "kernel_cancellation_requested_at", "kernel_updated_at", "kernel_retry_at",
		).
		Where(query.And(query.Equal("run_kind", runNamespace), query.Equal("scope_key", scope), query.Equal("run_id", string(runID)))).Limit(1).Build()
	if err != nil {
		t.Fatal(err)
	}
	if err = store.Database().QueryRowContext(t.Context(), statement, args...).Scan(
		&revision, &raw, &digest, &status, &step, &attempt, &wait, &attemptNumber, &protocolCorrections,
		&retryMaxAttempts, &retryBaseDelay, &retryMaxDelay, &retryJitterBPS, &retryMaxElapsed,
		&budget.maxSteps, &budget.maxModelAttempts, &budget.maxToolCalls, &budget.maxInputTokens, &budget.maxOutputTokens,
		&budget.maxCostMicros, &budget.maxCostUnits, &budget.maxDuration, &budget.maxDelegatedCostUnits,
		&budgetUsage.steps, &budgetUsage.modelAttempts, &budgetUsage.toolCalls, &budgetUsage.inputTokens, &budgetUsage.outputTokens,
		&budgetUsage.costMicros, &budgetUsage.costUnits, &budgetUsage.duration, &budgetUsage.delegatedCostUnits,
		&budgetReserved.steps, &budgetReserved.modelAttempts, &budgetReserved.toolCalls, &budgetReserved.inputTokens, &budgetReserved.outputTokens,
		&budgetReserved.costMicros, &budgetReserved.costUnits, &budgetReserved.duration, &budgetReserved.delegatedCostUnits,
		&failureClass, &failureCode, &cancellationKind, &cancellationRequestedAt, &updatedAt, &nextAttemptAt,
	); err != nil {
		t.Fatal(err)
	}
	var state harness.State
	if err = json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	retryPolicy := harness.NoRetryPolicy()
	if len(retryPolicies) > 0 {
		retryPolicy = retryPolicies[0]
	}
	budgetPolicy, err := harness.NewBudgetPolicy(harness.BudgetPolicySpec{
		MaxSteps: budget.maxSteps, MaxModelAttempts: budget.maxModelAttempts, MaxToolCalls: budget.maxToolCalls,
		MaxInputTokens: budget.maxInputTokens, MaxOutputTokens: budget.maxOutputTokens, MaxCostMicros: budget.maxCostMicros,
		MaxCostUnits: budget.maxCostUnits, MaxDurationMilliseconds: budget.maxDuration, MaxDelegatedCostUnits: budget.maxDelegatedCostUnits,
	})
	if err != nil {
		t.Fatal(err)
	}
	expected, err := harness.NewStateWithPolicies(runID, retryPolicy, budgetPolicy)
	if err != nil {
		t.Fatal(err)
	}
	if revision != 0 || !state.Equal(expected) || digest != string(harness.NewDigest(raw)) || !sameHarnessStateProjection(state, status, step, attempt, wait, attemptNumber, protocolCorrections, retryMaxAttempts, retryBaseDelay, retryMaxDelay, retryJitterBPS, retryMaxElapsed, budget, budgetUsage, budgetReserved, failureClass, failureCode, cancellationKind, cancellationRequestedAt, updatedAt, nextAttemptAt) {
		t.Fatalf("Harness admission state revision=%d state=%+v digest=%q", revision, state, digest)
	}
}

func TestHarnessCommitStoreCommitsDecisionProjectionJournalAndOutboxAtomically(t *testing.T) {
	store, database := openAgentStore(t)
	if _, err := database.ExecContext(t.Context(), `CREATE TABLE _harness_projection_test (id INTEGER PRIMARY KEY AUTOINCREMENT,idempotency_key TEXT NOT NULL UNIQUE,payload_digest TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	commits, err := NewHarnessCommitStore(store, harnessProjectionTestHandler{renderer: store.Renderer()})
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	state, _ := harness.NewState("run-atomic")
	fence := harness.LeaseFence{Owner: "worker-1", Token: 1}
	seedHarnessCommitRun(t, store, "scope-atomic", state.RunID(), fence)
	decision, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	payload := harnessCommitTestInput(t, "test.commit", map[string]any{"run": "run-atomic"})
	request := harnessCommitTestRequest("scope-atomic", fence, decision)
	request.Events = []harness.DomainEvent{{Kind: "run.started", Payload: payload}}
	request.Projections = []harness.ProjectionMutation{{HandlerKey: "test_projection", IdempotencyKey: "projection-1", Payload: payload}}
	request.Outbox = []harness.OutboxMessage{{ID: "outbox-1", Topic: "run.changed", Payload: payload}}
	receipt, err := commits.CommitDecision(t.Context(), request)
	if err != nil || receipt.Duplicate || receipt.Revision != 1 || !receipt.Valid() {
		t.Fatalf("commit receipt=%+v err=%v", receipt, err)
	}
	committed, found, err := commits.LoadCommittedState(t.Context(), agentRunKindConversation, "scope-atomic", "run-atomic")
	if err != nil || !found || committed.State.Status() != harness.RunStateRunning || committed.Digest != receipt.Digest {
		t.Fatalf("committed=%+v found=%v err=%v", committed, found, err)
	}
	for table, want := range map[string]int{
		harnessRunJournalTable: 1, harnessRunOutboxTable: 1, "_harness_projection_test": 1,
	} {
		var count int
		if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&count); err != nil || count != want {
			t.Fatalf("table %s count=%d want=%d err=%v", table, count, want, err)
		}
	}
	replayed, err := commits.CommitDecision(t.Context(), request)
	if err != nil || !replayed.Duplicate || replayed.Digest != receipt.Digest {
		t.Fatalf("exact replay receipt=%+v err=%v", replayed, err)
	}
	var journalCount int
	if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+harnessRunJournalTable).Scan(&journalCount); err != nil || journalCount != 1 {
		t.Fatalf("exact replay duplicated journal rows: count=%d err=%v", journalCount, err)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentRunTable+" SET kernel_status=? WHERE run_kind=? AND scope_key=? AND run_id=?", harness.RunStateFailed, agentRunKindConversation, "scope-atomic", "run-atomic"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = commits.LoadCommittedState(t.Context(), agentRunKindConversation, "scope-atomic", "run-atomic"); !errors.Is(err, harness.ErrCommitInvalid) {
		t.Fatalf("Kernel projection drift was not rejected: %v", err)
	}
}

func TestHarnessCommitStoreRejectsFrozenRetryPolicyProjectionDrift(t *testing.T) {
	store, database := openAgentStore(t)
	policy, err := harness.NewRetryPolicy(harness.RetryPolicySpec{MaxAttempts: 3, BaseDelayMillis: 100, MaxDelayMillis: 1_000, JitterBasisPoints: 1_000, MaxElapsedMillis: 10_000})
	if err != nil {
		t.Fatal(err)
	}
	state, err := harness.NewStateWithRetryPolicy("run-retry-drift", policy)
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "worker-retry-drift", Token: 1}
	seedHarnessCommitRun(t, store, "scope-retry-drift", state.RunID(), fence)
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentRunTable+" SET kernel_state_json=?, kernel_commit_digest=?, kernel_retry_max_attempts=?, kernel_retry_base_delay_ms=?, kernel_retry_max_delay_ms=?, kernel_retry_jitter_basis_points=?, kernel_retry_max_elapsed_ms=? WHERE run_kind=? AND scope_key=? AND run_id=?",
		raw, string(harness.NewDigest(raw)), policy.MaxAttempts(), policy.BaseDelayMillis(), policy.MaxDelayMillis(), policy.JitterBasisPoints(), policy.MaxElapsedMillis(), agentRunKindConversation, "scope-retry-drift", "run-retry-drift"); err != nil {
		t.Fatal(err)
	}
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, found, loadErr := commits.LoadCommittedState(t.Context(), agentRunKindConversation, "scope-retry-drift", "run-retry-drift"); loadErr != nil || !found {
		t.Fatalf("valid retry projection found=%v err=%v", found, loadErr)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentRunTable+" SET kernel_retry_base_delay_ms=kernel_retry_base_delay_ms+1 WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindConversation, "scope-retry-drift", "run-retry-drift"); err != nil {
		t.Fatal(err)
	}
	if _, _, err = commits.LoadCommittedState(t.Context(), agentRunKindConversation, "scope-retry-drift", "run-retry-drift"); !errors.Is(err, harness.ErrCommitInvalid) {
		t.Fatalf("retry policy physical projection drift was not rejected: %v", err)
	}
}

func TestHarnessCommitStorePersistsCancellationHotFactsAndRejectsDrift(t *testing.T) {
	store, database := openAgentStore(t)
	kernel := harness.NewStateMachineKernel()
	state, _ := harness.NewState("run-cancellation-projection")
	fence := harness.LeaseFence{Owner: "worker-cancellation", Token: 1}
	seedHarnessCommitRun(t, store, "scope-cancellation-projection", state.RunID(), fence)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	started, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-cancellation-projection", fence, started)); err != nil {
		t.Fatal(err)
	}
	failure, err := harness.NewEffectFailure(harness.FailureClassCanceled, "run_cancelled")
	if err != nil {
		t.Fatal(err)
	}
	cancellation := harnessTestCancellation(t, harness.CancellationKindUserRequest, 15)
	requested, err := kernel.Advance(started.Transition.After, harness.RequestCancellationSignal{Sequence: 2, OccurredAt: 20, Cause: failure, Cancellation: cancellation})
	if err != nil {
		t.Fatal(err)
	}
	request := harnessCommitTestRequest("scope-cancellation-projection", fence, requested)
	request.ExpectedRevision = 1
	if _, err = commits.CommitDecision(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	var kind, class, code string
	var requestedAt int64
	if err = database.QueryRowContext(t.Context(), "SELECT kernel_cancellation_kind,kernel_cancellation_requested_at,kernel_failure_class,kernel_failure_code FROM "+agentRunTable+" WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindConversation, "scope-cancellation-projection", state.RunID()).Scan(&kind, &requestedAt, &class, &code); err != nil {
		t.Fatal(err)
	}
	if kind != string(harness.CancellationKindUserRequest) || requestedAt != 15 || class != string(harness.FailureClassCanceled) || code != "run_cancelled" {
		t.Fatalf("cancellation physical projection kind=%q requested_at=%d class=%q code=%q", kind, requestedAt, class, code)
	}
	var signal string
	if err = database.QueryRowContext(t.Context(), "SELECT signal_kind FROM "+harnessRunJournalTable+" WHERE run_id=? AND sequence=?", state.RunID(), 2).Scan(&signal); err != nil {
		t.Fatal(err)
	}
	if signal != string(harness.SignalKindRequestCancellation) {
		t.Fatalf("cancellation request Journal signal=%q", signal)
	}
	restored, found, loadErr := commits.LoadCommittedState(t.Context(), agentRunKindConversation, "scope-cancellation-projection", state.RunID())
	if loadErr != nil || !found || restored.State.Cancellation() == nil || !restored.State.Cancellation().Equal(cancellation) {
		t.Fatalf("restored cancellation state found=%t state=%+v err=%v", found, restored.State.Cancellation(), loadErr)
	}
	effectInput := harnessCommitTestInput(t, "test.cancelled-recovery", map[string]any{"value": 1})
	_, dispatchErr := kernel.Advance(restored.State, harness.DispatchSignal{Sequence: restored.State.Sequence() + 1, OccurredAt: 30, Requests: []harness.EffectRequest{{
		ID: "forbidden-after-restart", IdempotencyKey: "forbidden-after-restart", Kind: harness.EffectKindTool, HandlerKey: "test", HandlerVersion: "1", Input: effectInput,
	}}})
	if !errors.Is(dispatchErr, harness.ErrIllegalTransition) {
		t.Fatalf("restored cancellation state admitted a new Effect: %v", dispatchErr)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentRunTable+" SET kernel_cancellation_requested_at=kernel_cancellation_requested_at+1 WHERE run_kind=? AND scope_key=? AND run_id=?", agentRunKindConversation, "scope-cancellation-projection", state.RunID()); err != nil {
		t.Fatal(err)
	}
	if _, _, err = commits.LoadCommittedState(t.Context(), agentRunKindConversation, "scope-cancellation-projection", state.RunID()); !errors.Is(err, harness.ErrCommitInvalid) {
		t.Fatalf("cancellation physical projection drift was not rejected: %v", err)
	}
}

func TestHarnessCommitStoreExactReplayUsesKernelFenceAfterTerminalProjectionClearsProductLease(t *testing.T) {
	store, _ := openAgentStore(t)
	kernel := harness.NewStateMachineKernel()
	state, _ := harness.NewState("run-terminal-replay")
	fence := harness.LeaseFence{Owner: "worker-terminal", Token: 7}
	seedHarnessCommitRun(t, store, "scope-terminal-replay", state.RunID(), fence)
	handler := leaseClearingProjectionTestHandler{renderer: store.Renderer(), scope: "scope-terminal-replay", runID: state.RunID()}
	commits, err := NewHarnessCommitStore(store, handler)
	if err != nil {
		t.Fatal(err)
	}
	started, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-terminal-replay", fence, started)); err != nil {
		t.Fatal(err)
	}
	completed, err := kernel.Advance(started.Transition.After, harness.CompleteSignal{Sequence: 2, OccurredAt: 20})
	if err != nil {
		t.Fatal(err)
	}
	payload := harnessCommitTestInput(t, "test.terminal", map[string]any{"status": "completed"})
	request := harnessCommitTestRequest("scope-terminal-replay", fence, completed)
	request.Projections = []harness.ProjectionMutation{{HandlerKey: handler.HandlerKey(), IdempotencyKey: "terminal-projection", Payload: payload}}
	receipt, err := commits.CommitDecision(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := commits.CommitDecision(t.Context(), request)
	if err != nil || !replayed.Duplicate || replayed.Digest != receipt.Digest {
		t.Fatalf("terminal exact replay receipt=%+v err=%v", replayed, err)
	}
	committed, found, err := commits.LoadCommittedState(t.Context(), agentRunKindConversation, "scope-terminal-replay", state.RunID())
	if err != nil || !found || committed.Fence != fence || committed.State.Status() != harness.RunStateCompleted {
		t.Fatalf("terminal committed state=%+v found=%v err=%v", committed, found, err)
	}
}

func TestHarnessCommitStoreRollsBackEveryParticipantWhenProjectionFails(t *testing.T) {
	store, database := openAgentStore(t)
	if _, err := database.ExecContext(t.Context(), `CREATE TABLE _harness_projection_test (id INTEGER PRIMARY KEY AUTOINCREMENT,idempotency_key TEXT NOT NULL UNIQUE,payload_digest TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	commits, err := NewHarnessCommitStore(store, harnessProjectionTestHandler{renderer: store.Renderer(), fail: true})
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	state, _ := harness.NewState("run-rollback")
	fence := harness.LeaseFence{Owner: "worker-1", Token: 1}
	seedHarnessCommitRun(t, store, "scope-rollback", state.RunID(), fence)
	decision, _ := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	payload := harnessCommitTestInput(t, "test.rollback", map[string]any{"value": 1})
	request := harnessCommitTestRequest("scope-rollback", fence, decision)
	request.Projections = []harness.ProjectionMutation{{HandlerKey: "test_projection", IdempotencyKey: "projection-rollback", Payload: payload}}
	request.Outbox = []harness.OutboxMessage{{ID: "outbox-rollback", Topic: "run.changed", Payload: payload}}
	if _, err = commits.CommitDecision(t.Context(), request); !errors.Is(err, errInjectedHarnessProjection) {
		t.Fatalf("projection failure was hidden: %v", err)
	}
	for table := range map[string]bool{harnessRunJournalTable: true, harnessRunOutboxTable: true, "_harness_projection_test": true} {
		var count int
		if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table+" WHERE 1=1").Scan(&count); err != nil || count != 0 {
			t.Fatalf("rolled-back table %s count=%d err=%v", table, count, err)
		}
	}
	var revision int64
	if err = database.QueryRowContext(t.Context(), "SELECT kernel_revision FROM "+agentRunTable+" WHERE scope_key=? AND run_id=?", "scope-rollback", "run-rollback").Scan(&revision); err != nil || revision != 0 {
		t.Fatalf("rolled-back Kernel revision=%d err=%v", revision, err)
	}
}

func TestHarnessCommitStorePersistsEffectLifecycleAndRejectsStaleFence(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	fence := harness.LeaseFence{Owner: "worker-1", Token: 1}
	state, _ := harness.NewState("run-effect")
	seedHarnessCommitRun(t, store, "scope-effect", state.RunID(), fence)
	start, _ := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-effect", fence, start)); err != nil {
		t.Fatal(err)
	}
	state = start.Transition.After
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{Scope: "conversation.model", Kind: "reply", RunAttempt: 3, Step: -1, Attempt: 2})
	if err != nil {
		t.Fatal(err)
	}
	reservation, _ := harness.NewBudgetUsage(harness.BudgetUsageSpec{ModelAttempts: 1, OutputTokens: 8})
	effect := harness.EffectRequest{ID: "effect-1", IdempotencyKey: "run-effect:model:1", Kind: harness.EffectKindModel, HandlerKey: "model", HandlerVersion: "1", Operation: &operation, Reservation: reservation, Input: harnessCommitTestInput(t, "test.effect", map[string]any{"value": 1})}
	dispatch, _ := kernel.Advance(state, harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []harness.EffectRequest{effect}})
	dispatchRequest := harnessCommitTestRequest("scope-effect", fence, dispatch)
	if _, err = commits.CommitDecision(t.Context(), dispatchRequest); err != nil {
		t.Fatal(err)
	}
	var descriptorDigest, handlerKey, handlerVersion string
	var attemptNumber, operationRunAttempt, operationStep, operationAttempt, reservedModelAttempts, reservedOutputTokens, preparedAt, startedAt, uncertainAt, settledAt int64
	var operationPresent bool
	var operationScope, operationKind string
	var inputJSON, authorizationJSON, planJSON []byte
	if err = database.QueryRowContext(t.Context(), "SELECT descriptor_digest,handler_key,handler_version,attempt_number,operation_present,operation_scope,operation_kind,operation_run_attempt,operation_step,operation_attempt,reservation_model_attempts,reservation_output_tokens,prepared_at,started_at,uncertain_at,settled_at,input_json,authorization_json,plan_json FROM "+harnessRunEffectTable+" WHERE scope_key=? AND run_id=? AND effect_id=?", "scope-effect", "run-effect", "effect-1").Scan(
		&descriptorDigest, &handlerKey, &handlerVersion, &attemptNumber, &operationPresent, &operationScope, &operationKind, &operationRunAttempt, &operationStep, &operationAttempt,
		&reservedModelAttempts, &reservedOutputTokens,
		&preparedAt, &startedAt, &uncertainAt, &settledAt, &inputJSON, &authorizationJSON, &planJSON,
	); err != nil {
		t.Fatal(err)
	}
	if attemptNumber != 1 || !operationPresent || operationScope != "conversation.model" || operationKind != "reply" || operationRunAttempt != 3 || operationStep != -1 || operationAttempt != 2 || reservedModelAttempts != 1 || reservedOutputTokens != 8 || preparedAt != 20 || startedAt != 0 || uncertainAt != 0 || settledAt != 0 {
		t.Fatalf("prepared Effect kernel_attempt=%d operation=%t/%s/%s/%d/%d/%d prepared=%d started=%d uncertain=%d settled=%d", attemptNumber, operationPresent, operationScope, operationKind, operationRunAttempt, operationStep, operationAttempt, preparedAt, startedAt, uncertainAt, settledAt)
	}
	var persistedInput, persistedAuthorization, persistedPlan harness.InputSnapshot
	if err = json.Unmarshal(inputJSON, &persistedInput); err != nil {
		t.Fatalf("decode persisted Effect input: %v", err)
	}
	if err = json.Unmarshal(authorizationJSON, &persistedAuthorization); err != nil {
		t.Fatalf("decode persisted Effect authorization: %v", err)
	}
	if err = json.Unmarshal(planJSON, &persistedPlan); err != nil {
		t.Fatalf("decode persisted Effect plan: %v", err)
	}
	wantPrepared := dispatchRequest.PreparedEffects[0]
	persistedRequest := effect
	persistedRequest.HandlerKey = handlerKey
	persistedRequest.HandlerVersion = handlerVersion
	persistedRequest.Input = persistedInput
	persistedPrepared, err := harness.NewPreparedEffect(persistedRequest, harness.Digest(descriptorDigest), persistedAuthorization, persistedPlan)
	if err != nil {
		t.Fatalf("rebuild persisted PreparedEffect: %v", err)
	}
	if descriptorDigest != string(wantPrepared.DescriptorDigest()) || !persistedPrepared.Matches(effect) || persistedPrepared.DescriptorDigest() != wantPrepared.DescriptorDigest() || persistedPrepared.Authorization().Digest() != wantPrepared.Authorization().Digest() || persistedPrepared.Plan().Digest() != wantPrepared.Plan().Digest() {
		t.Fatalf("persisted PreparedEffect descriptor=%q value=%+v want=%+v", descriptorDigest, persistedPrepared, wantPrepared)
	}
	var resourcePool, resourceClass, filesystemPolicy, networkPolicy, authorizationContract, authorizationDigest string
	var executionTimeout, maxInputBytes, maxAuthorizationBytes, maxPlanBytes, maxResultBytes, cpuLimit, memoryLimit int64
	var inputBytes, authorizationVersion, authorizationBytes, planBytes int64
	if err = database.QueryRowContext(t.Context(), "SELECT resource_pool,resource_class,execution_timeout_ms,max_input_bytes,max_authorization_bytes,max_plan_bytes,max_result_bytes,cpu_time_limit_ms,memory_limit_bytes,filesystem_policy,network_policy,input_bytes,authorization_contract,authorization_version,authorization_digest,authorization_bytes,plan_bytes FROM "+harnessRunEffectTable+" WHERE scope_key=? AND run_id=? AND effect_id=?", "scope-effect", "run-effect", "effect-1").Scan(
		&resourcePool, &resourceClass, &executionTimeout, &maxInputBytes, &maxAuthorizationBytes, &maxPlanBytes, &maxResultBytes, &cpuLimit, &memoryLimit,
		&filesystemPolicy, &networkPolicy, &inputBytes, &authorizationContract, &authorizationVersion, &authorizationDigest, &authorizationBytes, &planBytes,
	); err != nil {
		t.Fatal(err)
	}
	boundary := wantPrepared.ExecutionBoundary()
	if resourcePool != string(boundary.ResourcePool()) || resourceClass != boundary.ResourceClass() || executionTimeout != boundary.TimeoutMilliseconds() ||
		maxInputBytes != int64(boundary.MaxInputBytes()) || maxAuthorizationBytes != int64(boundary.MaxAuthorizationBytes()) || maxPlanBytes != int64(boundary.MaxPlanBytes()) || maxResultBytes != int64(boundary.MaxResultBytes()) ||
		cpuLimit != boundary.CPUTimeMilliseconds() || memoryLimit != boundary.MemoryBytes() || filesystemPolicy != string(boundary.FilesystemPolicy()) || networkPolicy != string(boundary.NetworkPolicy()) ||
		inputBytes != int64(len(wantPrepared.Request().Input.Payload())) || authorizationContract != wantPrepared.Authorization().Contract() || authorizationVersion != int64(wantPrepared.Authorization().Version()) ||
		authorizationDigest != string(wantPrepared.Authorization().Digest()) || authorizationBytes != int64(len(wantPrepared.Authorization().Payload())) || planBytes != int64(len(wantPrepared.Plan().Payload())) {
		t.Fatalf("physical Effect boundary or authorization summary drifted")
	}
	started, _ := kernel.Advance(dispatch.Transition.After, harness.EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: effect.ID})
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-effect", fence, started)); err != nil {
		t.Fatal(err)
	}
	var status string
	if err = database.QueryRowContext(t.Context(), "SELECT status,started_at,uncertain_at,settled_at FROM "+harnessRunEffectTable+" WHERE scope_key=? AND run_id=? AND effect_id=?", "scope-effect", "run-effect", "effect-1").Scan(&status, &startedAt, &uncertainAt, &settledAt); err != nil || status != string(harness.EffectStateExecuting) || startedAt != 30 || uncertainAt != 0 || settledAt != 0 {
		t.Fatalf("effect status=%q started=%d uncertain=%d settled=%d err=%v", status, startedAt, uncertainAt, settledAt, err)
	}

	if _, err = database.ExecContext(t.Context(), "UPDATE "+agentRunTable+" SET lease_owner=?,fencing_token=?,kernel_lease_owner=?,kernel_fencing_token=? WHERE run_kind=? AND scope_key=? AND run_id=?", "worker-2", 2, "worker-2", 2, agentRunKindConversation, "scope-effect", "run-effect"); err != nil {
		t.Fatal(err)
	}
	result := harnessCommitTestInput(t, "test.effect-result", map[string]any{"answer": "ok"})
	usageEvidence := harnessCommitTestInput(t, "test.effect-usage", map[string]any{"units": 9})
	usage, err := harness.NewEffectUsage(harness.EffectUsageSpec{
		Steps: 2, ModelAttempts: 3,
		InputTokens: 7, OutputTokens: 2, CacheReadTokens: 3, CacheWriteTokens: 1,
		CostMicros: 9, ToolCalls: 1, CostUnits: 4, DurationMilliseconds: 15, DelegatedCostUnits: 6, Evidence: &usageEvidence,
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{
		Result: result, ProviderOperation: "provider-operation-1", IdempotencyReceipt: "provider-receipt-1", ExternalVersion: "external-v4", Usage: &usage,
	})
	if err != nil {
		t.Fatal(err)
	}
	settled, _ := kernel.Advance(started.Transition.After, harness.EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt})
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-effect", fence, settled)); !errors.Is(err, harness.ErrFenceRejected) {
		t.Fatalf("stale worker commit was accepted: %v", err)
	}
	newFence := harness.LeaseFence{Owner: "worker-2", Token: 2}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-effect", newFence, settled)); err != nil {
		t.Fatalf("takeover worker commit failed: %v", err)
	}
	var revision int
	var resultJSON, usageJSON []byte
	var providerOperation, providerReceipt, externalVersion string
	var usagePresent bool
	var steps, modelAttempts, inputTokens, outputTokens, cacheReadTokens, cacheWriteTokens, costMicros, toolCalls, costUnits, durationMilliseconds, delegatedCostUnits int64
	if err = database.QueryRowContext(t.Context(), "SELECT revision,result_json,provider_operation_id,provider_idempotency_receipt,external_version,usage_json,usage_present,usage_steps,usage_model_attempts,usage_input_tokens,usage_output_tokens,usage_cache_read_tokens,usage_cache_write_tokens,usage_cost_micros,usage_tool_calls,usage_cost_units,usage_duration_milliseconds,usage_delegated_cost_units,started_at,settled_at FROM "+harnessRunEffectTable+" WHERE scope_key=? AND run_id=? AND effect_id=?", "scope-effect", "run-effect", "effect-1").Scan(
		&revision, &resultJSON, &providerOperation, &providerReceipt, &externalVersion, &usageJSON, &usagePresent,
		&steps, &modelAttempts, &inputTokens, &outputTokens, &cacheReadTokens, &cacheWriteTokens, &costMicros, &toolCalls, &costUnits, &durationMilliseconds, &delegatedCostUnits,
		&startedAt, &settledAt,
	); err != nil || revision != 4 {
		t.Fatalf("effect revision=%d err=%v", revision, err)
	}
	if startedAt != 30 || settledAt != 40 {
		t.Fatalf("settled Effect started=%d settled=%d", startedAt, settledAt)
	}
	var persistedResult harness.InputSnapshot
	var persistedUsage harness.EffectUsage
	if err = json.Unmarshal(resultJSON, &persistedResult); err != nil {
		t.Fatalf("decode persisted Effect result: %v", err)
	}
	if err = json.Unmarshal(usageJSON, &persistedUsage); err != nil {
		t.Fatalf("decode persisted Effect usage: %v", err)
	}
	if persistedResult.Digest() != result.Digest() || !persistedUsage.Equal(usage) || !usagePresent || steps != 2 || modelAttempts != 3 || inputTokens != 7 || outputTokens != 2 || cacheReadTokens != 3 || cacheWriteTokens != 1 || costMicros != 9 || toolCalls != 1 || costUnits != 4 || durationMilliseconds != 15 || delegatedCostUnits != 6 || providerOperation != receipt.ProviderOperationID() || providerReceipt != receipt.IdempotencyReceipt() || externalVersion != receipt.ExternalVersion() {
		t.Fatalf("persisted normalized Effect receipt result=%+v usage=%+v provider=%q receipt=%q version=%q", persistedResult, persistedUsage, providerOperation, providerReceipt, externalVersion)
	}
	var resultBytes int64
	if err = database.QueryRowContext(t.Context(), "SELECT result_bytes FROM "+harnessRunEffectTable+" WHERE scope_key=? AND run_id=? AND effect_id=?", "scope-effect", "run-effect", "effect-1").Scan(&resultBytes); err != nil || resultBytes != int64(len(result.Payload())) {
		t.Fatalf("physical Effect result bytes=%d want=%d err=%v", resultBytes, len(result.Payload()), err)
	}
	var runUsageSteps, runUsageModels, runUsageTools, runReservedModels, runReservedOutput int64
	if err = database.QueryRowContext(t.Context(), "SELECT kernel_budget_usage_steps,kernel_budget_usage_model_attempts,kernel_budget_usage_tool_calls,kernel_budget_reserved_model_attempts,kernel_budget_reserved_output_tokens FROM "+agentRunTable+" WHERE scope_key=? AND run_id=?", "scope-effect", "run-effect").Scan(
		&runUsageSteps, &runUsageModels, &runUsageTools, &runReservedModels, &runReservedOutput,
	); err != nil || runUsageSteps != 2 || runUsageModels != 3 || runUsageTools != 1 || runReservedModels != 0 || runReservedOutput != 0 {
		t.Fatalf("Run budget usage=%d/%d/%d reserved=%d/%d err=%v", runUsageSteps, runUsageModels, runUsageTools, runReservedModels, runReservedOutput, err)
	}
	monitoring := newTestConversationStore(t, store)
	snapshot, err := monitoring.AgentMonitoringSnapshot(t.Context(), time.UnixMilli(100).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Cache.EligibleRequests != 1 || snapshot.Cache.HitRequests != 1 || snapshot.Cache.InputTokens != 7 || snapshot.Cache.ReadTokens != 3 || snapshot.Cache.WriteTokens != 1 || snapshot.Cache.CostMicros != 9 {
		t.Fatalf("physical Provider Cache SLI=%+v", snapshot.Cache)
	}
	if _, err = database.ExecContext(t.Context(), "UPDATE "+harnessRunEffectTable+" SET authorization_digest=? WHERE scope_key=? AND run_id=? AND effect_id=?", string(harness.NewDigest([]byte("tampered"))), "scope-effect", "run-effect", "effect-1"); err != nil {
		t.Fatal(err)
	}
	if _, err = commits.LoadPreparedEffects(t.Context(), agentRunKindConversation, "scope-effect", "run-effect", []harness.EffectID{"effect-1"}); !errors.Is(err, harnessports.ErrPreparedEffectLoadInvalid) {
		t.Fatalf("tampered authorization digest survived recovery: %v", err)
	}
}

func TestHarnessCommitStoreSeparatesUncertainAndReconciliationTimes(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	fence := harness.LeaseFence{Owner: "worker-1", Token: 1}
	state, err := harness.NewState("run-uncertain-time")
	if err != nil {
		t.Fatal(err)
	}
	seedHarnessCommitRun(t, store, "scope-uncertain-time", state.RunID(), fence)
	advance := func(signal harness.Signal) harness.Decision {
		t.Helper()
		decision, advanceErr := kernel.Advance(state, signal)
		if advanceErr != nil {
			t.Fatal(advanceErr)
		}
		if _, commitErr := commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-uncertain-time", fence, decision)); commitErr != nil {
			t.Fatal(commitErr)
		}
		state = decision.Transition.After
		return decision
	}
	advance(harness.StartSignal{Sequence: 1, OccurredAt: 10})
	input := harnessCommitTestInput(t, "test.uncertain-time", map[string]any{"value": 1})
	effect := harness.EffectRequest{ID: "effect-uncertain-time", IdempotencyKey: "run-uncertain-time:effect:1", Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input}
	advance(harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []harness.EffectRequest{effect}})
	advance(harness.EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: effect.ID})
	failure, err := harness.NewEffectFailure(harness.FailureClassUncertain, "provider_outcome_unknown")
	if err != nil {
		t.Fatal(err)
	}
	advance(harness.EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: effect.ID, Outcome: harness.EffectOutcomeUncertain, Failure: &failure})
	var status string
	var startedAt, uncertainAt, settledAt int64
	loadTimes := func() {
		t.Helper()
		if scanErr := database.QueryRowContext(t.Context(), "SELECT status,started_at,uncertain_at,settled_at FROM "+harnessRunEffectTable+" WHERE scope_key=? AND run_id=? AND effect_id=?", "scope-uncertain-time", "run-uncertain-time", "effect-uncertain-time").Scan(&status, &startedAt, &uncertainAt, &settledAt); scanErr != nil {
			t.Fatal(scanErr)
		}
	}
	loadTimes()
	if status != string(harness.EffectStateUncertain) || startedAt != 30 || uncertainAt != 40 || settledAt != 0 {
		t.Fatalf("uncertain Effect status=%q started=%d uncertain=%d settled=%d", status, startedAt, uncertainAt, settledAt)
	}
	repo := newTestConversationStore(t, store)
	uncertainSnapshot, err := repo.AgentMonitoringSnapshot(t.Context(), time.UnixMilli(50).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if uncertainSnapshot.ReconciliationBacklog.KernelRuns != 1 || uncertainSnapshot.ReconciliationBacklog.Effects != 1 {
		t.Fatalf("uncertain reconciliation backlog=%+v", uncertainSnapshot.ReconciliationBacklog)
	}
	result := harnessCommitTestInput(t, "test.uncertain-result", map[string]any{"receipt": "known"})
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result, ProviderOperation: "operation-1", IdempotencyReceipt: "receipt-1"})
	if err != nil {
		t.Fatal(err)
	}
	advance(harness.EffectSettledSignal{Sequence: 5, OccurredAt: 90, EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt})
	loadTimes()
	if status != string(harness.EffectStateSucceeded) || startedAt != 30 || uncertainAt != 40 || settledAt != 90 {
		t.Fatalf("reconciled Effect status=%q started=%d uncertain=%d settled=%d", status, startedAt, uncertainAt, settledAt)
	}
	snapshot, err := repo.AgentMonitoringSnapshot(t.Context(), time.UnixMilli(100).UTC())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Effect.Total != 1 || snapshot.Effect.Good != 1 || snapshot.Effect.Bad != 0 || snapshot.Effect.UncertainBacklog != 0 ||
		snapshot.Effect.QueueWait.P95Milliseconds != 10 || snapshot.Effect.Execution.P95Milliseconds != 10 ||
		snapshot.Effect.Reconciliation.P95Milliseconds != 50 || snapshot.Effect.Settlement.P95Milliseconds != 70 ||
		len(snapshot.Provider) != 1 || snapshot.Provider[0].Key != "tool" {
		t.Fatalf("physical Effect SLI snapshot=%+v providers=%+v", snapshot.Effect, snapshot.Provider)
	}
	if snapshot.ReconciliationBacklog.KernelRuns != 0 || snapshot.ReconciliationBacklog.Effects != 0 {
		t.Fatalf("settled reconciliation backlog=%+v", snapshot.ReconciliationBacklog)
	}
}

func TestHarnessCommitStorePersistsDistinctAttemptsWithStableIdempotencyKey(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	fence := harness.LeaseFence{Owner: "worker-retry", Token: 1}
	state, err := harness.NewState("run-effect-retry")
	if err != nil {
		t.Fatal(err)
	}
	seedHarnessCommitRun(t, store, "scope-effect-retry", state.RunID(), fence)
	commit := func(decision harness.Decision) {
		t.Helper()
		if _, commitErr := commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-effect-retry", fence, decision)); commitErr != nil {
			t.Fatal(commitErr)
		}
		state = decision.Transition.After
	}
	advance := func(signal harness.Signal) harness.Decision {
		t.Helper()
		decision, advanceErr := kernel.Advance(state, signal)
		if advanceErr != nil {
			t.Fatal(advanceErr)
		}
		return decision
	}
	commit(advance(harness.StartSignal{Sequence: 1, OccurredAt: 10}))
	input := harnessCommitTestInput(t, "test.retry-effect", map[string]any{"value": 1})
	operation1, _ := harness.NewEffectOperation(harness.EffectOperationSpec{Scope: "conversation.tool", Kind: "read", RunAttempt: 1, Step: 2, Attempt: 1})
	first := harness.EffectRequest{ID: "effect-attempt-1", IdempotencyKey: "stable-provider-key", Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Operation: &operation1, Input: input}
	commit(advance(harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: []harness.EffectRequest{first}}))
	commit(advance(harness.EffectStartedSignal{Sequence: 3, OccurredAt: 30, EffectID: first.ID}))
	failure, err := harness.NewEffectFailure(harness.FailureClassRetryable, "provider_unavailable")
	if err != nil {
		t.Fatal(err)
	}
	commit(advance(harness.EffectSettledSignal{Sequence: 4, OccurredAt: 40, EffectID: first.ID, Outcome: harness.EffectOutcomeFailed, Failure: &failure}))
	commit(advance(harness.ScheduleRetrySignal{Sequence: 5, OccurredAt: 50, ReadyAt: 60}))
	commit(advance(harness.RetryReadySignal{Sequence: 6, OccurredAt: 60}))
	operation2, _ := harness.NewEffectOperation(harness.EffectOperationSpec{Scope: "conversation.tool", Kind: "read", RunAttempt: 1, Step: 2, Attempt: 2})
	second := first
	second.ID, second.Operation = "effect-attempt-2", &operation2
	commit(advance(harness.DispatchSignal{Sequence: 7, OccurredAt: 70, Requests: []harness.EffectRequest{second}}))
	rows, err := database.QueryContext(t.Context(), `SELECT effect_id,idempotency_key,operation_attempt FROM _agent_run_effects WHERE run_namespace=? AND scope_key=? AND run_id=? ORDER BY operation_attempt`, agentRunKindConversation, "scope-effect-retry", state.RunID())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type attempt struct {
		id, key string
		number  int64
	}
	var attempts []attempt
	for rows.Next() {
		var item attempt
		if err = rows.Scan(&item.id, &item.key, &item.number); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, item)
	}
	if err = rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(attempts) != 2 || attempts[0].id != string(first.ID) || attempts[1].id != string(second.ID) || attempts[0].key != first.IdempotencyKey || attempts[1].key != first.IdempotencyKey || attempts[0].number != 1 || attempts[1].number != 2 {
		t.Fatalf("persisted Effect retry attempts=%+v", attempts)
	}
}

func TestHarnessCommitStoreBatchesEffectsProjectionsAndOutboxIndependentlyOfCollectionSize(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			if _, err := database.ExecContext(t.Context(), `CREATE TABLE `+store.Renderer().Table("_harness_projection_test")+` (id BIGSERIAL PRIMARY KEY,idempotency_key TEXT NOT NULL UNIQUE,payload_digest TEXT NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			projectionCalls := 0
			commits, err := NewHarnessCommitStore(store, harnessProjectionTestHandler{renderer: store.Renderer(), calls: &projectionCalls})
			if err != nil {
				t.Fatal(err)
			}
			kernel := harness.NewStateMachineKernel()
			state, _ := harness.NewState(harness.RunID(fmt.Sprintf("run-batch-%d", size)))
			fence := harness.LeaseFence{Owner: "worker-batch", Token: 1}
			scope := fmt.Sprintf("scope-batch-%d", size)
			seedHarnessCommitRun(t, store, scope, state.RunID(), fence)
			start, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest(scope, fence, start)); err != nil {
				t.Fatal(err)
			}

			requests := make([]harness.EffectRequest, 0, size)
			projections := make([]harness.ProjectionMutation, 0, size)
			outbox := make([]harness.OutboxMessage, 0, size)
			for index := 0; index < size; index++ {
				key := fmt.Sprintf("item-%03d", index)
				input := harnessCommitTestInput(t, "test.batch-effect", map[string]any{"index": index})
				requests = append(requests, harness.EffectRequest{ID: harness.EffectID("effect-" + key), IdempotencyKey: "batch:" + key, Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Input: input})
				payload := harnessCommitTestInput(t, "test.batch-payload", map[string]any{"index": index})
				projections = append(projections, harness.ProjectionMutation{HandlerKey: "test_projection", IdempotencyKey: "projection-" + key, Payload: payload})
				outbox = append(outbox, harness.OutboxMessage{ID: "outbox-" + key, Topic: "run.batch", Payload: payload})
			}
			dispatch, err := kernel.Advance(start.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: requests})
			if err != nil {
				t.Fatal(err)
			}
			request := harnessCommitTestRequest(scope, fence, dispatch)
			request.Projections = projections
			request.Outbox = outbox

			effectBatch, err := newHarnessEffectMutationBatch(request)
			if err != nil {
				t.Fatal(err)
			}
			statements, err := effectBatch.statements(store.Renderer(), request)
			if err != nil || len(statements) != 1 {
				t.Fatalf("effect batch size=%d statements=%d err=%v", size, len(statements), err)
			}
			if len(statements[0].args) != size*99 {
				t.Fatalf("effect batch size=%d args=%d want=%d", size, len(statements[0].args), size*99)
			}
			outboxStatement, exists, err := newHarnessOutboxStatement(store.Renderer(), request)
			if err != nil || !exists || len(outboxStatement.args) != size*8 {
				t.Fatalf("outbox batch size=%d exists=%t args=%d want=%d err=%v", size, exists, len(outboxStatement.args), size*8, err)
			}
			fixture.postgresql.ResetStatementCount()
			if _, err = commits.CommitDecision(t.Context(), request); err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); statements != 8 {
				t.Fatalf("dispatch size=%d PostgreSQL statements=%d want=8", size, statements)
			}
			ids := make([]harness.EffectID, len(requests))
			settlements := make([]harness.EffectSettlement, len(requests))
			for index, effect := range requests {
				ids[index] = effect.ID
				result := harnessCommitTestInput(t, "test.batch-result", map[string]any{"index": index})
				receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
				if receiptErr != nil {
					t.Fatal(receiptErr)
				}
				settlements[index] = harness.EffectSettlement{EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}
			}
			recovered, err := commits.LoadPreparedEffects(t.Context(), agentRunKindConversation, scope, state.RunID(), ids)
			if err != nil || len(recovered) != size {
				t.Fatalf("recover prepared batch size=%d records=%d err=%v", size, len(recovered), err)
			}
			for index, record := range recovered {
				if record.Index != index || record.EffectID != ids[index] || !record.Prepared.Matches(requests[index]) || record.Prepared.DescriptorDigest() != request.PreparedEffects[index].DescriptorDigest() {
					t.Fatalf("recovered prepared Effect %d=%+v", index, record)
				}
			}
			begun, err := kernel.Advance(dispatch.Transition.After, harness.EffectsStartedSignal{Sequence: 3, OccurredAt: 30, EffectIDs: ids})
			if err != nil {
				t.Fatal(err)
			}
			beginRequest := harnessCommitTestRequest(scope, fence, begun)
			beginBatch, err := newHarnessEffectMutationBatch(beginRequest)
			if err != nil {
				t.Fatal(err)
			}
			beginStatements, err := beginBatch.statements(store.Renderer(), beginRequest)
			if err != nil || len(beginStatements) != 1 {
				t.Fatalf("effect start batch size=%d statements=%d err=%v", size, len(beginStatements), err)
			}
			if _, err = commits.CommitDecision(t.Context(), beginRequest); err != nil {
				t.Fatal(err)
			}
			settled, err := kernel.Advance(begun.Transition.After, harness.EffectsSettledSignal{Sequence: 4, OccurredAt: 40, Settlements: settlements})
			if err != nil {
				t.Fatal(err)
			}
			settleRequest := harnessCommitTestRequest(scope, fence, settled)
			settleBatch, err := newHarnessEffectMutationBatch(settleRequest)
			if err != nil {
				t.Fatal(err)
			}
			settleStatements, err := settleBatch.statements(store.Renderer(), settleRequest)
			if err != nil || len(settleStatements) != 1 {
				t.Fatalf("effect settle batch size=%d statements=%d err=%v", size, len(settleStatements), err)
			}
			if _, err = commits.CommitDecision(t.Context(), settleRequest); err != nil {
				t.Fatal(err)
			}
			if projectionCalls != 1 {
				t.Fatalf("projection batch size=%d handler calls=%d want=1", size, projectionCalls)
			}
			for table, want := range map[string]int{
				harnessRunEffectTable: size, harnessRunOutboxTable: size, "_harness_projection_test": size,
			} {
				var count int
				if err = database.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+store.Renderer().Table(table)).Scan(&count); err != nil || count != want {
					t.Fatalf("table %s count=%d want=%d err=%v", table, count, want, err)
				}
			}
		})
	}
}

func TestHarnessCommitStorePersistsSchedulingAndCacheFactsOutsideInputJSON(t *testing.T) {
	store, database := openAgentStore(t)
	commits, err := NewHarnessCommitStore(store)
	if err != nil {
		t.Fatal(err)
	}
	kernel := harness.NewStateMachineKernel()
	fence := harness.LeaseFence{Owner: "worker-schedule", Token: 1}
	state, _ := harness.NewState("run-schedule")
	seedHarnessCommitRun(t, store, "scope-schedule", state.RunID(), fence)
	start, err := kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 10})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-schedule", fence, start)); err != nil {
		t.Fatal(err)
	}
	cacheIdentity, err := harness.NewEffectCacheIdentity(harness.EffectCacheIdentitySpec{
		PrincipalScope: "actor-1", IsolationScope: "tenant-1", ParametersDigest: harness.NewDigest([]byte("parameters")),
		LineageDigest: harness.NewDigest([]byte("lineage")), SourceRevision: "source-v3", AuthorizationEpoch: "authorization-v5",
	})
	if err != nil {
		t.Fatal(err)
	}
	firstSchedule, _ := harness.NewEffectSchedule(harness.EffectScheduleSpec{Mutability: harness.EffectMutabilityRead, ConflictKey: "tenant/resource"})
	secondSchedule, _ := harness.NewEffectSchedule(harness.EffectScheduleSpec{
		Mutability: harness.EffectMutabilityRead, ConflictKey: "tenant/resource", ConflictPredecessor: "effect-a", Dependencies: []harness.EffectID{"effect-a"},
	})
	requests := []harness.EffectRequest{
		{ID: "effect-a", IdempotencyKey: "schedule:a", Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Schedule: &firstSchedule, CacheIdentity: &cacheIdentity, Input: harnessCommitTestInput(t, "test.schedule", map[string]any{"value": "a"})},
		{ID: "effect-b", IdempotencyKey: "schedule:b", Kind: harness.EffectKindTool, HandlerKey: "tool", HandlerVersion: "1", Schedule: &secondSchedule, CacheIdentity: &cacheIdentity, Input: harnessCommitTestInput(t, "test.schedule", map[string]any{"value": "b"})},
	}
	dispatch, err := kernel.Advance(start.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 20, Requests: requests})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = commits.CommitDecision(t.Context(), harnessCommitTestRequest("scope-schedule", fence, dispatch)); err != nil {
		t.Fatal(err)
	}
	var mutability, conflictKey, predecessor, actor, tenant, parameters, lineage, sourceRevision, authorizationEpoch string
	var dependencyCount int64
	var cachePresent bool
	if err = database.QueryRowContext(t.Context(), `SELECT effect_mutability,conflict_key,conflict_predecessor_effect_id,dependency_count,cache_identity_present,cache_actor_key,cache_tenant_key,cache_parameters_digest,cache_lineage_digest,cache_source_revision,cache_authorization_epoch FROM _agent_run_effects WHERE scope_key=? AND run_id=? AND effect_id=?`, "scope-schedule", "run-schedule", "effect-b").Scan(
		&mutability, &conflictKey, &predecessor, &dependencyCount, &cachePresent, &actor, &tenant, &parameters, &lineage, &sourceRevision, &authorizationEpoch,
	); err != nil {
		t.Fatal(err)
	}
	if mutability != string(harness.EffectMutabilityRead) || conflictKey != "tenant/resource" || predecessor != "effect-a" || dependencyCount != 1 || !cachePresent || actor != "actor-1" || tenant != "tenant-1" || parameters != string(cacheIdentity.ParametersDigest()) || lineage != string(cacheIdentity.LineageDigest()) || sourceRevision != "source-v3" || authorizationEpoch != "authorization-v5" {
		t.Fatalf("physical scheduling/cache projection drifted")
	}
	var edges int
	if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_run_effect_dependencies WHERE scope_key=? AND run_id=? AND effect_id=? AND dependency_effect_id=? AND dependency_index=0`, "scope-schedule", "run-schedule", "effect-b", "effect-a").Scan(&edges); err != nil || edges != 1 {
		t.Fatalf("dependency edges=%d err=%v", edges, err)
	}
	restored, err := commits.LoadPreparedEffects(t.Context(), agentRunKindConversation, "scope-schedule", "run-schedule", []harness.EffectID{"effect-a", "effect-b"})
	if err != nil || len(restored) != 2 || !restored[1].Prepared.Request().Equal(requests[1]) {
		t.Fatalf("restored scheduled Effects=%d err=%v", len(restored), err)
	}
}

func TestRetryHarnessCommitRetriesOnlyTransientWholeTransactionFailures(t *testing.T) {
	transient := errors.New("transient transaction failure")
	attempts := 0
	observed := make([]harnessCommitRetryEvent, 0, 2)
	observer := harnessCommitRetryObserverFunc(func(event harnessCommitRetryEvent) {
		observed = append(observed, event)
	})
	value, err := retryHarnessCommitObserved(t.Context(), func(err error) bool { return errors.Is(err, transient) }, observer, func() (string, error) {
		attempts++
		if attempts < 3 {
			return "", fmt.Errorf("attempt %d: %w", attempts, transient)
		}
		return "committed", nil
	})
	if err != nil || value != "committed" || attempts != 3 || len(observed) != 2 || observed[0].Attempt != 1 || observed[1].Attempt != 2 || !errors.Is(observed[0].Err, transient) || !errors.Is(observed[1].Err, transient) {
		t.Fatalf("value=%q attempts=%d observed=%+v err=%v", value, attempts, observed, err)
	}

	nonTransient := errors.New("invalid request")
	attempts = 0
	_, err = retryHarnessCommit(t.Context(), func(error) bool { return false }, func() (string, error) {
		attempts++
		return "", nonTransient
	})
	if !errors.Is(err, nonTransient) || attempts != 1 {
		t.Fatalf("non-transient attempts=%d err=%v", attempts, err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	attempts = 0
	_, err = retryHarnessCommit(ctx, func(error) bool { return true }, func() (string, error) {
		attempts++
		return "", transient
	})
	if !errors.Is(err, context.Canceled) || !errors.Is(err, transient) || attempts != 1 {
		t.Fatalf("cancelled attempts=%d err=%v", attempts, err)
	}
}

type harnessCommitRetryObserverFunc func(harnessCommitRetryEvent)

func (observer harnessCommitRetryObserverFunc) ObserveHarnessCommitRetry(event harnessCommitRetryEvent) {
	observer(event)
}
