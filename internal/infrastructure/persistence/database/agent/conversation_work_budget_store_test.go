package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationWorkBudgetControlStateIsPhysical(t *testing.T) {
	repo, a, delegation := peerFixtureWithWorkBudget(t, sdk.ConversationWorkBudget{
		MaxInputTokens: 100, MaxOutputTokens: 50, MaxDurationSeconds: 30,
	})
	database := repo.store.Database()
	rows, err := database.QueryContext(t.Context(), `PRAGMA table_info(_agent_conversation_work_budgets)`)
	if err != nil {
		t.Fatal(err)
	}
	columns := map[string]bool{}
	for rows.Next() {
		var sequence, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err = rows.Scan(&sequence, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		columns[name] = true
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"revision", "max_input_tokens", "max_output_tokens", "max_duration_milliseconds",
		"usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds",
		"usage_model_calls", "usage_tool_calls", "usage_model_cost", "usage_cost_known", "delegation_count",
	} {
		if !columns[name] {
			t.Fatalf("physical work budget column %q is missing", name)
		}
	}
	if columns["payload_json"] {
		t.Fatal("Conversation work budget control state remained in payload_json")
	}
	rows, err = database.QueryContext(t.Context(), `PRAGMA table_info(_agent_conversation_work_reservations)`)
	if err != nil {
		t.Fatal(err)
	}
	reservationColumns := map[string]bool{}
	for rows.Next() {
		var sequence, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err = rows.Scan(&sequence, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		reservationColumns[name] = true
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		rows.Close()
		t.Fatal(rowsErr)
	}
	if err = rows.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"effect_id", "step_no", "model_attempt", "fencing_token", "input_token_upper_bound", "max_output_tokens", "max_duration_milliseconds", "counted"} {
		if !reservationColumns[name] {
			t.Fatalf("physical work reservation column %q is missing", name)
		}
	}
	var revision, maxInput, maxOutput, maxDuration int64
	if err = database.QueryRowContext(t.Context(), `SELECT revision,max_input_tokens,max_output_tokens,max_duration_milliseconds FROM _agent_conversation_work_budgets WHERE runtime_id=? AND tenant_id=? AND root_conversation_id=?`, a.RuntimeID, a.TenantID, delegation.RootConversationID).Scan(&revision, &maxInput, &maxOutput, &maxDuration); err != nil {
		t.Fatal(err)
	}
	if revision != 1 || maxInput != 100 || maxOutput != 50 || maxDuration != 30_000 {
		t.Fatalf("physical work budget projection drifted: revision=%d input=%d output=%d duration=%d", revision, maxInput, maxOutput, maxDuration)
	}
}

func TestConversationTaskWorkBatchReadsBudgetAndAllocationAsCollections(t *testing.T) {
	repo, authority, delegation := peerFixtureWithWorkBudget(t, sdk.ConversationWorkBudget{
		MaxInputTokens: 100, MaxOutputTokens: 50, MaxDurationSeconds: 30,
	})
	request := dataaccess.ConversationTaskWorkQuery{DelegationID: delegation.ID, RootConversationID: delegation.RootConversationID, Authority: authority}
	results, err := repo.ConversationTaskWorkBatch(t.Context(), []dataaccess.ConversationTaskWorkQuery{request})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || results[0].Query != request || results[0].Err != nil {
		t.Fatalf("Task work batch result=%+v", results)
	}
	work := results[0].Work
	if work.Budget.MaxInputTokens != 100 || work.Budget.MaxOutputTokens != 50 || work.Budget.MaxDurationSeconds != 30 || work.TotalUsage.StartedAt.IsZero() || work.Allocation.Usage.StartedAt.IsZero() {
		t.Fatalf("Task work batch projection=%+v", work)
	}
}

func TestConversationTaskWorkBatchKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("work_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond).UnixMilli()
			budgets := query.NewInsertBuilder(fixture.store.Renderer(), conversationWorkBudgetTable).Columns(
				"runtime_id", "tenant_id", "root_conversation_id", "revision", "max_input_tokens", "max_output_tokens", "max_duration_milliseconds", "usage_started_at", "updated_at",
			)
			allocations := query.NewInsertBuilder(fixture.store.Renderer(), conversationWorkAllocationTable).Columns(
				"runtime_id", "tenant_id", "root_conversation_id", "delegation_id", "usage_started_at", "updated_at",
			)
			requests := make([]dataaccess.ConversationTaskWorkQuery, size)
			for index := range requests {
				root := fmt.Sprintf("work-root-%03d", index)
				delegation := fmt.Sprintf("work-delegation-%03d", index)
				budgets.Values(authority.RuntimeID, authority.TenantID, root, 1, 100, 50, 30_000, now, now)
				allocations.Values(authority.RuntimeID, authority.TenantID, root, delegation, now, now)
				requests[index] = dataaccess.ConversationTaskWorkQuery{RootConversationID: root, DelegationID: delegation, Authority: authority}
			}
			for _, builder := range []*query.InsertBuilder{budgets, allocations} {
				statement, args, err := builder.Build()
				if err != nil {
					t.Fatal(err)
				}
				if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement, args...); err != nil {
					t.Fatal(err)
				}
			}

			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationTaskWorkBatch(t.Context(), requests)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 2 {
				t.Fatalf("Task work results=%d/%d PostgreSQL statements=%d want=2", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != requests[index] || result.Err != nil || result.Work.Budget.MaxInputTokens != 100 {
					t.Fatalf("Task work result %d changed identity/value: %+v", index, result)
				}
			}
		})
	}
}

func TestConversationWorkBudgetProjectsEffectStartAndSettlementAtomically(t *testing.T) {
	repo, authority, delegation := peerFixtureWithWorkBudget(t, sdk.ConversationWorkBudget{
		MaxInputTokens: 100, MaxOutputTokens: 50, MaxDurationSeconds: 30,
	})
	if _, launched, err := repo.LaunchConversationTaskWithHarness(t.Context(), authority.RuntimeID, backgroundHarnessCompiler{t: t}); err != nil || !launched {
		t.Fatalf("launch delegated Run: launched=%v err=%v", launched, err)
	}
	claim, claimed, err := repo.Claim(t.Context(), authority.RuntimeID, "effect-budget-worker", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim delegated Run: claimed=%v err=%v", claimed, err)
	}
	scope := enterpriseconversation.WorkBudgetProjectionScope{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
		LeaseOwner: claim.Owner, Fence: claim.Fence,
	}
	start := enterpriseconversation.WorkBudgetStartProjection{
		Scope: scope,
		Items: []enterpriseconversation.WorkBudgetStartItem{{
			EffectID: "model-budget-1", Step: 0, ModelAttempt: 1,
			Reservation: enterpriseconversation.ModelWorkBudgetReservation{
				InputTokenUpperBound: 50, MaxOutputTokens: 20, MaxDurationMilliseconds: 5_000,
			},
		}},
	}
	if err = repo.transaction(t.Context(), func(tx *sql.Tx) error {
		return repo.startConversationWorkBudgetEffects(t.Context(), tx, start)
	}); err != nil {
		t.Fatal(err)
	}
	var effectID string
	var modelAttempt int
	var counted bool
	if err = repo.store.Database().QueryRowContext(t.Context(), `SELECT effect_id,model_attempt,counted FROM _agent_conversation_work_reservations WHERE runtime_id=? AND tenant_id=? AND root_conversation_id=?`, authority.RuntimeID, authority.TenantID, delegation.RootConversationID).Scan(&effectID, &modelAttempt, &counted); err != nil {
		t.Fatal(err)
	}
	if effectID != "model-budget-1" || modelAttempt != 1 || !counted {
		t.Fatalf("physical Effect reservation drifted: effect=%q attempt=%d counted=%v", effectID, modelAttempt, counted)
	}
	// Recreate the repository to prove that no process-local counter or
	// Observer cache participates in hard-budget settlement.
	repo = newTestConversationStore(t, repo.store)
	recovered, found, err := repo.readConversationWorkLedger(t.Context(), repo.store.Database(), delegation.RootConversationID, authority)
	if err != nil || !found || len(recovered.Reservations) != 1 || recovered.Usage.ModelCalls != 1 {
		t.Fatalf("recovered work ledger=%+v found=%v err=%v", recovered, found, err)
	}
	usage, err := harness.NewEffectUsage(harness.EffectUsageSpec{
		Steps: 1, ModelAttempts: 1, InputTokens: 120, OutputTokens: 10, DurationMilliseconds: 3,
	})
	if err != nil {
		t.Fatal(err)
	}
	settle := enterpriseconversation.WorkBudgetSettleProjection{
		Scope: scope,
		Items: []enterpriseconversation.WorkBudgetSettleItem{{
			EffectID: "model-budget-1", Step: 0, ModelAttempt: 1, Outcome: harness.EffectOutcomeSucceeded,
			Usage: usage, ReceiptPresent: true, InputTokensKnown: true, OutputTokensKnown: true,
		}},
	}
	if err = repo.transaction(t.Context(), func(tx *sql.Tx) error {
		return repo.settleConversationWorkBudgetEffects(t.Context(), tx, settle)
	}); err != nil {
		t.Fatal(err)
	}
	_, total, err := repo.ConversationWorkBudget(t.Context(), delegation.ID, authority)
	if err != nil || total.InputTokens != 120 || total.OutputTokens != 10 || total.DurationMilliseconds != 3 || total.ModelCalls != 1 {
		t.Fatalf("settled Effect usage=%+v err=%v", total, err)
	}
	start.Items[0].EffectID = "model-budget-2"
	start.Items[0].Step = 1
	start.Items[0].ModelAttempt = 2
	err = repo.transaction(t.Context(), func(tx *sql.Tx) error {
		return repo.startConversationWorkBudgetEffects(t.Context(), tx, start)
	})
	requireConversationCode(t, err, "work_budget_exhausted")
}

func peerFixtureWithWorkBudget(t *testing.T, budget sdk.ConversationWorkBudget) (*ConversationStore, sdk.ConversationAuthority, sdk.ConversationDelegation) {
	t.Helper()
	store, _ := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	a := conversationTestAuthority()
	peer, err := repo.WriteConversationAgent(t.Context(), "", sdk.ConversationAgentWrite{ClientID: "budget-receiver", Name: "Budget reviewer", Instructions: "Review", ModelKey: "default", Enabled: true, MaxConcurrent: 1}, a)
	if err != nil {
		t.Fatal(err)
	}
	c, err := repo.Create(t.Context(), sdk.ConversationCreate{ClientID: "budget-source"}, a)
	if err != nil {
		t.Fatal(err)
	}
	brief := sdk.ConversationTaskBrief{Version: 1, Goal: "Bound the whole review", Deliverable: "Findings", CompletionConditions: []string{"Check totals"}}
	taskBudget := sdk.ConversationTaskBudget{MaxSteps: 6, MaxToolCalls: 6, MaxOutputBytes: 2048, TimeoutSeconds: 60}
	in := persistence.ConversationDelegationAdmission{Request: sdk.ConversationDelegationCreate{ClientID: "budget-delegation", ConversationID: c.ID, AgentID: peer.ID, Purpose: "Bounded review", Brief: brief, Budget: taskBudget, WorkBudget: &budget}, FromAgentID: "default", SourceAgent: sdk.ConversationAgentSnapshot{ID: "default"}, Agent: sdk.ConversationAgentSnapshot{ID: peer.ID, Revision: peer.Revision}, Task: sdk.ConversationTask{Goal: brief.Goal, SourceConversationID: c.ID, Budget: taskBudget}}
	d, err := repo.CreateConversationDelegation(t.Context(), in, a)
	if err != nil {
		t.Fatal(err)
	}
	return repo, a, d
}

func projectConversationWorkStart(ctx context.Context, repo *ConversationStore, claim persistence.ConversationClaim, effectID harness.EffectID, step, modelAttempt int, reservation persistence.ConversationWorkStepReservation) error {
	projection := enterpriseconversation.WorkBudgetStartProjection{
		Scope: enterpriseconversation.WorkBudgetProjectionScope{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
			LeaseOwner: claim.Owner, Fence: claim.Fence,
		},
		Items: []enterpriseconversation.WorkBudgetStartItem{{
			EffectID: effectID, Step: step, ModelAttempt: modelAttempt,
			Reservation: enterpriseconversation.ModelWorkBudgetReservation{
				InputTokenUpperBound: reservation.InputTokenUpperBound, MaxOutputTokens: reservation.MaxOutputTokens,
				MaxDurationMilliseconds: reservation.MaxDurationMilliseconds, Price: reservation.Price,
			},
		}},
	}
	if !projection.Valid() {
		return errors.New("test work-budget start projection is invalid")
	}
	return repo.transaction(ctx, func(tx *sql.Tx) error {
		return repo.startConversationWorkBudgetEffects(ctx, tx, projection)
	})
}

func projectConversationWorkSettlement(ctx context.Context, repo *ConversationStore, claim persistence.ConversationClaim, item enterpriseconversation.WorkBudgetSettleItem) error {
	projection := enterpriseconversation.WorkBudgetSettleProjection{
		Scope: enterpriseconversation.WorkBudgetProjectionScope{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
			LeaseOwner: claim.Owner, Fence: claim.Fence,
		},
		Items: []enterpriseconversation.WorkBudgetSettleItem{item},
	}
	if !projection.Valid() {
		return errors.New("test work-budget settlement projection is invalid")
	}
	return repo.transaction(ctx, func(tx *sql.Tx) error {
		return repo.settleConversationWorkBudgetEffects(ctx, tx, projection)
	})
}

func TestConversationWorkBudgetIsInheritedReservedAndSettledAcrossAgents(t *testing.T) {
	limit := 0.01
	budget := sdk.ConversationWorkBudget{MaxInputTokens: 150, MaxOutputTokens: 80, MaxDurationSeconds: 20, MaxModelCost: &limit, Currency: "CNY"}
	repo, a, root := peerFixtureWithWorkBudget(t, budget)
	other := dependentPeer(t, repo, a, root, "budget-sibling")
	if other.WorkBudget == nil || conversationHash(*other.WorkBudget) != conversationHash(budget) {
		t.Fatalf("whole-work budget not inherited: %+v", other.WorkBudget)
	}

	changed := budget
	changed.MaxInputTokens++
	peer, err := repo.WriteConversationAgent(t.Context(), "", sdk.ConversationAgentWrite{ClientID: "changed-budget-peer", Name: "Changed budget", Instructions: "Review", ModelKey: "default", Enabled: true, MaxConcurrent: 1}, a)
	if err != nil {
		t.Fatal(err)
	}
	brief := sdk.ConversationTaskBrief{Version: 1, Goal: "Try another allowance", Deliverable: "Findings", CompletionConditions: []string{"Check"}}
	_, err = repo.CreateConversationDelegation(t.Context(), persistence.ConversationDelegationAdmission{Request: sdk.ConversationDelegationCreate{ClientID: "changed-budget", ConversationID: root.SourceConversationID, AgentID: peer.ID, Purpose: "Changed budget", Brief: brief, WorkBudget: &changed}, FromAgentID: root.FromAgentID, SourceAgent: *root.SourceAgent, Agent: sdk.ConversationAgentSnapshot{ID: peer.ID, Revision: peer.Revision}, Task: sdk.ConversationTask{Goal: brief.Goal, SourceConversationID: root.SourceConversationID, Budget: root.Budget}}, a)
	requireConversationCode(t, err, "work_budget_changed")

	claims := make([]persistence.ConversationClaim, 0, 2)
	for range 2 {
		if _, ok, launchErr := repo.LaunchConversationTaskWithHarness(t.Context(), a.RuntimeID, backgroundHarnessCompiler{t: t}); launchErr != nil || !ok {
			t.Fatalf("launch: %v %v", ok, launchErr)
		}
		claim, ok, claimErr := repo.Claim(t.Context(), a.RuntimeID, "budget-worker", time.Minute)
		if claimErr != nil || !ok {
			t.Fatalf("claim: %v %v", ok, claimErr)
		}
		input := executionStoreInput()
		if _, _, stepErr := repo.ExecutionStep(t.Context(), claim, 0, &input); stepErr != nil {
			t.Fatal(stepErr)
		}
		claims = append(claims, claim)
	}
	price := &sdk.ConversationModelPrice{Currency: "CNY", InputPerMillion: 10, OutputPerMillion: 20, UpdatedAt: time.Now().UTC()}
	first := persistence.ConversationWorkStepReservation{InputTokenUpperBound: 100, MaxOutputTokens: 50, MaxDurationMilliseconds: 5000, Price: price}
	if err = projectConversationWorkStart(t.Context(), repo, claims[0], "model-first", 0, 1, first); err != nil {
		t.Fatal(err)
	}
	second := persistence.ConversationWorkStepReservation{InputTokenUpperBound: 60, MaxOutputTokens: 40, MaxDurationMilliseconds: 5000, Price: price}
	err = projectConversationWorkStart(t.Context(), repo, claims[1], "model-second", 0, 1, second)
	requireConversationCode(t, err, "work_budget_exhausted")
	result := sdk.ConversationStepResult{FinishReason: "stop", Message: sdk.ConversationStepMessage{Role: "assistant", Content: "bounded"}, Usage: map[string]any{"input_tokens": 40, "output_tokens": 10}}
	settledUsage, usageErr := harness.NewEffectUsage(harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1, InputTokens: 40, OutputTokens: 10, DurationMilliseconds: 1})
	if usageErr != nil {
		t.Fatal(usageErr)
	}
	err = projectConversationWorkSettlement(t.Context(), repo, claims[0], enterpriseconversation.WorkBudgetSettleItem{
		EffectID: "model-first", Step: 0, ModelAttempt: 1, Outcome: harness.EffectOutcomeSucceeded,
		Usage: settledUsage, ReceiptPresent: true, InputTokensKnown: true, OutputTokensKnown: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.CompleteExecutionStep(t.Context(), claims[0], 0, result); err != nil {
		t.Fatal(err)
	}
	_, usage, err := repo.ConversationWorkBudget(t.Context(), other.ID, a)
	if err != nil || usage.InputTokens != 40 || usage.OutputTokens != 10 || usage.ModelCalls != 1 || !usage.CostKnown || math.Abs(usage.ModelCost-0.0006) > 1e-12 {
		t.Fatalf("actual shared usage not settled: %+v %v", usage, err)
	}
	if err = projectConversationWorkStart(t.Context(), repo, claims[1], "model-second", 0, 1, second); err != nil {
		t.Fatal(err)
	}
	failedUsage, usageErr := harness.NewEffectUsage(harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1, DurationMilliseconds: 1})
	if usageErr != nil {
		t.Fatal(usageErr)
	}
	if err = projectConversationWorkSettlement(t.Context(), repo, claims[1], enterpriseconversation.WorkBudgetSettleItem{
		EffectID: "model-second", Step: 0, ModelAttempt: 1, Outcome: harness.EffectOutcomeFailed, Usage: failedUsage,
	}); err != nil {
		t.Fatal(err)
	}
	err = projectConversationWorkStart(t.Context(), repo, claims[1], "model-third", 1, 2, persistence.ConversationWorkStepReservation{InputTokenUpperBound: 111, MaxOutputTokens: 1, MaxDurationMilliseconds: 1, Price: price})
	requireConversationCode(t, err, "work_budget_exhausted")
}

func TestConversationWorkBudgetSerializesConcurrentReservationsAcrossAgents(t *testing.T) {
	budget := sdk.ConversationWorkBudget{MaxInputTokens: 100, MaxOutputTokens: 20, MaxDurationSeconds: 20}
	repo, a, root := peerFixtureWithWorkBudget(t, budget)
	_ = dependentPeer(t, repo, a, root, "concurrent-budget-sibling")

	claims := make([]persistence.ConversationClaim, 0, 2)
	for range 2 {
		if _, ok, err := repo.LaunchConversationTaskWithHarness(t.Context(), a.RuntimeID, backgroundHarnessCompiler{t: t}); err != nil || !ok {
			t.Fatalf("launch: %v %v", ok, err)
		}
		claim, ok, err := repo.Claim(t.Context(), a.RuntimeID, "concurrent-budget-worker", time.Minute)
		if err != nil || !ok {
			t.Fatalf("claim: %v %v", ok, err)
		}
		input := executionStoreInput()
		if _, _, err = repo.ExecutionStep(t.Context(), claim, 0, &input); err != nil {
			t.Fatal(err)
		}
		claims = append(claims, claim)
	}

	start := make(chan struct{})
	ctx := t.Context()
	errs := make([]error, len(claims))
	var wg sync.WaitGroup
	for i, claim := range claims {
		wg.Add(1)
		go func(index int, current persistence.ConversationClaim) {
			defer wg.Done()
			<-start
			errs[index] = projectConversationWorkStart(ctx, repo, current, harness.EffectID(fmt.Sprintf("model-concurrent-%d", index)), 0, 1, persistence.ConversationWorkStepReservation{InputTokenUpperBound: 70, MaxOutputTokens: 10, MaxDurationMilliseconds: 5000})
		}(i, claim)
	}
	close(start)
	wg.Wait()

	succeeded, exhausted := 0, 0
	for _, err := range errs {
		if err == nil {
			succeeded++
			continue
		}
		var sdkErr *sdk.Error
		if errors.As(err, &sdkErr) && sdkErr.Code == "agent.conversation.work_budget_exhausted" {
			exhausted++
			continue
		}
		t.Fatalf("unexpected concurrent reservation error: %v", err)
	}
	if succeeded != 1 || exhausted != 1 {
		t.Fatalf("concurrent reservation outcomes: success=%d exhausted=%d errors=%v", succeeded, exhausted, errs)
	}
}

func TestConversationWorkAllocationCountsCallsAndRepeatedArgumentsWithoutReset(t *testing.T) {
	budget := sdk.ConversationWorkBudget{MaxInputTokens: 1000, MaxOutputTokens: 1000, MaxDurationSeconds: 60}
	repo, a, d := peerFixtureWithWorkBudget(t, budget)
	if _, ok, err := repo.LaunchConversationTaskWithHarness(t.Context(), a.RuntimeID, backgroundHarnessCompiler{t: t}); err != nil || !ok {
		t.Fatalf("launch: %v %v", ok, err)
	}
	claim, ok, err := repo.Claim(t.Context(), a.RuntimeID, "diagnostic-worker", time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	toolCalls := []sdk.ConversationToolCall{{ID: "read", Name: "lookup", Arguments: `{"query":"same"}`}}
	settledUsage, usageErr := harness.NewEffectUsage(harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1, InputTokens: 10, OutputTokens: 2, DurationMilliseconds: 1})
	if usageErr != nil {
		t.Fatal(usageErr)
	}
	for step := 0; step < 3; step++ {
		reservation := persistence.ConversationWorkStepReservation{InputTokenUpperBound: 20, MaxOutputTokens: 5, MaxDurationMilliseconds: 5000}
		effectID := harness.EffectID(fmt.Sprintf("model-allocation-%d", step))
		if err = projectConversationWorkStart(t.Context(), repo, claim, effectID, step, step+1, reservation); err != nil {
			t.Fatal(err)
		}
		if err = projectConversationWorkSettlement(t.Context(), repo, claim, enterpriseconversation.WorkBudgetSettleItem{
			EffectID: effectID, Step: step, ModelAttempt: step + 1, Outcome: harness.EffectOutcomeSucceeded,
			Usage: settledUsage, ReceiptPresent: true, InputTokensKnown: true, OutputTokensKnown: true, ToolCalls: toolCalls,
		}); err != nil {
			t.Fatal(err)
		}
	}
	failure := persistence.ConversationWorkStepReservation{InputTokenUpperBound: 20, MaxOutputTokens: 5, MaxDurationMilliseconds: 5000}
	if err = projectConversationWorkStart(t.Context(), repo, claim, "model-allocation-failure", 3, 4, failure); err != nil {
		t.Fatal(err)
	}
	failedUsage, usageErr := harness.NewEffectUsage(harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1, DurationMilliseconds: 1})
	if usageErr != nil {
		t.Fatal(usageErr)
	}
	if err = projectConversationWorkSettlement(t.Context(), repo, claim, enterpriseconversation.WorkBudgetSettleItem{
		EffectID: "model-allocation-failure", Step: 3, ModelAttempt: 4, Outcome: harness.EffectOutcomeFailed, Usage: failedUsage,
	}); err != nil {
		t.Fatal(err)
	}
	allocation, err := repo.ConversationWorkAllocation(t.Context(), d.ID, a)
	if err != nil || allocation.Usage.ModelCalls != 4 || allocation.Usage.ToolCalls != 3 || allocation.Usage.InputTokens != 50 || allocation.Usage.OutputTokens != 11 || allocation.Usage.CostKnown || allocation.Usage.DurationMilliseconds < 4 || allocation.RepeatedToolCalls != 2 {
		t.Fatalf("delegation allocation=%+v err=%v", allocation, err)
	}
	if err = repo.Finish(t.Context(), claim, sdk.ConversationModelResult{Content: "partial diagnostic result"}, ""); err != nil {
		t.Fatal(err)
	}
	d = currentPeer(t, repo, a, d.ID)
	transfer := transferAdmission(t, repo, a, d, "diagnostic-replacement")
	next, err := repo.TransferConversationDelegation(t.Context(), d.ID, transfer, a)
	if err != nil {
		t.Fatal(err)
	}
	afterTransfer, err := repo.ConversationWorkAllocation(t.Context(), next.ID, a)
	if err != nil || conversationHash(afterTransfer) != conversationHash(allocation) {
		t.Fatalf("transfer reset work allocation: before=%+v after=%+v err=%v", allocation, afterTransfer, err)
	}
	_, total, err := repo.ConversationWorkBudget(t.Context(), d.ID, a)
	if err != nil || total.ModelCalls != 4 || total.ToolCalls != 3 || total.InputTokens != 50 || total.OutputTokens != 11 || total.CostKnown {
		t.Fatalf("work aggregate=%+v err=%v", total, err)
	}
}

func TestConversationWorkDelegationLimitIsSharedAcrossTenantUsers(t *testing.T) {
	repo, a, d := peerFixture(t)
	other := a
	other.UserID = "another-collaborator"
	for i := 1; i < 32; i++ {
		err := repo.transaction(t.Context(), func(tx *sql.Tx) error {
			if err := repo.lockConversationTenantCapacity(t.Context(), tx, other); err != nil {
				return err
			}
			_, _, err := repo.admitConversationWorkBudget(t.Context(), tx, d.RootConversationID, nil, other)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	err := repo.transaction(t.Context(), func(tx *sql.Tx) error {
		if err := repo.lockConversationTenantCapacity(t.Context(), tx, a); err != nil {
			return err
		}
		_, _, err := repo.admitConversationWorkBudget(t.Context(), tx, d.RootConversationID, nil, a)
		return err
	})
	requireConversationCode(t, err, "delegation_limit")
}
