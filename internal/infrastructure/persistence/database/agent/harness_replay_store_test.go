package agent

import (
	"context"
	"database/sql"
	"fmt"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessreplay "github.com/domainry/domainry-agent/internal/harness/replay"
)

type countingHarnessReplayDB struct {
	tx      *sql.Tx
	queries int
}

func (database *countingHarnessReplayDB) QueryRowContext(ctx context.Context, statement string, args ...any) *sql.Row {
	database.queries++
	return database.tx.QueryRowContext(ctx, statement, args...)
}

func (database *countingHarnessReplayDB) QueryContext(ctx context.Context, statement string, args ...any) (*sql.Rows, error) {
	database.queries++
	return database.tx.QueryContext(ctx, statement, args...)
}

func TestHarnessReplayReadsOneTenAndOneHundredJournalEntriesInTwoQueries(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("entries-%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store := fixture.store
			commits, err := NewHarnessCommitStore(store)
			if err != nil {
				t.Fatal(err)
			}
			const scope = "replay-scope"
			runID := harness.RunID(fmt.Sprintf("replay-run-%d", size))
			fence := harness.LeaseFence{Owner: "replay-worker", Token: 9}
			seedHarnessCommitRun(t, store, scope, runID, fence)
			state, err := harness.NewState(runID)
			if err != nil {
				t.Fatal(err)
			}
			kernel := harness.NewStateMachineKernel()
			var currentEffect harness.EffectRequest
			for sequence := 1; sequence <= size; sequence++ {
				var signal harness.Signal
				switch {
				case sequence == 1:
					signal = harness.StartSignal{Sequence: 1, OccurredAt: 10}
				case (sequence-2)%3 == 0:
					currentEffect = replayStoreEffect(t, sequence)
					signal = harness.DispatchSignal{Sequence: uint64(sequence), OccurredAt: int64(sequence * 10), Requests: []harness.EffectRequest{currentEffect}}
				case (sequence-2)%3 == 1:
					signal = harness.EffectStartedSignal{Sequence: uint64(sequence), OccurredAt: int64(sequence * 10), EffectID: currentEffect.ID}
				default:
					signal = harness.EffectSettledSignal{Sequence: uint64(sequence), OccurredAt: int64(sequence * 10), EffectID: currentEffect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: replayStoreReceipt(t, sequence)}
				}
				decision, advanceErr := kernel.Advance(state, signal)
				if advanceErr != nil {
					t.Fatal(advanceErr)
				}
				request := harnessCommitTestRequest(scope, fence, decision)
				if _, err = commits.CommitDecision(t.Context(), request); err != nil {
					t.Fatal(err)
				}
				state = decision.Transition.After
			}

			readTx, err := store.Database().BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			counting := &countingHarnessReplayDB{tx: readTx}
			fixture.postgresql.ResetStatementCount()
			trace, err := commits.loadReplayTrace(t.Context(), counting, agentRunKindConversation, scope, runID)
			statements := fixture.postgresql.StatementCount()
			if rollbackErr := readTx.Rollback(); err == nil && rollbackErr != nil {
				err = rollbackErr
			}
			if err != nil || counting.queries != 2 || statements != 2 {
				t.Fatalf("entries=%d queries=%d PostgreSQL statements=%d err=%v", size, counting.queries, statements, err)
			}
			replayer, err := harnessreplay.NewReplayer(harness.NewStateMachineKernel())
			if err != nil {
				t.Fatal(err)
			}
			report, err := replayer.Replay(trace, nil)
			if err != nil || !report.Complete() || report.Revision() != uint64(size) || len(report.Steps()) != size {
				t.Fatalf("entries=%d report=%+v err=%v", size, report, err)
			}
		})
	}
}

func replayStoreEffect(t *testing.T, sequence int) harness.EffectRequest {
	t.Helper()
	input, err := harness.FreezeInputSnapshot("test.persistence.replay-input", 1, map[string]any{"sequence": sequence})
	if err != nil {
		t.Fatal(err)
	}
	id := harness.EffectID(fmt.Sprintf("replay-effect-%d", sequence))
	return harness.EffectRequest{ID: id, IdempotencyKey: "replay:" + string(id), Kind: harness.EffectKindTool, HandlerKey: "replay-tool", HandlerVersion: "1", Input: input}
}

func replayStoreReceipt(t *testing.T, sequence int) *harness.EffectReceipt {
	t.Helper()
	result, err := harness.FreezeInputSnapshot("test.persistence.replay-result", 1, map[string]any{"sequence": sequence})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
	if err != nil {
		t.Fatal(err)
	}
	return &receipt
}
