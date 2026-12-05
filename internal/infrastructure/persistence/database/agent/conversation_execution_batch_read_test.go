package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func TestFrozenExecutionStepBatchUsesFixedQueryStages(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("steps_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			claim := persistence.ConversationClaim{Authority: authority, Run: sdk.ConversationRun{ID: "run_frozen_batch", ConversationID: "conversation_frozen_batch"}}
			now := time.Now().UTC().Truncate(time.Millisecond)

			writeTx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
			if err != nil {
				t.Fatal(err)
			}
			for number := 0; number < size; number++ {
				input := sdk.ConversationStepRequest{
					Messages:       []sdk.ConversationStepMessage{{Role: "user", Content: fmt.Sprintf("step-%d", number)}},
					ModelIdentity:  sdk.ConversationModelIdentity{Fingerprint: "model-fingerprint"},
					IdempotencyKey: fmt.Sprintf("step-%d", number), MaxOutputBytes: 1024, MaxArgumentBytes: 1024, MaxToolCalls: 4, MaxParallelTools: 1,
				}
				step := persistence.ConversationExecutionStep{Number: number, Input: input, CreatedAt: now.Add(time.Duration(number) * time.Millisecond), UpdatedAt: now.Add(time.Duration(number) * time.Millisecond)}
				if err = repository.writeSplitExecutionStep(t.Context(), writeTx, claim, number, step, true); err != nil {
					_ = writeTx.Rollback()
					t.Fatal(err)
				}
			}
			if err = writeTx.Commit(); err != nil {
				t.Fatal(err)
			}

			readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = readTx.Rollback() })
			counting := &countingConversationDB{conversationDB: readTx}
			predicate := query.And(conversationScope(authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID), query.GreaterThanOrEqual("step_no", 0))
			fixture.postgresql.ResetStatementCount()
			steps, err := repository.readFrozenExecutionSteps(t.Context(), counting, claim, predicate)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(steps) != size || counting.queries != 4 || statements != 4 {
				t.Fatalf("steps=%d/%d queries=%d PostgreSQL statements=%d want=4", len(steps), size, counting.queries, statements)
			}
			for number, step := range steps {
				if step.Number != number || step.Input.IdempotencyKey != fmt.Sprintf("step-%d", number) {
					t.Fatalf("step %d lost stable order or input: %#v", number, step)
				}
			}
		})
	}
}

func TestFrozenExecutionStepBatchPreservesEmptyToolCatalog(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	claim := persistence.ConversationClaim{Authority: authority, Run: sdk.ConversationRun{ID: "run_empty_catalog", ConversationID: "conversation_empty_catalog"}}
	now := time.Now().UTC().Truncate(time.Millisecond)
	input := sdk.ConversationStepRequest{
		Messages:       []sdk.ConversationStepMessage{{Role: "user", Content: "no tools"}},
		Tools:          []sdk.ConversationToolDefinition{},
		ModelIdentity:  sdk.ConversationModelIdentity{Fingerprint: "model-fingerprint"},
		IdempotencyKey: "empty-catalog", MaxOutputBytes: 1024, MaxArgumentBytes: 1024, MaxToolCalls: 4, MaxParallelTools: 1,
	}

	writeTx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	step := persistence.ConversationExecutionStep{Number: 0, Input: input, CreatedAt: now, UpdatedAt: now}
	if err = repository.writeSplitExecutionStep(t.Context(), writeTx, claim, 0, step, true); err != nil {
		_ = writeTx.Rollback()
		t.Fatal(err)
	}
	if err = writeTx.Commit(); err != nil {
		t.Fatal(err)
	}

	predicate := query.And(conversationScope(authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID), query.GreaterThanOrEqual("step_no", 0))
	fixture.postgresql.ResetStatementCount()
	steps, err := repository.readFrozenExecutionSteps(t.Context(), database, claim, predicate)
	if err != nil {
		t.Fatal(err)
	}
	if statements := fixture.postgresql.StatementCount(); len(steps) != 1 || steps[0].Input.Tools == nil || len(steps[0].Input.Tools) != 0 || statements != 4 {
		t.Fatalf("empty tool catalog changed during PostgreSQL batch recovery: steps=%#v statements=%d", steps, statements)
	}
}
