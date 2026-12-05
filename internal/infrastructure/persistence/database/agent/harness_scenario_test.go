package agent

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-agent/internal/testsupport/harnessscenario"
	"github.com/domainry/domainry-orm/query"
)

type postgresHarnessScenarioBackend struct {
	t       *testing.T
	fixture *postgresHarnessFixture
}

func newPostgresHarnessScenarioBackend(t *testing.T) *postgresHarnessScenarioBackend {
	t.Helper()
	return &postgresHarnessScenarioBackend{t: t, fixture: newPostgresHarnessFixture(t)}
}

func (*postgresHarnessScenarioBackend) Name() string { return "postgres" }

func (backend *postgresHarnessScenarioBackend) Initialize(_ context.Context, initial harnessscenario.InitialRun) (harnessports.CommitDecisionStore, harnessports.PreparedEffectStore, error) {
	if backend == nil || backend.fixture == nil || backend.fixture.store == nil || initial.Namespace != agentRunKindConversation {
		return nil, nil, harnessscenario.ErrScenarioInvalid
	}
	seedHarnessCommitRun(backend.t, backend.fixture.store, initial.ScopeKey, initial.RunID, initial.Fence)
	return backend.fixture.commits, backend.fixture.commits, nil
}

func (backend *postgresHarnessScenarioBackend) ReplaceFence(ctx context.Context, initial harnessscenario.InitialRun, fence harness.LeaseFence) error {
	statement, arguments, err := query.NewUpdateBuilder(backend.fixture.store.Renderer(), agentRunTable).
		Set("lease_owner", fence.Owner).
		Set("fencing_token", fence.Token).
		Set("kernel_lease_owner", fence.Owner).
		Set("kernel_fencing_token", fence.Token).
		Where(query.And(
			query.Equal("run_kind", initial.Namespace), query.Equal("scope_key", initial.ScopeKey), query.Equal("run_id", initial.RunID),
			query.Equal("kernel_lease_owner", initial.Fence.Owner), query.Equal("kernel_fencing_token", initial.Fence.Token),
		)).Build()
	if err != nil {
		return fmt.Errorf("compile PostgreSQL scenario fence replacement: %w", err)
	}
	result, err := backend.fixture.postgresql.Database().ExecContext(ctx, statement, arguments...)
	if err != nil {
		return fmt.Errorf("replace PostgreSQL scenario fence: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read PostgreSQL scenario fence result: %w", err)
	}
	if affected != 1 {
		return harness.ErrFenceRejected
	}
	return nil
}

func (backend *postgresHarnessScenarioBackend) Observe(ctx context.Context, initial harnessscenario.InitialRun) (harnessscenario.Observation, error) {
	committed, found, err := backend.fixture.commits.LoadCommittedState(ctx, initial.Namespace, initial.ScopeKey, initial.RunID)
	if err != nil {
		return harnessscenario.Observation{}, fmt.Errorf("load PostgreSQL scenario state: %w", err)
	}
	if !found {
		return harnessscenario.Observation{}, errors.New("PostgreSQL scenario Run not found")
	}
	journalEntries, err := backend.countRows(ctx, harnessRunJournalTable, initial)
	if err != nil {
		return harnessscenario.Observation{}, fmt.Errorf("count PostgreSQL scenario Journal: %w", err)
	}
	preparedEffects, err := backend.countRows(ctx, harnessRunEffectTable, initial)
	if err != nil {
		return harnessscenario.Observation{}, fmt.Errorf("count PostgreSQL scenario Effects: %w", err)
	}
	return harnessscenario.Observation{Committed: committed, JournalEntries: journalEntries, PreparedEffects: preparedEffects}, nil
}

func (backend *postgresHarnessScenarioBackend) countRows(ctx context.Context, table string, initial harnessscenario.InitialRun) (int, error) {
	statement, arguments, err := query.NewSelectBuilder(backend.fixture.store.Renderer(), table).
		Projections(query.Project(query.CountAll())).
		Where(query.And(query.Equal("run_namespace", initial.Namespace), query.Equal("scope_key", initial.ScopeKey), query.Equal("run_id", initial.RunID))).
		Build()
	if err != nil {
		return 0, fmt.Errorf("compile count for %s: %w", table, err)
	}
	var rows int
	if err = backend.fixture.postgresql.Database().QueryRowContext(ctx, statement, arguments...).Scan(&rows); err != nil {
		return 0, err
	}
	return rows, nil
}

func TestHarnessScenariosRunIdenticallyOnMemoryAndPostgreSQLStores(t *testing.T) {
	commitFailure := errors.New("injected commit boundary failure")
	scenarios := []harnessscenario.Scenario{
		buildHarnessScenario(t, "model-failure",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("model-1", harness.EffectKindModel)), harnessscenario.StartEffects("model-1"),
				harnessscenario.Settle(harnessscenario.Failed("model-1", harness.FailureClassTerminal, "model_failed")), harnessscenario.Fail(harness.FailureClassTerminal, "model_failed"),
			},
			harnessscenario.Expectation{Status: harness.RunStateFailed, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 1, ExactReceipts: 0, EffectStates: map[harness.EffectID]harness.EffectState{"model-1": harness.EffectStateFailed}},
		),
		buildHarnessScenario(t, "tool-failure",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("tool-1", harness.EffectKindTool)), harnessscenario.StartEffects("tool-1"),
				harnessscenario.Settle(harnessscenario.Failed("tool-1", harness.FailureClassInternal, "tool_failed")), harnessscenario.Fail(harness.FailureClassInternal, "tool_failed"),
			},
			harnessscenario.Expectation{Status: harness.RunStateFailed, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 1, ExactReceipts: 0, EffectStates: map[harness.EffectID]harness.EffectState{"tool-1": harness.EffectStateFailed}},
		),
		buildHarnessScenario(t, "uncertain-write-recovery",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("write-1", harness.EffectKindTool)), harnessscenario.StartEffects("write-1"),
				harnessscenario.Settle(harnessscenario.Uncertain("write-1", "external_result_unknown")), harnessscenario.Reopen(), harnessscenario.RecoverPrepared("write-1"),
				harnessscenario.Settle(harnessscenario.Succeeded("write-1")), harnessscenario.ReplayLastCommit(), harnessscenario.Complete(),
			},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 6, ExactEffects: 1, ExactReceipts: 1, EffectStates: map[harness.EffectID]harness.EffectState{"write-1": harness.EffectStateSucceeded}},
		),
		buildHarnessScenario(t, "uncertain-awaits-reconciliation",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("manual-1", harness.EffectKindTool)), harnessscenario.StartEffects("manual-1"),
				harnessscenario.Settle(harnessscenario.Uncertain("manual-1", "external_result_unknown")),
			},
			harnessscenario.Expectation{Status: harness.RunStateWaiting, Wait: harness.WaitStateReconciliation, Revision: 4, ExactEffects: 1, ExactReceipts: 0, EffectStates: map[harness.EffectID]harness.EffectState{"manual-1": harness.EffectStateUncertain}, ManualActionNeeded: true},
		),
		buildHarnessScenario(t, "confirmation",
			[]harnessscenario.Action{harnessscenario.Start(), harnessscenario.Wait(harness.WaitStateConfirmation), harnessscenario.CompleteWait(harness.WaitStateConfirmation)},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 3, ExactEffects: 0, ExactReceipts: 0},
		),
		buildHarnessScenario(t, "user-input",
			[]harnessscenario.Action{harnessscenario.Start(), harnessscenario.Wait(harness.WaitStateInteraction), harnessscenario.Resume(harness.WaitStateInteraction), harnessscenario.Complete()},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 4, ExactEffects: 0, ExactReceipts: 0},
		),
		buildHarnessScenario(t, "prepared-recovery",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("recover-1", harness.EffectKindTool)), harnessscenario.Reopen(), harnessscenario.RecoverPrepared("recover-1"),
				harnessscenario.StartEffects("recover-1"), harnessscenario.Settle(harnessscenario.Succeeded("recover-1")), harnessscenario.Complete(),
			},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 1, ExactReceipts: 1, EffectStates: map[harness.EffectID]harness.EffectState{"recover-1": harness.EffectStateSucceeded}},
		),
		buildHarnessScenario(t, "usage-survives-restart",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("usage-1", harness.EffectKindModel)), harnessscenario.StartEffects("usage-1"),
				harnessscenario.Settle(harnessscenario.SucceededWithUsage("usage-1", harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1, InputTokens: 100, OutputTokens: 20, CostMicros: 500, CostUnits: 2, DurationMilliseconds: 50})),
				harnessscenario.Reopen(), harnessscenario.Complete(),
			},
			harnessscenario.Expectation{
				Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 1, ExactReceipts: 1,
				EffectStates: map[harness.EffectID]harness.EffectState{"usage-1": harness.EffectStateSucceeded},
				Usage:        &harness.BudgetUsageSpec{Steps: 1, ModelAttempts: 1, InputTokens: 100, OutputTokens: 20, CostMicros: 500, CostUnits: 2, DurationMilliseconds: 50},
			},
		),
		buildHarnessScenario(t, "running-cancellation",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("cancel-1", harness.EffectKindTool)), harnessscenario.StartEffects("cancel-1"),
				harnessscenario.RequestCancellation(harness.CancellationKindUserRequest, "user_cancelled"), harnessscenario.Settle(harnessscenario.Cancelled("cancel-1", "user_cancelled")),
				harnessscenario.Cancel(harness.CancellationKindUserRequest, "user_cancelled"),
			},
			harnessscenario.Expectation{Status: harness.RunStateCancelled, Wait: harness.WaitStateNone, Revision: 6, ExactEffects: 1, ExactReceipts: 0, EffectStates: map[harness.EffectID]harness.EffectState{"cancel-1": harness.EffectStateCancelled}},
		),
		buildHarnessScenario(t, "lease-takeover",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("takeover-1", harness.EffectKindTool)), harnessscenario.StartEffects("takeover-1"),
				harnessscenario.Takeover("scenario-worker-2", 2), harnessscenario.StaleSettleRejected(harnessscenario.Succeeded("takeover-1")),
				harnessscenario.Settle(harnessscenario.Succeeded("takeover-1")), harnessscenario.Complete(),
			},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 1, ExactReceipts: 1, EffectStates: map[harness.EffectID]harness.EffectState{"takeover-1": harness.EffectStateSucceeded}},
		),
		buildHarnessScenario(t, "commit-failure-preserves-cause",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.FailNextCommit(commitFailure), harnessscenario.ExpectFailure(harnessscenario.Wait(harness.WaitStateApproval), commitFailure),
				harnessscenario.Wait(harness.WaitStateApproval), harnessscenario.CompleteWait(harness.WaitStateApproval),
			},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 3, ExactEffects: 0, ExactReceipts: 0},
		),
		buildHarnessScenario(t, "retry-recovery-race",
			[]harnessscenario.Action{harnessscenario.Start(), harnessscenario.ScheduleRetry(time.Millisecond), harnessscenario.RaceRetryReady(), harnessscenario.Complete()},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 4, ExactEffects: 0, ExactReceipts: 0},
		),
		buildHarnessScenario(t, "response-recovery-race",
			[]harnessscenario.Action{
				harnessscenario.Start(), harnessscenario.Dispatch(harnessscenario.Effect("race-1", harness.EffectKindTool)), harnessscenario.StartEffects("race-1"),
				harnessscenario.RaceSettle(harnessscenario.Succeeded("race-1")), harnessscenario.Complete(),
			},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 1, ExactReceipts: 1, EffectStates: map[harness.EffectID]harness.EffectState{"race-1": harness.EffectStateSucceeded}},
		),
		buildHarnessScenario(t, "duplicate-effect-rejected",
			[]harnessscenario.Action{
				harnessscenario.Start(),
				harnessscenario.ExpectFailure(harnessscenario.Dispatch(harnessscenario.Effect("duplicate-1", harness.EffectKindTool), harnessscenario.Effect("duplicate-1", harness.EffectKindTool)), harness.ErrSignalInvalid),
				harnessscenario.Dispatch(harnessscenario.Effect("duplicate-1", harness.EffectKindTool)), harnessscenario.StartEffects("duplicate-1"),
				harnessscenario.Settle(harnessscenario.Succeeded("duplicate-1")), harnessscenario.Complete(),
			},
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 1, ExactReceipts: 1, EffectStates: map[harness.EffectID]harness.EffectState{"duplicate-1": harness.EffectStateSucceeded}},
		),
		buildHarnessScenario(t, "natural-batch-ten",
			batchHarnessScenarioActions(10),
			harnessscenario.Expectation{Status: harness.RunStateCompleted, Wait: harness.WaitStateNone, Revision: 5, ExactEffects: 10, ExactReceipts: 10, EffectStates: batchHarnessScenarioStates(10)},
		),
	}

	for _, scenario := range scenarios {
		t.Run(scenario.Name(), func(t *testing.T) {
			runner := harnessscenario.NewRunner()
			memory, err := runner.Run(t.Context(), scenario, harnessscenario.NewMemoryBackend())
			if err != nil {
				t.Fatal(err)
			}
			postgres, err := runner.Run(t.Context(), scenario, newPostgresHarnessScenarioBackend(t))
			if err != nil {
				t.Fatal(err)
			}
			if !memory.State.Equal(postgres.State) || memory.Observation.JournalEntries != postgres.Observation.JournalEntries || memory.Observation.PreparedEffects != postgres.Observation.PreparedEffects || memory.DuplicateAcks != postgres.DuplicateAcks {
				t.Fatalf("backend drift: memory=%+v postgres=%+v", memory, postgres)
			}
		})
	}
}

func buildHarnessScenario(t *testing.T, name string, actions []harnessscenario.Action, expectation harnessscenario.Expectation) harnessscenario.Scenario {
	t.Helper()
	scenario, err := harnessscenario.NewBuilder(name).Do(actions...).Expect(expectation).Build()
	if err != nil {
		t.Fatal(err)
	}
	return scenario
}

func batchHarnessScenarioActions(size int) []harnessscenario.Action {
	effects := make([]harnessscenario.EffectSpec, size)
	ids := make([]string, size)
	settlements := make([]harnessscenario.SettlementSpec, size)
	for index := 0; index < size; index++ {
		ids[index] = fmt.Sprintf("batch-%02d", index)
		effects[index] = harnessscenario.Effect(ids[index], harness.EffectKindTool)
		settlements[index] = harnessscenario.Succeeded(ids[index])
	}
	return []harnessscenario.Action{harnessscenario.Start(), harnessscenario.Dispatch(effects...), harnessscenario.StartEffects(ids...), harnessscenario.Settle(settlements...), harnessscenario.Complete()}
}

func batchHarnessScenarioStates(size int) map[harness.EffectID]harness.EffectState {
	states := make(map[harness.EffectID]harness.EffectState, size)
	for index := 0; index < size; index++ {
		states[harness.EffectID(fmt.Sprintf("batch-%02d", index))] = harness.EffectStateSucceeded
	}
	return states
}

var _ harnessscenario.Backend = (*postgresHarnessScenarioBackend)(nil)
