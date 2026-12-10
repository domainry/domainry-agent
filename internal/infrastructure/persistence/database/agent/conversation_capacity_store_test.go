package agent

import (
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationReadyQueuePersistsTenantAndUserFairness(t *testing.T) {
	t.Run("tenant", func(t *testing.T) {
		store, _ := openAgentStore(t)
		repo := newTestConversationStore(t, store)
		if err := repo.ConfigureConversationExecutionLimits(agentsdk.ConversationExecutionLimits{MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 4, MaxRunningPerTenant: 4}); err != nil {
			t.Fatal(err)
		}
		a := conversationTestAuthority()
		b := a
		b.TenantID = "fair-tenant-b"
		enqueue := func(client string, authority agentsdk.ConversationAuthority) agentsdk.ConversationRun {
			conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: client}, authority)
			if err != nil {
				t.Fatal(err)
			}
			run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: client + "-message", Message: "fair work"}, authority)
			if err != nil {
				t.Fatal(err)
			}
			return run
		}
		firstA := enqueue("fair-a-one", a)
		time.Sleep(2 * time.Millisecond)
		secondA := enqueue("fair-a-two", a)
		time.Sleep(2 * time.Millisecond)
		firstB := enqueue("fair-b-one", b)
		secondB := enqueue("fair-b-two", b)
		remainingB := map[string]bool{firstB.ID: true, secondB.ID: true}
		first, found, err := repo.Claim(t.Context(), a.RuntimeID, "fair-worker-one", time.Minute)
		if err != nil || !found || first.Run.ID != firstA.ID {
			t.Fatalf("first tenant claim=%+v found=%v err=%v", first, found, err)
		}
		second, found, err := repo.Claim(t.Context(), a.RuntimeID, "fair-worker-two", time.Minute)
		if err != nil || !found || second.Authority.TenantID != b.TenantID || !remainingB[second.Run.ID] {
			t.Fatalf("second tenant claim=%+v found=%v err=%v", second, found, err)
		}
		delete(remainingB, second.Run.ID)
		third, found, err := repo.Claim(t.Context(), a.RuntimeID, "fair-worker-three", time.Minute)
		if err != nil || !found || third.Run.ID != secondA.ID {
			t.Fatalf("third tenant claim=%+v found=%v err=%v", third, found, err)
		}
		fourth, found, err := repo.Claim(t.Context(), a.RuntimeID, "fair-worker-four", time.Minute)
		if err != nil || !found || fourth.Authority.TenantID != b.TenantID || !remainingB[fourth.Run.ID] {
			t.Fatalf("fourth tenant claim=%+v found=%v err=%v", fourth, found, err)
		}
	})

	t.Run("user", func(t *testing.T) {
		store, _ := openAgentStore(t)
		repo := newTestConversationStore(t, store)
		if err := repo.ConfigureConversationExecutionLimits(agentsdk.ConversationExecutionLimits{MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 4, MaxRunningPerTenant: 4}); err != nil {
			t.Fatal(err)
		}
		a := conversationTestAuthority()
		b := a
		b.UserID = "fair-user-b"
		enqueue := func(client string, authority agentsdk.ConversationAuthority) agentsdk.ConversationRun {
			conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: client}, authority)
			if err != nil {
				t.Fatal(err)
			}
			run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: client + "-message", Message: "fair work"}, authority)
			if err != nil {
				t.Fatal(err)
			}
			return run
		}
		firstA := enqueue("fair-user-a-one", a)
		time.Sleep(2 * time.Millisecond)
		_ = enqueue("fair-user-a-two", a)
		time.Sleep(2 * time.Millisecond)
		firstB := enqueue("fair-user-b-one", b)
		first, found, err := repo.Claim(t.Context(), a.RuntimeID, "fair-user-worker-one", time.Minute)
		if err != nil || !found || first.Run.ID != firstA.ID {
			t.Fatalf("first user claim=%+v found=%v err=%v", first, found, err)
		}
		second, found, err := repo.Claim(t.Context(), a.RuntimeID, "fair-user-worker-two", time.Minute)
		if err != nil || !found || second.Run.ID != firstB.ID {
			t.Fatalf("second user claim=%+v found=%v err=%v", second, found, err)
		}
	})
}

func TestConversationReadyQueueFairnessDoesNotRewriteUnrelatedLiveLeases(t *testing.T) {
	store, database := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	enqueue := func(client string) agentsdk.ConversationRun {
		conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: client}, authority)
		if err != nil {
			t.Fatal(err)
		}
		run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: client + "-message", Message: "fair work"}, authority)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	firstRun := enqueue("fair-live-one")
	secondRun := enqueue("fair-live-two")
	thirdRun := enqueue("fair-live-three")
	allRunIDs := map[string]bool{firstRun.ID: true, secondRun.ID: true, thirdRun.ID: true}
	readTurns := func() map[string]int64 {
		t.Helper()
		turns := map[string]int64{}
		rows, err := database.QueryContext(t.Context(), `SELECT run_id, tenant_turn_seq FROM _agent_runs WHERE run_kind='conversation' AND run_id IN (?,?,?)`, firstRun.ID, secondRun.ID, thirdRun.ID)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var runID string
			var turn int64
			if err = rows.Scan(&runID, &turn); err != nil {
				t.Fatal(err)
			}
			turns[runID] = turn
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		return turns
	}

	first, found, err := repo.Claim(t.Context(), authority.RuntimeID, "fair-live-worker-one", time.Minute)
	if err != nil || !found || !allRunIDs[first.Run.ID] {
		t.Fatalf("first claim=%+v found=%v err=%v", first, found, err)
	}
	beforeSecondClaim := readTurns()
	second, found, err := repo.Claim(t.Context(), authority.RuntimeID, "fair-live-worker-two", time.Minute)
	if err != nil || !found || !allRunIDs[second.Run.ID] || second.Run.ID == first.Run.ID {
		t.Fatalf("second claim=%+v found=%v err=%v", second, found, err)
	}
	remainingRunID := ""
	for runID := range allRunIDs {
		if runID != first.Run.ID && runID != second.Run.ID {
			remainingRunID = runID
			break
		}
	}

	turns := readTurns()
	if turns[firstRun.ID] == 0 || turns[secondRun.ID] == 0 || turns[thirdRun.ID] == 0 {
		t.Fatalf("missing persisted fairness turns: %v", turns)
	}
	if turns[first.Run.ID] != beforeSecondClaim[first.Run.ID] {
		t.Fatalf("second claim rewrote unrelated live lease: before=%v after=%v", beforeSecondClaim, turns)
	}
	if turns[second.Run.ID] != turns[remainingRunID] {
		t.Fatalf("second claim did not advance selected tenant queue: %v", turns)
	}
}

func TestConversationReadyQueueAgingPreventsPriorityStarvation(t *testing.T) {
	store, database := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	a := conversationTestAuthority()
	b := a
	b.TenantID = "aging-tenant-b"
	enqueue := func(client string, authority agentsdk.ConversationAuthority) agentsdk.ConversationRun {
		conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: client}, authority)
		if err != nil {
			t.Fatal(err)
		}
		run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: client + "-message", Message: "priority work"}, authority)
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	low := enqueue("aging-low", a)
	high := enqueue("aging-high", b)
	now := time.Now().UTC()
	old := now.Add(-2 * runPriorityAgingInterval).UnixMilli()
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET priority=0, priority_aged_at=?, created_at=? WHERE run_kind='conversation' AND run_id=?`, old, old, low.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET priority=1, priority_aged_at=?, created_at=? WHERE run_kind='conversation' AND run_id=?`, now.UnixMilli(), now.UnixMilli(), high.ID); err != nil {
		t.Fatal(err)
	}
	tx, err := database.BeginTx(t.Context(), &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		t.Fatal(err)
	}
	candidate, found, err := repo.selectConversationClaimCandidate(t.Context(), tx, a.RuntimeID, now)
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if !found || candidate.runID != low.ID {
		_ = tx.Rollback()
		t.Fatalf("aged candidate=%+v found=%v", candidate, found)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
}

func TestConversationCapacityAdmissionIsAtomicAndWorkerSkipsSaturatedTenant(t *testing.T) {
	store, database := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	limits := agentsdk.ConversationExecutionLimits{MaxQueuedPerUser: 1, MaxQueuedPerTenant: 2, MaxRunningPerUser: 1, MaxRunningPerTenant: 1}
	if err := repo.ConfigureConversationExecutionLimits(limits); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	a := conversationTestAuthority()
	b := a
	b.UserID = "user-b"
	c := a
	c.UserID = "user-c"
	otherTenant := a
	otherTenant.TenantID = "tenant-b"
	create := func(client string, authority agentsdk.ConversationAuthority) agentsdk.Conversation {
		conversation, err := repo.Create(ctx, agentsdk.ConversationCreate{ClientID: client}, authority)
		if err != nil {
			t.Fatal(err)
		}
		return conversation
	}
	a1, a2 := create("a-one", a), create("a-two", a)
	b1, c1 := create("b-one", b), create("c-one", c)
	other := create("other-tenant", otherTenant)

	type enqueueResult struct {
		run agentsdk.ConversationRun
		err error
	}
	results := make(chan enqueueResult, 2)
	var wg sync.WaitGroup
	for index, conversation := range []agentsdk.Conversation{a1, a2} {
		wg.Add(1)
		go func(index int, conversation agentsdk.Conversation) {
			defer wg.Done()
			run, err := repo.Enqueue(ctx, conversation.ID, agentsdk.ConversationSend{ClientMessageID: "message-" + string(rune('a'+index)), Message: "queued"}, a)
			results <- enqueueResult{run: run, err: err}
		}(index, conversation)
	}
	wg.Wait()
	close(results)
	accepted := agentsdk.ConversationRun{}
	rejected := 0
	for result := range results {
		if result.err == nil {
			accepted = result.run
			continue
		}
		var coded *agentsdk.Error
		if !errors.As(result.err, &coded) || coded.Code != "agent.conversation.user_queue_full" {
			t.Fatalf("unexpected concurrent admission error: %v", result.err)
		}
		rejected++
	}
	if accepted.ID == "" || rejected != 1 {
		t.Fatalf("atomic admission accepted=%+v rejected=%d", accepted, rejected)
	}
	bRun, err := repo.Enqueue(ctx, b1.ID, agentsdk.ConversationSend{ClientMessageID: "message-b", Message: "queued"}, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Enqueue(ctx, c1.ID, agentsdk.ConversationSend{ClientMessageID: "message-c", Message: "tenant full"}, c); err == nil {
		t.Fatal("tenant queue limit was not enforced")
	} else {
		var coded *agentsdk.Error
		if !errors.As(err, &coded) || coded.Code != "agent.conversation.tenant_queue_full" {
			t.Fatalf("tenant admission error=%v", err)
		}
	}
	// Claim order is persisted at millisecond precision. Put the independent
	// tenant in the next ordering bucket so the test exercises skip logic.
	time.Sleep(2 * time.Millisecond)
	otherRun, err := repo.Enqueue(ctx, other.ID, agentsdk.ConversationSend{ClientMessageID: "message-other", Message: "independent"}, otherTenant)
	if err != nil {
		t.Fatal(err)
	}
	capacity, err := repo.ConversationExecutionCapacity(ctx, a)
	if err != nil || capacity.UserQueued != 1 || capacity.TenantQueued != 2 || capacity.UserRunning != 0 || capacity.TenantRunning != 0 {
		t.Fatalf("capacity=%+v err=%v", capacity, err)
	}

	first, found, err := repo.Claim(ctx, a.RuntimeID, "worker-one", time.Minute)
	if err != nil || !found || first.Run.ID != accepted.ID && first.Run.ID != bRun.ID {
		t.Fatalf("first claim=%+v found=%v err=%v", first, found, err)
	}
	saturatedRunID := bRun.ID
	if first.Run.ID == bRun.ID {
		saturatedRunID = accepted.ID
	}
	var saturatedPayload []byte
	if err = database.QueryRowContext(ctx, `SELECT payload_json FROM _agent_runs WHERE run_kind='conversation' AND run_id=?`, saturatedRunID).Scan(&saturatedPayload); err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(ctx, `UPDATE _agent_runs SET payload_json='{"broken":' WHERE run_kind='conversation' AND run_id=?`, saturatedRunID); err != nil {
		t.Fatal(err)
	}
	second, found, err := repo.Claim(ctx, a.RuntimeID, "worker-two", time.Minute)
	if err != nil || !found || second.Run.ID != otherRun.ID {
		t.Fatalf("worker did not skip saturated tenant: claim=%+v found=%v err=%v", second, found, err)
	}
	if _, err = database.ExecContext(ctx, `UPDATE _agent_runs SET payload_json=? WHERE run_kind='conversation' AND run_id=?`, saturatedPayload, saturatedRunID); err != nil {
		t.Fatal(err)
	}
	if err = repo.Finish(ctx, first, agentsdk.ConversationModelResult{Content: "done"}, ""); err != nil {
		t.Fatal(err)
	}
	third, found, err := repo.Claim(ctx, a.RuntimeID, "worker-three", time.Minute)
	remaining := bRun.ID
	if first.Run.ID == bRun.ID {
		remaining = accepted.ID
	}
	if err != nil || !found || third.Run.ID != remaining {
		t.Fatalf("tenant slot was not released: claim=%+v found=%v err=%v", third, found, err)
	}
}

func TestScheduledTaskBacklogSharesCapacityAndReplaySurvivesFullQueue(t *testing.T) {
	store, _ := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	if err := repo.ConfigureConversationExecutionLimits(agentsdk.ConversationExecutionLimits{MaxQueuedPerUser: 1, MaxQueuedPerTenant: 1, MaxRunningPerUser: 1, MaxRunningPerTenant: 1}); err != nil {
		t.Fatal(err)
	}
	a := conversationTestAuthority()
	conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "scheduled-capacity"}, a)
	if err != nil {
		t.Fatal(err)
	}
	request := agentsdk.ScheduledConversationTaskRequest{
		ContractVersion: agentsdk.ScheduledConversationTaskContractVersion, PlanID: "plan", SchedulerRunID: "scheduler-one", IdempotencyKey: "one",
		ScheduledFor: time.Now().UTC().Truncate(time.Millisecond), Authority: a, ConversationID: conversation.ID,
		Input: agentsdk.ConversationTaskStart{Goal: "one", Budget: agentsdk.ConversationTaskBudget{MaxSteps: 1, MaxToolCalls: 1, MaxOutputBytes: 256, TimeoutSeconds: 30}},
	}
	prepared := agentsdk.ConversationTask{Goal: request.Input.Goal, Budget: request.Input.Budget, SourceConversationID: conversation.ID, ToolScope: []agentsdk.ConversationTaskToolScope{}}
	first, err := repo.AcceptScheduledConversationTask(t.Context(), request, prepared)
	if err != nil || first.Replay {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	replay, err := repo.AcceptScheduledConversationTask(t.Context(), request, prepared)
	if err != nil || !replay.Replay || replay.Task.ID != first.Task.ID {
		t.Fatalf("full-queue replay=%+v err=%v", replay, err)
	}
	request.SchedulerRunID, request.IdempotencyKey, request.Input.Goal = "scheduler-two", "two", "two"
	prepared.Goal = "two"
	if _, err = repo.AcceptScheduledConversationTask(t.Context(), request, prepared); err == nil {
		t.Fatal("scheduled task bypassed shared queue capacity")
	} else {
		var coded *agentsdk.Error
		if !errors.As(err, &coded) || coded.Code != "agent.conversation.user_queue_full" {
			t.Fatalf("scheduled capacity error=%v", err)
		}
	}
}
