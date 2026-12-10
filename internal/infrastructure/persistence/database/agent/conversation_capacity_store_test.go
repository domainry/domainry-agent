package agent

import (
	"database/sql"
	"errors"
	"fmt"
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

func TestConversationExecutionCapacityUsesOnePostgreSQLStatement(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repo := newTestConversationStore(t, fixture.store)
	a := conversationTestAuthority()
	b := a
	b.UserID = "capacity-user-b"
	for index, authority := range []agentsdk.ConversationAuthority{a, b} {
		clientID := fmt.Sprintf("capacity-statement-%d", index)
		conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: clientID}, authority)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: clientID + "-message", Message: "queued"}, authority); err != nil {
			t.Fatal(err)
		}
	}
	fixture.postgresql.ResetStatementCount()
	capacity, err := repo.ConversationExecutionCapacity(t.Context(), a)
	if err != nil {
		t.Fatal(err)
	}
	if capacity.UserQueued != 1 || capacity.TenantQueued != 2 || capacity.UserRunning != 0 || capacity.TenantRunning != 0 {
		t.Fatalf("capacity=%+v", capacity)
	}
	if statements := fixture.postgresql.StatementCount(); statements != 1 {
		t.Fatalf("Conversation execution capacity statements=%d want=1", statements)
	}
}

func TestConversationQueuedClaimCommitsAtomicallyOnPostgreSQL(t *testing.T) {
	fixture := newPostgresAgentTaskFixture(t)
	repo := newTestConversationStore(t, fixture.store)
	limits := agentsdk.ConversationExecutionLimits{MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 4, MaxRunningPerTenant: 4}
	if err := repo.ConfigureConversationExecutionLimits(limits); err != nil {
		t.Fatal(err)
	}
	authority := conversationTestAuthority()
	conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "atomic-claim-conversation"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "atomic-claim-message", Message: "claim atomically"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	fixture.postgresql.ResetStatementCount()
	claim, found, err := repo.Claim(t.Context(), authority.RuntimeID, "atomic-claim-worker", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID || claim.Run.Status != "running" || claim.Fence <= 0 {
		t.Fatalf("atomic Conversation claim=%+v found=%v err=%v", claim, found, err)
	}
	trace := fixture.postgresql.QueryTraceSnapshot()
	if statements := fixture.postgresql.StatementCount(); statements != 12 {
		t.Logf("atomic Conversation claim statement classes: %+v", trace.StatementCounts)
		t.Logf("atomic Conversation claim fingerprints: %+v", trace.StatementFingerprints)
		t.Fatalf("atomic Conversation claim statements=%d want=12", statements)
	}
	var queued, startedEvents, scopes int
	renderer := fixture.store.Renderer()
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+renderer.Table(agentConversationReadyQueueTable)+` WHERE scope_key=$1 AND run_id=$2`, conversationRunScopeKey(authority, conversation.ID), run.ID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+renderer.Table(conversationItemTable)+` WHERE owner_key=$1 AND conversation_id=$2 AND run_id=$3 AND item_kind=$4`, conversationOwner(authority), conversation.ID, run.ID, conversationItemRunEvent).Scan(&startedEvents); err != nil {
		t.Fatal(err)
	}
	if err = fixture.store.Database().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM `+renderer.Table(agentRunSchedulerScopeTable)+` WHERE queue_key=$1 AND tenant_key=$2 AND last_sequence=1`, runReadyQueueKey(agentRunKindConversation, authority.RuntimeID), conversationRunTenantKey(authority)).Scan(&scopes); err != nil {
		t.Fatal(err)
	}
	if queued != 0 || startedEvents != 2 || scopes != 2 {
		t.Fatalf("atomic Conversation projections queued=%d events=%d scopes=%d", queued, startedEvents, scopes)
	}
}

func TestConversationClaimReusesCapacityGuardForCustomAgent(t *testing.T) {
	store, _ := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	if err := repo.ConfigureConversationExecutionLimits(agentsdk.ConversationExecutionLimits{
		MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 1, MaxRunningPerTenant: 1,
	}); err != nil {
		t.Fatal(err)
	}
	authority := conversationTestAuthority()
	agent, err := repo.WriteConversationAgent(t.Context(), "", agentsdk.ConversationAgentWrite{
		ClientID: "capacity-guard-agent", Name: "Capacity guard agent", ModelKey: "default", Enabled: true, MaxConcurrent: 1,
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "capacity-guard-conversation", AgentID: agent.ID}, authority)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := &agentsdk.ConversationAgentSnapshot{ID: agent.ID, Revision: agent.Revision}
	run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: "capacity-guard-message", Message: "claim once", ExecutionAgent: snapshot,
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repo.Claim(t.Context(), authority.RuntimeID, "capacity-guard-worker", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID {
		t.Fatalf("custom Agent claim=%+v found=%v err=%v", claim, found, err)
	}
}

func TestConversationClaimAfterCapacityConfiguredWithExistingReadyRun(t *testing.T) {
	store, _ := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "capacity-after-ready"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{
		ClientMessageID: "capacity-after-ready-message", Message: "survive runtime configuration",
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.ConfigureConversationExecutionLimits(agentsdk.ConversationExecutionLimits{
		MaxQueuedPerUser: 8, MaxQueuedPerTenant: 16, MaxRunningPerUser: 1, MaxRunningPerTenant: 1,
	}); err != nil {
		t.Fatal(err)
	}
	claim, found, err := repo.Claim(t.Context(), authority.RuntimeID, "capacity-after-ready-worker", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID {
		t.Fatalf("existing Ready Run claim=%+v found=%v err=%v", claim, found, err)
	}
}

func TestConversationReadyQueueFairnessWritesStayConstantWithQueueWidth(t *testing.T) {
	changes := map[int]int64{}
	for _, width := range []int{3, 100} {
		t.Run(fmt.Sprintf("width_%d", width), func(t *testing.T) {
			store, database := openAgentStore(t)
			database.SetMaxOpenConns(1)
			repo := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			for index := 0; index < width; index++ {
				client := fmt.Sprintf("fair-width-%03d", index)
				conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: client}, authority)
				if err != nil {
					t.Fatal(err)
				}
				if _, err = repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: client + "-message", Message: "fair work"}, authority); err != nil {
					t.Fatal(err)
				}
			}
			var before int64
			if err := database.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&before); err != nil {
				t.Fatal(err)
			}
			claim, found, err := repo.Claim(t.Context(), authority.RuntimeID, "fair-width-worker", time.Minute)
			if err != nil || !found || claim.Run.ID == "" {
				t.Fatalf("claim=%+v found=%v err=%v", claim, found, err)
			}
			var after int64
			if err = database.QueryRowContext(t.Context(), "SELECT total_changes()").Scan(&after); err != nil {
				t.Fatal(err)
			}
			changes[width] = after - before
			var scopes int
			var minimum, maximum int64
			if err = database.QueryRowContext(t.Context(), `SELECT COUNT(*), MIN(last_sequence), MAX(last_sequence) FROM _agent_run_scheduler_scopes WHERE queue_key=? AND tenant_key=?`, runReadyQueueKey(agentRunKindConversation, authority.RuntimeID), conversationRunTenantKey(authority)).Scan(&scopes, &minimum, &maximum); err != nil {
				t.Fatal(err)
			}
			if scopes != 2 || minimum != 1 || maximum != 1 {
				t.Fatalf("fairness scopes=%d sequence=%d/%d", scopes, minimum, maximum)
			}
		})
	}
	if changes[3] == 0 || changes[3] != changes[100] {
		t.Fatalf("claim writes grew with queue width: width3=%d width100=%d", changes[3], changes[100])
	}
}

func TestConversationReadyQueueOldestEligibleRunPreventsStarvation(t *testing.T) {
	store, database := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	a := conversationTestAuthority()
	b := a
	b.TenantID = "fifo-tenant-b"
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
	low := enqueue("fifo-old", a)
	high := enqueue("fifo-new", b)
	now := time.Now().UTC()
	old := now.Add(-time.Minute).UnixMilli()
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET ready_at=?, created_at=? WHERE run_kind='conversation' AND run_id=?`, old, old, low.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_conversation_ready_queue SET ready_at=?, created_at=? WHERE run_id=?`, old, old, low.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_runs SET ready_at=?, created_at=? WHERE run_kind='conversation' AND run_id=?`, now.UnixMilli(), now.UnixMilli(), high.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_conversation_ready_queue SET ready_at=?, created_at=? WHERE run_id=?`, now.UnixMilli(), now.UnixMilli(), high.ID); err != nil {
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
		t.Fatalf("oldest eligible candidate=%+v found=%v", candidate, found)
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
