package agent

import (
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

func TestProviderCacheAndCompactionMonitoringUsesPostgreSQLPhysicalFacts(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	repo := newTestConversationStore(t, fixture.store)
	now := time.Now().UTC()
	base := now.Add(-time.Second).UnixMilli()

	state, err := harness.NewState("monitoring-cache-run")
	if err != nil {
		t.Fatal(err)
	}
	fence := harness.LeaseFence{Owner: "monitoring-cache-worker", Token: 1}
	seedHarnessCommitRun(t, fixture.store, "monitoring-cache-scope", state.RunID(), fence)
	started, err := fixture.kernel.Advance(state, harness.StartSignal{Sequence: 1, OccurredAt: base})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest("monitoring-cache-scope", fence, started)); err != nil {
		t.Fatal(err)
	}
	price, err := harness.NewEffectPriceSnapshot(harness.EffectPriceSpec{
		Currency: "USD", InputMicrosPerMillion: 2_000_000, OutputMicrosPerMillion: 4_000_000,
		CacheReadMicrosPerMillion: 500_000, CacheWriteMicrosPerMillion: 3_000_000,
		BasisDigest: harness.NewDigest([]byte("monitoring-price-v1")), UpdatedAtUnixMilli: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	effect := harness.EffectRequest{
		ID: "monitoring-cache-effect", IdempotencyKey: "monitoring-cache-run:model:1",
		Kind: harness.EffectKindModel, HandlerKey: "model", HandlerVersion: "1",
		Price: &price,
		Input: harnessCommitTestInput(t, "test.monitoring.cache", map[string]any{"request": 1}),
	}
	toolEffect := harness.EffectRequest{
		ID: "monitoring-tool-effect", IdempotencyKey: "monitoring-cache-run:tool:1",
		Kind: harness.EffectKindTool, HandlerKey: "tool.fixture", HandlerVersion: "1",
		Input: harnessCommitTestInput(t, "test.monitoring.tool", map[string]any{"request": 1}),
	}
	failedToolEffect := harness.EffectRequest{
		ID: "monitoring-tool-failed-effect", IdempotencyKey: "monitoring-cache-run:tool:2",
		Kind: harness.EffectKindTool, HandlerKey: "tool.fixture", HandlerVersion: "1",
		Input: harnessCommitTestInput(t, "test.monitoring.tool", map[string]any{"request": 2}),
	}
	memoryEffect := harness.EffectRequest{
		ID: "monitoring-memory-effect", IdempotencyKey: "monitoring-cache-run:memory:1",
		Kind: harness.EffectKindMemory, HandlerKey: enterpriseconversation.MemorySnapshotEffectHandlerKey, HandlerVersion: "1",
		Input: harnessCommitTestInput(t, "test.monitoring.memory", map[string]any{"request": 1}),
	}
	dispatched, err := fixture.kernel.Advance(started.Transition.After, harness.DispatchSignal{Sequence: 2, OccurredAt: base + 1, Requests: []harness.EffectRequest{effect, toolEffect, failedToolEffect, memoryEffect}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest("monitoring-cache-scope", fence, dispatched)); err != nil {
		t.Fatal(err)
	}
	executing, err := fixture.kernel.Advance(dispatched.Transition.After, harness.EffectsStartedSignal{Sequence: 3, OccurredAt: base + 2, EffectIDs: []harness.EffectID{effect.ID, toolEffect.ID, failedToolEffect.ID, memoryEffect.ID}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest("monitoring-cache-scope", fence, executing)); err != nil {
		t.Fatal(err)
	}
	usage, err := harness.NewEffectUsage(harness.EffectUsageSpec{ModelAttempts: 1, InputTokens: 100, OutputTokens: 20, CacheReadTokens: 60, CacheWriteTokens: 10, CostMicros: 500})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: harnessCommitTestInput(t, "test.monitoring.cache.result", map[string]any{"ok": true}), Usage: &usage})
	if err != nil {
		t.Fatal(err)
	}
	toolUsage, err := harness.NewEffectUsage(harness.EffectUsageSpec{ToolCalls: 1, CostUnits: 3})
	if err != nil {
		t.Fatal(err)
	}
	toolReceipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: harnessCommitTestInput(t, "test.monitoring.tool.result", map[string]any{"ok": true}), Usage: &toolUsage})
	if err != nil {
		t.Fatal(err)
	}
	memoryReceipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: harnessCommitTestInput(t, "test.monitoring.memory.result", map[string]any{"ok": true})})
	if err != nil {
		t.Fatal(err)
	}
	toolFailure, err := harness.NewEffectFailure(harness.FailureClassTerminal, "tool_fixture_failed")
	if err != nil {
		t.Fatal(err)
	}
	settled, err := fixture.kernel.Advance(executing.Transition.After, harness.EffectsSettledSignal{Sequence: 4, OccurredAt: base + 3, Settlements: []harness.EffectSettlement{
		{EffectID: effect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &receipt},
		{EffectID: toolEffect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &toolReceipt},
		{EffectID: failedToolEffect.ID, Outcome: harness.EffectOutcomeFailed, Failure: &toolFailure},
		{EffectID: memoryEffect.ID, Outcome: harness.EffectOutcomeSucceeded, Receipt: &memoryReceipt},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.CommitDecision(t.Context(), harnessCommitTestRequest("monitoring-cache-scope", fence, settled)); err != nil {
		t.Fatal(err)
	}
	budgetStatement, budgetArgs, err := query.NewUpdateBuilder(fixture.store.Renderer(), agentRunTable).
		Set("harness_mode", "kernel").Set("kernel_status", string(harness.RunStateRetryScheduled)).
		Set("ready_at", base-1).Set("kernel_retry_at", base-1).Set("lease_expires_at", base-1).
		Set("kernel_budget_max_model_attempts", int64(2)).Set("kernel_budget_usage_model_attempts", int64(1)).
		Set("kernel_budget_max_input_tokens", int64(200)).Set("kernel_budget_usage_input_tokens", int64(100)).
		Set("kernel_budget_max_output_tokens", int64(40)).Set("kernel_budget_usage_output_tokens", int64(20)).
		Set("kernel_budget_max_cost_micros", int64(1000)).Set("kernel_budget_usage_cost_micros", int64(500)).
		Set("kernel_budget_max_tool_calls", int64(2)).Set("kernel_budget_usage_tool_calls", int64(1)).
		Set("kernel_budget_max_cost_units", int64(4)).Set("kernel_budget_usage_cost_units", int64(3)).
		Where(query.And(query.Equal("scope_key", "monitoring-cache-scope"), query.Equal("run_id", string(state.RunID())))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), budgetStatement, budgetArgs...); err != nil {
		t.Fatal(err)
	}

	authority := conversationTestAuthority()
	conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "monitoring-compaction-postgres"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "monitoring-compaction-message", Message: "monitor compaction"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repo.Claim(t.Context(), authority.RuntimeID, "monitoring-compaction-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("claim Compaction monitoring run found=%t: %v", found, err)
	}
	memoryFrozenAt := time.Now().UTC()
	if _, frozen, freezeErr := repo.ModelInput(t.Context(), claim, &agentsdk.ConversationModelRequest{
		Purpose: "reply", Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "monitor compaction"}},
		MemoryContext: &agentsdk.MemoryContextSnapshot{
			ID: "monitoring-memory-snapshot", ContentHash: strings.Repeat("a", 64), FrozenAt: memoryFrozenAt,
			Items:    []agentsdk.MemoryContextItem{{ID: "memory-1", Content: "remember this"}},
			Receipts: []agentsdk.MemoryContextReceipt{{MemoryID: "memory-1", Decision: agentsdk.AgentMemoryDecisionSelected}},
		},
	}); freezeErr != nil || !frozen {
		t.Fatalf("freeze PostgreSQL Memory input found=%t: %v", frozen, freezeErr)
	}
	if err = repo.AppendEvent(t.Context(), claim, "context.compacted", map[string]any{
		"attempt": claim.Run.Attempt, "kind": agentsdk.ConversationCompactionKindHistorySummary,
		"from_seq": int64(1), "through_seq": int64(2), "messages": 2, "before_bytes": 1000, "after_bytes": 400,
	}); err != nil {
		t.Fatal(err)
	}
	if invalidErr := repo.AppendEvent(t.Context(), claim, "context.tools_compacted", map[string]any{
		"attempt": claim.Run.Attempt, "kind": agentsdk.ConversationCompactionKindExecutionContext, "step": 0,
		"results": 1, "before_bytes": 800, "after_bytes": 300,
	}); invalidErr == nil {
		t.Fatal("Compaction event without a physical projection version was accepted")
	}
	if err = repo.AppendEvent(t.Context(), claim, "context.tools_compacted", map[string]any{
		"attempt": claim.Run.Attempt, "kind": agentsdk.ConversationCompactionKindExecutionContext, "step": 0, "version": 1,
		"results": 1, "intervals": 1, "before_bytes": 800, "after_bytes": 300,
	}); err != nil {
		t.Fatal(err)
	}
	if err = repo.Finish(t.Context(), claim, agentsdk.ConversationModelResult{Content: "done"}, ""); err != nil {
		t.Fatal(err)
	}

	snapshot, err := repo.AgentMonitoringSnapshot(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Cache.EligibleRequests != 1 || snapshot.Cache.HitRequests != 1 || snapshot.Cache.PricedRequests != 1 || !snapshot.Cache.SavingsKnown || snapshot.Cache.InputTokens != 100 || snapshot.Cache.ReadTokens != 60 || snapshot.Cache.WriteTokens != 10 || snapshot.Cache.CostMicros != 500 || snapshot.Cache.UncachedInputCostMicros != 200 || snapshot.Cache.ActualInputCostMicros != 110 || snapshot.Cache.CacheWriteCostMicros != 30 || snapshot.Cache.NetSavingsMicros != 60 {
		t.Fatalf("PostgreSQL Provider Cache SLI=%+v", snapshot.Cache)
	}
	var physicalPriceDigest string
	var physicalCostPresent bool
	var physicalUncachedCost, physicalActualInputCost, physicalCacheWriteCost, physicalNetSavings int64
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT price_digest,usage_cache_cost_present,usage_uncached_input_cost_micros,usage_actual_input_cost_micros,usage_cache_write_cost_micros,usage_cache_net_savings_micros FROM `+fixture.store.Renderer().Table(harnessRunEffectTable)+` WHERE scope_key=$1 AND run_id=$2 AND effect_id=$3`, "monitoring-cache-scope", string(state.RunID()), string(effect.ID)).Scan(&physicalPriceDigest, &physicalCostPresent, &physicalUncachedCost, &physicalActualInputCost, &physicalCacheWriteCost, &physicalNetSavings); err != nil {
		t.Fatal(err)
	}
	if physicalPriceDigest != string(price.Digest()) || !physicalCostPresent || physicalUncachedCost != 200 || physicalActualInputCost != 110 || physicalCacheWriteCost != 30 || physicalNetSavings != 60 {
		t.Fatalf("physical cache price/cost digest=%q present=%t cost=%d/%d/%d/%d", physicalPriceDigest, physicalCostPresent, physicalUncachedCost, physicalActualInputCost, physicalCacheWriteCost, physicalNetSavings)
	}
	loaded, err := fixture.commits.LoadPreparedEffects(t.Context(), agentRunKindConversation, "monitoring-cache-scope", state.RunID(), []harness.EffectID{effect.ID})
	if err != nil || len(loaded) != 1 || !loaded[0].Prepared.Request().Equal(effect) {
		t.Fatalf("load price-frozen Effect=%+v err=%v", loaded, err)
	}
	priceDriftStatement, priceDriftArgs, err := query.NewUpdateBuilder(fixture.store.Renderer(), harnessRunEffectTable).
		Set("price_digest", string(harness.NewDigest([]byte("tampered-price")))).
		Where(query.Equal("effect_id", string(effect.ID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), priceDriftStatement, priceDriftArgs...); err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.commits.LoadPreparedEffects(t.Context(), agentRunKindConversation, "monitoring-cache-scope", state.RunID(), []harness.EffectID{effect.ID}); err == nil {
		t.Fatal("tampered physical price projection was accepted")
	}
	priceRestoreStatement, priceRestoreArgs, err := query.NewUpdateBuilder(fixture.store.Renderer(), harnessRunEffectTable).
		Set("price_digest", string(price.Digest())).Where(query.Equal("effect_id", string(effect.ID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), priceRestoreStatement, priceRestoreArgs...); err != nil {
		t.Fatal(err)
	}
	if snapshot.Model.Total != 1 || snapshot.Model.Good != 1 || snapshot.Model.Bad != 0 || snapshot.Model.InputTokens != 100 || snapshot.Model.OutputTokens != 20 || snapshot.Model.CostMicros != 500 || snapshot.Model.Execution.P50Milliseconds != 1 {
		t.Fatalf("PostgreSQL Model SLI=%+v", snapshot.Model)
	}
	if snapshot.Tool.Total != 2 || snapshot.Tool.Good != 1 || snapshot.Tool.Bad != 1 || snapshot.Tool.CostUnits != 3 || snapshot.Tool.Execution.Samples != 2 || snapshot.Tool.Execution.P99Milliseconds != 1 {
		t.Fatalf("PostgreSQL Tool SLI=%+v", snapshot.Tool)
	}
	if !snapshot.ModelBudgetConfigured || !snapshot.ModelBudgetKnown || snapshot.ModelBudgetCurrent != .5 || !snapshot.ToolBudgetConfigured || !snapshot.ToolBudgetKnown || snapshot.ToolBudgetCurrent != .75 {
		t.Fatalf("PostgreSQL Harness budgets model=%t/%t/%g tool=%t/%t/%g", snapshot.ModelBudgetConfigured, snapshot.ModelBudgetKnown, snapshot.ModelBudgetCurrent, snapshot.ToolBudgetConfigured, snapshot.ToolBudgetKnown, snapshot.ToolBudgetCurrent)
	}
	if snapshot.ActiveHarnessRuns != 1 || snapshot.ReadyRuns != 1 || snapshot.StaleLeases != 1 || snapshot.RetryScheduledRuns != 1 || snapshot.UnsettledEffects != 0 || snapshot.Effect.UncertainBacklog != 0 {
		t.Fatalf("PostgreSQL runtime-state SLI active=%d ready=%d stale=%d retry=%d unsettled=%d uncertain=%d", snapshot.ActiveHarnessRuns, snapshot.ReadyRuns, snapshot.StaleLeases, snapshot.RetryScheduledRuns, snapshot.UnsettledEffects, snapshot.Effect.UncertainBacklog)
	}
	var physicalEffects, physicalGood, physicalBad int
	var physicalInput, physicalOutput, physicalCost, physicalCostUnits int64
	if err = fixture.store.Database().QueryRowContext(t.Context(), `
		SELECT COUNT(*),
		       COUNT(CASE WHEN status IN ('succeeded','compensated') THEN id END),
		       COUNT(CASE WHEN status IN ('failed','cancelled','compensation_failed') THEN id END),
		       COALESCE(SUM(usage_input_tokens),0), COALESCE(SUM(usage_output_tokens),0),
		       COALESCE(SUM(usage_cost_micros),0), COALESCE(SUM(usage_cost_units),0)
		FROM `+fixture.store.Renderer().Table(harnessRunEffectTable)+` WHERE scope_key=$1 AND run_id=$2`, "monitoring-cache-scope", string(state.RunID())).Scan(
		&physicalEffects, &physicalGood, &physicalBad, &physicalInput, &physicalOutput, &physicalCost, &physicalCostUnits,
	); err != nil {
		t.Fatal(err)
	}
	if snapshot.Effect.Total != physicalEffects || snapshot.Effect.Good != physicalGood || snapshot.Effect.Bad != physicalBad || snapshot.Effect.InputTokens != physicalInput || snapshot.Effect.OutputTokens != physicalOutput || snapshot.Effect.CostMicros != physicalCost || snapshot.Effect.CostUnits != physicalCostUnits {
		t.Fatalf("monitoring/Effect physical drift snapshot=%+v physical=%d/%d/%d/%d/%d/%d/%d", snapshot.Effect, physicalEffects, physicalGood, physicalBad, physicalInput, physicalOutput, physicalCost, physicalCostUnits)
	}
	var dispatchSignals, startedSignals, settledSignals int
	if err = fixture.store.Database().QueryRowContext(t.Context(), `
		SELECT COUNT(CASE WHEN signal_kind=$1 THEN id END),
		       COUNT(CASE WHEN signal_kind=$2 THEN id END),
		       COUNT(CASE WHEN signal_kind=$3 THEN id END)
		FROM `+fixture.store.Renderer().Table(harnessRunJournalTable)+` WHERE scope_key=$4 AND run_id=$5`,
		string(harness.SignalKindDispatch), string(harness.SignalKindEffectsStarted), string(harness.SignalKindEffectsSettled), "monitoring-cache-scope", string(state.RunID()),
	).Scan(&dispatchSignals, &startedSignals, &settledSignals); err != nil {
		t.Fatal(err)
	}
	if dispatchSignals != 1 || startedSignals != 1 || settledSignals != 1 || physicalEffects != 4 {
		t.Fatalf("batch Journal/Effect facts dispatch=%d started=%d settled=%d effects=%d", dispatchSignals, startedSignals, settledSignals, physicalEffects)
	}
	invalidEffectStatement, invalidEffectArgs, err := query.NewUpdateBuilder(fixture.store.Renderer(), harnessRunEffectTable).
		Set("status", "invalid_status").Where(query.Equal("effect_id", string(failedToolEffect.ID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), invalidEffectStatement, invalidEffectArgs...); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.AgentMonitoringSnapshot(t.Context(), time.Now().UTC()); err == nil || !strings.Contains(err.Error(), "Effect SLI aggregate") {
		t.Fatalf("invalid Effect monitoring projection was accepted: %v", err)
	}
	restoreEffectStatement, restoreEffectArgs, err := query.NewUpdateBuilder(fixture.store.Renderer(), harnessRunEffectTable).
		Set("status", string(harness.EffectStateFailed)).Where(query.Equal("effect_id", string(failedToolEffect.ID))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), restoreEffectStatement, restoreEffectArgs...); err != nil {
		t.Fatal(err)
	}
	if snapshot.Memory.Queries != 1 || snapshot.Memory.NonEmpty != 1 || snapshot.Memory.CandidateCount != 1 || snapshot.Memory.SelectedCount != 1 || snapshot.Memory.SelectedBytes != int64(len("remember this")) || snapshot.Memory.Retrieval.Samples != 1 || snapshot.Memory.Retrieval.P50Milliseconds != 1 || snapshot.Memory.Retrieval.P99Milliseconds != 1 {
		t.Fatalf("PostgreSQL Memory SLI=%+v", snapshot.Memory)
	}
	if snapshot.Compaction.Total != 2 || snapshot.Compaction.HistorySummaries != 1 || snapshot.Compaction.ExecutionContexts != 1 || snapshot.Compaction.ToolResultEvents != 1 || snapshot.Compaction.IntervalEvents != 1 || snapshot.Compaction.BeforeBytes != 1800 || snapshot.Compaction.AfterBytes != 700 {
		t.Fatalf("PostgreSQL Compaction SLI=%+v", snapshot.Compaction)
	}
	detail, err := repo.Run(t.Context(), conversation.ID, run.ID, authority)
	if err != nil || len(detail.Compactions) != 2 {
		t.Fatalf("PostgreSQL Compaction Run projection=%+v: %v", detail.Compactions, err)
	}
	statement, args, err := query.NewUpdateBuilder(fixture.store.Renderer(), conversationItemTable).
		Set("compaction_after_bytes", int64(401)).
		Where(query.And(query.Equal("run_id", run.ID), query.Equal("compaction_kind", agentsdk.ConversationCompactionKindHistorySummary))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Run(t.Context(), conversation.ID, run.ID, authority); err == nil || agentErrorCode(err) != "agent.conversation.context_compaction_projection_drift" {
		t.Fatalf("Compaction physical projection drift was not rejected: %v", err)
	}
	invalidBudgetStatement, invalidBudgetArgs, err := query.NewUpdateBuilder(fixture.store.Renderer(), agentRunTable).
		Set("kernel_budget_max_tool_calls", int64(0)).Set("kernel_budget_usage_tool_calls", int64(1)).
		Where(query.And(query.Equal("scope_key", "monitoring-cache-scope"), query.Equal("run_id", string(state.RunID())))).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = fixture.store.Database().ExecContext(t.Context(), invalidBudgetStatement, invalidBudgetArgs...); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.AgentMonitoringSnapshot(t.Context(), time.Now().UTC()); err == nil || !strings.Contains(err.Error(), "consumed a prohibited budget") {
		t.Fatalf("invalid Harness tool budget was accepted: %v", err)
	}
}
