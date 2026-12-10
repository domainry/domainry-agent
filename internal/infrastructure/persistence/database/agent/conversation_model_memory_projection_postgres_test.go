package agent

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-orm/query"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestConversationModelMemoryEvidenceProjectsBatchesAndUnknownsOnPostgreSQL(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	handlers, err := ConversationHarnessProjectionHandlers(repository)
	if err != nil {
		t.Fatal(err)
	}
	fixture.commits, err = NewHarnessCommitStore(fixture.store, handlers...)
	if err != nil {
		t.Fatal(err)
	}
	authority := conversationTestAuthority()
	conversationID, runID := "conv_model_memory_pg", harness.RunID("run_model_memory_pg")
	scopeKey := enterpriseconversation.RunScopeKey(authority, conversationID)
	fence := harness.LeaseFence{Owner: "model-memory-worker", Token: 7}
	seedHarnessCommitRun(t, fixture.store, scopeKey, runID, fence)
	state, err := harness.NewState(runID)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Second).UnixMilli()
	started, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: base})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, started)); err != nil {
		t.Fatal(err)
	}

	const size = 10
	effects := make([]harness.EffectRequest, size)
	startItems := make([]enterpriseconversation.ModelMemoryStartItem, size)
	for index := range effects {
		operation, operationErr := harness.NewEffectOperation(harness.EffectOperationSpec{
			Scope: "conversation.model", Kind: enterpriseconversation.ModelEffectModeReply, RunAttempt: 1, Step: -1, Attempt: uint32(index + 1),
		})
		if operationErr != nil {
			t.Fatal(operationErr)
		}
		effectID := harness.EffectID(fmt.Sprintf("model-memory-%02d", index))
		effects[index] = harness.EffectRequest{
			ID: effectID, IdempotencyKey: fmt.Sprintf("model-memory:%02d", index), Kind: harness.EffectKindModel,
			HandlerKey: "model.fixture", HandlerVersion: "1", Operation: &operation,
			Input: harnessCommitTestInput(t, "test.model-memory.input", map[string]any{"index": index}),
		}
		startItems[index] = enterpriseconversation.ModelMemoryStartItem{EffectID: effectID, RunAttempt: 1, Step: -1, ModelAttempt: index + 1, SelectedCount: 2}
	}
	dispatched, err := fixture.kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: base + 1, Requests: effects})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, dispatched)); err != nil {
		t.Fatal(err)
	}
	projectionScope := enterpriseconversation.ModelMemoryProjectionScope{
		Authority: authority, ConversationID: conversationID, RunID: string(runID), LeaseOwner: fence.Owner, Fence: fence.Token,
	}
	startProjection := enterpriseconversation.ModelMemoryStartProjection{Scope: projectionScope, Items: startItems}
	startPayload, err := harness.FreezeInputSnapshot(enterpriseconversation.ModelMemoryStartProjectionContract, 1, startProjection)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]harness.EffectID, size)
	for index := range effects {
		ids[index] = effects[index].ID
	}
	executing, err := fixture.kernel.Advance(dispatched.Transition.After, harness.EffectsStartedSignal{Sequence: 3, OccurredAt: base + 2, EffectIDs: ids})
	if err != nil {
		t.Fatal(err)
	}
	startRequest := harnessCommitTestRequest(scopeKey, fence, executing)
	startRequest.Projections = []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.ModelMemoryProjectionHandlerKey, IdempotencyKey: "model-memory:start", Payload: startPayload}}
	if _, err = fixture.commits.CommitDecision(t.Context(), startRequest); err != nil {
		t.Fatal(err)
	}

	settlements := make([]harness.EffectSettlement, size)
	settleItems := make([]enterpriseconversation.ModelMemorySettleItem, size)
	for index := range effects {
		result := harnessCommitTestInput(t, "test.model-memory.result", map[string]any{"index": index})
		receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
		if receiptErr != nil {
			t.Fatal(receiptErr)
		}
		settlements[index] = harness.EffectSettlement{EffectID: effects[index].ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}
		settleItems[index] = enterpriseconversation.ModelMemorySettleItem{ModelMemoryStartItem: startItems[index]}
		if index%2 != 0 {
			continue
		}
		resultDigest := harness.NewDigest([]byte(fmt.Sprintf("result-%d", index)))
		identity := enterpriseconversation.ModelMemoryIdentity{
			ProviderKey: "memory.fixture", MemoryID: fmt.Sprintf("memory-%02d", index), Revision: "1", ContentHash: string(harness.NewDigest([]byte(fmt.Sprintf("memory-content-%d", index)))),
		}
		settleItems[index].Tokens = &enterpriseconversation.ModelMemoryTokenEvidence{
			ModelIdentity:     enterpriseModelIdentityFixture(),
			TokenizerIdentity: "fixture-tokenizer", TokenizerVersion: "1",
			FullProviderDigest:     harness.NewDigest([]byte(fmt.Sprintf("full-%d", index))),
			BaselineProviderDigest: harness.NewDigest([]byte(fmt.Sprintf("baseline-%d", index))),
			FullTokens:             14, BaselineTokens: 10, SelectedTokens: 4,
		}
		settleItems[index].AdoptionKnown = true
		settleItems[index].Adoptions = []enterpriseconversation.ModelMemoryAdoptionReceipt{{
			ModelMemoryIdentity: identity, EffectID: effects[index].ID, RunAttempt: 1, Step: -1, ModelAttempt: index + 1, ResultDigest: resultDigest,
		}}
	}
	settleProjection := enterpriseconversation.ModelMemorySettleProjection{Scope: projectionScope, Items: settleItems}
	settlePayload, err := harness.FreezeInputSnapshot(enterpriseconversation.ModelMemorySettleProjectionContract, 1, settleProjection)
	if err != nil {
		t.Fatal(err)
	}
	settled, err := fixture.kernel.Advance(executing.Transition.After, harness.EffectsSettledSignal{Sequence: 4, OccurredAt: base + 3, Settlements: settlements})
	if err != nil {
		t.Fatal(err)
	}
	settleRequest := harnessCommitTestRequest(scopeKey, fence, settled)
	settleRequest.Projections = []harness.ProjectionMutation{{HandlerKey: enterpriseconversation.ModelMemoryProjectionHandlerKey, IdempotencyKey: "model-memory:settle", Payload: settlePayload}}
	if _, err = fixture.commits.CommitDecision(t.Context(), settleRequest); err != nil {
		t.Fatal(err)
	}

	var eligible, tokenKnown, adoptionKnown, adoptedCount int
	var selectedTokens int64
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT COUNT(*),COUNT(CASE WHEN memory_selected_tokens_known THEN effect_id END),SUM(memory_selected_tokens),COUNT(CASE WHEN memory_adoption_known THEN effect_id END),SUM(memory_adopted_count) FROM `+fixture.store.Renderer().Table(harnessRunEffectTable)+` WHERE scope_key=$1 AND run_id=$2 AND memory_context_present=TRUE`, scopeKey, string(runID)).Scan(&eligible, &tokenKnown, &selectedTokens, &adoptionKnown, &adoptedCount); err != nil {
		t.Fatal(err)
	}
	if eligible != size || tokenKnown != size/2 || selectedTokens != 20 || adoptionKnown != size/2 || adoptedCount != size/2 {
		t.Fatalf("physical Memory evidence eligible=%d tokenKnown=%d tokens=%d adoptionKnown=%d adopted=%d", eligible, tokenKnown, selectedTokens, adoptionKnown, adoptedCount)
	}
	var receiptRows int
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+fixture.store.Renderer().Table(agentConversationMemoryAdoptionTable)+` WHERE scope_key=$1 AND run_id=$2`, scopeKey, string(runID)).Scan(&receiptRows); err != nil || receiptRows != size/2 {
		t.Fatalf("adoption receipt rows=%d err=%v", receiptRows, err)
	}
	_, err = fixture.store.Database().ExecContext(t.Context(), `INSERT INTO `+fixture.store.Renderer().Table(agentConversationMemoryAdoptionTable)+` (run_namespace,scope_key,owner_key,conversation_id,run_id,effect_id,run_attempt,step_no,model_attempt,provider_key,memory_id,memory_revision,content_hash,result_digest) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`,
		enterpriseconversation.RunNamespace, scopeKey, conversationOwner(authority), conversationID, string(runID), string(effects[0].ID), int64(99), int64(-1), int64(1), "memory.fixture", "foreign-attempt", "1", string(harness.NewDigest([]byte("foreign"))), string(harness.NewDigest([]byte("result"))))
	var postgresError *pgconn.PgError
	if err == nil || !errors.As(err, &postgresError) || postgresError.Code != "23503" {
		t.Fatalf("foreign Model attempt adoption receipt was accepted: %v", err)
	}
	var snapshot monitoringmodel.PersistenceSnapshot
	if err = repository.monitoringModelMemoryEvidenceSLI(t.Context(), base, &snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot.Memory.SelectedTokenEligible != size || snapshot.Memory.SelectedTokenKnown != size/2 || snapshot.Memory.SelectedTokens != 20 ||
		snapshot.Memory.AdoptionEligible != size || snapshot.Memory.AdoptionKnown != size/2 || snapshot.Memory.AdoptedQueries != size/2 ||
		snapshot.Memory.AdoptionSelectedItems != size || snapshot.Memory.AdoptedItems != size/2 {
		t.Fatalf("Memory evidence SLI=%+v", snapshot.Memory)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), `UPDATE `+fixture.store.Renderer().Table(harnessRunEffectTable)+` SET memory_selected_tokens=memory_selected_tokens+1 WHERE scope_key=$1 AND run_id=$2 AND effect_id=$3`, scopeKey, string(runID), string(effects[0].ID)); err != nil {
		t.Fatal(err)
	}
	if err = repository.monitoringModelMemoryEvidenceSLI(t.Context(), base, &monitoringmodel.PersistenceSnapshot{}); err == nil || !strings.Contains(err.Error(), "physical projection drift") {
		t.Fatalf("tampered selected-token projection was accepted: %v", err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), `UPDATE `+fixture.store.Renderer().Table(harnessRunEffectTable)+` SET memory_selected_tokens=memory_selected_tokens-1 WHERE scope_key=$1 AND run_id=$2 AND effect_id=$3`, scopeKey, string(runID), string(effects[0].ID)); err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), `DELETE FROM `+fixture.store.Renderer().Table(agentConversationMemoryAdoptionTable)+` WHERE scope_key=$1 AND run_id=$2 AND effect_id=$3`, scopeKey, string(runID), string(effects[0].ID)); err != nil {
		t.Fatal(err)
	}
	if err = repository.monitoringModelMemoryEvidenceSLI(t.Context(), base, &monitoringmodel.PersistenceSnapshot{}); err == nil || !strings.Contains(err.Error(), "physical projection drift") {
		t.Fatalf("missing adoption receipt was accepted: %v", err)
	}
}

func TestConversationModelRecoveryUsesPhysicalEffectSettlementOnPostgreSQL(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repository := newTestConversationStore(t, fixture.store)
	authority := conversationTestAuthority()
	conversationID := "conv_model_recovery_pg"
	runID := harness.RunID("run_model_recovery_pg")
	scopeKey := enterpriseconversation.RunScopeKey(authority, conversationID)
	fence := harness.LeaseFence{Owner: "model-recovery-worker", Token: 3}
	seedHarnessCommitRun(t, fixture.store, scopeKey, runID, fence)
	state, err := harness.NewState(runID)
	if err != nil {
		t.Fatal(err)
	}
	started, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, started)); err != nil {
		t.Fatal(err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: "conversation.model", Kind: enterpriseconversation.ModelEffectModeReply, RunAttempt: 1, Step: -1, Attempt: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	effect := harness.EffectRequest{
		ID: "model-recovery-effect", IdempotencyKey: "model-recovery", Kind: harness.EffectKindModel,
		HandlerKey: "model.recovery.fixture", HandlerVersion: "1", Operation: &operation,
		Input: harnessCommitTestInput(t, "test.model-recovery.input", map[string]any{"request": "frozen"}),
	}
	dispatched, err := fixture.kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 2, Requests: []harness.EffectRequest{effect}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, dispatched)); err != nil {
		t.Fatal(err)
	}
	row := conversationRunRow{
		Run: agentsdk.ConversationRun{ID: string(runID), ConversationID: conversationID, Attempt: 1}, Authority: authority,
		ModelPresent: true, ModelRunAttempt: 1, ModelStep: -1, ModelAttempt: 1,
	}
	settled, err := repository.settledConversationModelAttempt(t.Context(), fixture.store.Database(), row)
	if err != nil || settled {
		t.Fatalf("prepared Model Effect was recoverable in place: settled=%t err=%v", settled, err)
	}
	executing, err := fixture.kernel.Advance(dispatched.Transition.After, harness.EffectsStartedSignal{Sequence: 3, OccurredAt: 3, EffectIDs: []harness.EffectID{effect.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, executing)); err != nil {
		t.Fatal(err)
	}
	result := harnessCommitTestInput(t, "test.model-recovery.result", map[string]any{"content": "durable"})
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
	if err != nil {
		t.Fatal(err)
	}
	finished, err := fixture.kernel.Advance(executing.Transition.After, harness.EffectsSettledSignal{Sequence: 4, OccurredAt: 4, Settlements: []harness.EffectSettlement{{EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, finished)); err != nil {
		t.Fatal(err)
	}
	settled, err = repository.settledConversationModelAttempt(t.Context(), fixture.store.Database(), row)
	if err != nil || !settled {
		t.Fatalf("settled Model Effect receipt was not recoverable: settled=%t err=%v", settled, err)
	}
}

func TestConversationClaimSeparatesUnsettledModelFromSettledReceiptOnPostgreSQL(t *testing.T) {
	for _, scenario := range []struct {
		name             string
		settle           bool
		wantAttemptDelta int
		wantDraft        string
		wantModelPresent bool
	}{
		{name: "unsettled_starts_new_attempt", wantAttemptDelta: 1},
		{name: "settled_preserves_receipt_coordinate", settle: true, wantDraft: "durable partial", wantModelPresent: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "claim-model-" + scenario.name}, authority)
			if err != nil {
				t.Fatal(err)
			}
			run, err := repository.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "claim-model-message-" + scenario.name, Message: "recover model"}, authority)
			if err != nil {
				t.Fatal(err)
			}
			claim, found, err := repository.Claim(t.Context(), authority.RuntimeID, "claim-model-worker-"+scenario.name, time.Minute)
			if err != nil || !found || claim.Run.ID != run.ID {
				t.Fatalf("claim=%+v found=%t err=%v", claim, found, err)
			}
			state, err := harness.NewState(harness.RunID(run.ID))
			if err != nil {
				t.Fatal(err)
			}
			started, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: 1})
			if err != nil {
				t.Fatal(err)
			}
			scopeKey := enterpriseconversation.RunScopeKey(authority, conversation.ID)
			fence := harness.LeaseFence{Owner: claim.Owner, Token: claim.Fence}
			if _, err = repository.harnessCommits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, started)); err != nil {
				t.Fatal(err)
			}
			if err = repository.AppendEvent(t.Context(), claim, "model.generation.started", map[string]any{"step": -1, "attempt": claim.Run.Attempt, "model_attempt": 1, "started_at": time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			if err = repository.AppendDelta(t.Context(), claim, 0, "durable partial"); err != nil {
				t.Fatal(err)
			}
			operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
				Scope: "conversation.model", Kind: enterpriseconversation.ModelEffectModeReply,
				RunAttempt: uint32(claim.Run.Attempt), Step: -1, Attempt: 1,
			})
			if err != nil {
				t.Fatal(err)
			}
			effect := harness.EffectRequest{
				ID: harness.EffectID("claim-model-effect-" + scenario.name), IdempotencyKey: "claim-model-" + scenario.name,
				Kind: harness.EffectKindModel, HandlerKey: "model.claim.fixture", HandlerVersion: "1", Operation: &operation,
				Input: harnessCommitTestInput(t, "test.model-claim.input", map[string]any{"scenario": scenario.name}),
			}
			dispatched, err := fixture.kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: 2, Requests: []harness.EffectRequest{effect}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = repository.harnessCommits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, dispatched)); err != nil {
				t.Fatal(err)
			}
			executing, err := fixture.kernel.Advance(dispatched.Transition.After, harness.EffectsStartedSignal{Sequence: 3, OccurredAt: 3, EffectIDs: []harness.EffectID{effect.ID}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err = repository.harnessCommits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, executing)); err != nil {
				t.Fatal(err)
			}
			if scenario.settle {
				result := harnessCommitTestInput(t, "test.model-claim.result", map[string]any{"scenario": scenario.name})
				receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
				if receiptErr != nil {
					t.Fatal(receiptErr)
				}
				settled, settleErr := fixture.kernel.Advance(executing.Transition.After, harness.EffectsSettledSignal{Sequence: 4, OccurredAt: 4, Settlements: []harness.EffectSettlement{{EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt}}})
				if settleErr != nil {
					t.Fatal(settleErr)
				}
				if _, settleErr = repository.harnessCommits.CommitDecision(t.Context(), harnessCommitTestRequest(scopeKey, fence, settled)); settleErr != nil {
					t.Fatal(settleErr)
				}
			}
			statement, args, err := query.NewUpdateBuilder(fixture.store.Renderer(), agentRunTable).
				Set("lease_expires_at", int64(1)).Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("run_id", run.ID))).Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.store.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
			clock := fixture.store.Renderer().Table(agentRunSchedulerClockTable)
			if _, err = fixture.store.Database().ExecContext(t.Context(), "UPDATE "+clock+" SET last_recovery_at=0 WHERE queue_key=$1", runReadyQueueKey(agentRunKindConversation, authority.RuntimeID)); err != nil {
				t.Fatal(err)
			}
			recovered, found, err := repository.Claim(t.Context(), authority.RuntimeID, "claim-model-recovery-"+scenario.name, time.Minute)
			if err != nil || !found {
				t.Fatalf("recovered=%+v found=%t err=%v", recovered, found, err)
			}
			row, err := repository.runRow(t.Context(), fixture.store.Database(), conversation.ID, run.ID, authority)
			if err != nil {
				t.Fatal(err)
			}
			if recovered.Run.Attempt != claim.Run.Attempt+scenario.wantAttemptDelta || recovered.Run.DraftText != scenario.wantDraft || row.ModelPresent != scenario.wantModelPresent {
				t.Fatalf("recovery projection recovered=%+v model_present=%t", recovered.Run, row.ModelPresent)
			}
		})
	}
}

func enterpriseModelIdentityFixture() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "fixture", Model: "fixture", Fingerprint: "fixture-v1"}
}
