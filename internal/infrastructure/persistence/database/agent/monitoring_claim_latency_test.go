package agent

import (
	"testing"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
)

func TestReadyQueueClaimLatencyWindowIsBoundedAndModeSpecific(t *testing.T) {
	var window readyQueueClaimLatencyWindow
	for sample := 1; sample <= readyQueueClaimLatencySampleLimit+1; sample++ {
		window.record(readyQueueClaimTask, time.Duration(sample)*time.Millisecond)
	}
	window.record(readyQueueClaimConversation, 10*time.Millisecond)
	window.record(readyQueueClaimInteractive, 20*time.Millisecond)

	snapshot := window.snapshot()
	if snapshot.Task.Samples != readyQueueClaimLatencySampleLimit || snapshot.Task.P50Milliseconds != 1025 || snapshot.Task.P95Milliseconds != 1947 || snapshot.Task.P99Milliseconds != 2029 {
		t.Fatalf("bounded Task Claim latency=%+v", snapshot.Task)
	}
	if snapshot.Conversation.Samples != 1 || snapshot.Conversation.P50Milliseconds != 10 || snapshot.Interactive.Samples != 1 || snapshot.Interactive.P50Milliseconds != 20 {
		t.Fatalf("mode Claim latency=%+v", snapshot)
	}
	if snapshot.Aggregate.Samples != readyQueueClaimLatencySampleLimit+2 {
		t.Fatalf("aggregate Claim samples=%d", snapshot.Aggregate.Samples)
	}
}

func TestProductionReadyQueueClaimEntriesFeedSharedLatencyWindow(t *testing.T) {
	store, _ := openAgentStore(t)
	tasks := newTestAgentTaskRunStore(t, store)
	conversations := newTestConversationStore(t, store)
	now := time.Now().UTC()

	if _, found, err := tasks.ClaimNext(t.Context(), "claim-tenant", "task-worker", now, time.Minute); err != nil || found {
		t.Fatalf("empty Task ClaimNext found=%v err=%v", found, err)
	}
	if _, found, err := tasks.ClaimAgentTaskRun(t.Context(), "claim-tenant", "missing-task", "task-worker", now, time.Minute); err != nil || found {
		t.Fatalf("empty Task direct Claim found=%v err=%v", found, err)
	}
	if _, _, found, err := tasks.ClaimAgentTaskRunWithCommittedState(t.Context(), "claim-tenant", "missing-task", "task-worker", now, time.Minute); err != nil || found {
		t.Fatalf("empty Task activated Claim found=%v err=%v", found, err)
	}
	if _, found, err := tasks.ClaimNextAgentTaskRunForWorker(t.Context(), agentpersistence.SystemScope{Kind: agentpersistence.AgentSystemScopeKindGlobal, Purpose: "monitor Claim latency"}, "task-worker", now, time.Minute); err != nil || found {
		t.Fatalf("empty Task system Claim found=%v err=%v", found, err)
	}
	if _, found, err := conversations.Claim(t.Context(), "claim-runtime", "conversation-worker", time.Minute); err != nil || found {
		t.Fatalf("empty Conversation Claim found=%v err=%v", found, err)
	}
	if _, found, err := tasks.ClaimInteractiveRun(t.Context(), "claim-tenant", "missing-interactive", "interactive-worker", now, time.Minute); err != nil || found {
		t.Fatalf("empty Interactive direct Claim found=%v err=%v", found, err)
	}
	if _, found, err := tasks.ClaimNextInteractiveRun(t.Context(), "interactive-worker", now, time.Minute); err != nil || found {
		t.Fatalf("empty Interactive recovery Claim found=%v err=%v", found, err)
	}

	snapshot := store.claimLatency.snapshot()
	if snapshot.Task.Samples != 4 || snapshot.Conversation.Samples != 1 || snapshot.Interactive.Samples != 2 || snapshot.Aggregate.Samples != 7 {
		t.Fatalf("production Claim samples=%+v", snapshot)
	}
	monitoring, err := conversations.AgentMonitoringSnapshot(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if monitoring.ReadyQueueClaim.Aggregate.Samples != 7 || monitoring.ReadyQueueClaim.Task.Samples != 4 || monitoring.ReadyQueueClaim.Conversation.Samples != 1 || monitoring.ReadyQueueClaim.Interactive.Samples != 2 {
		t.Fatalf("monitoring Claim snapshot=%+v", monitoring.ReadyQueueClaim)
	}
	if _, _, err := conversations.Claim(t.Context(), "", "", 0); err == nil {
		t.Fatal("invalid Conversation Claim unexpectedly succeeded")
	}
	if after := store.claimLatency.snapshot(); after.Aggregate.Samples != snapshot.Aggregate.Samples {
		t.Fatalf("validation failure entered Claim latency window: before=%d after=%d", snapshot.Aggregate.Samples, after.Aggregate.Samples)
	}
}
