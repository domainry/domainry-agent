package agent

import (
	"errors"
	"testing"
	"time"
)

func TestLeaseRuntimeMetricsSeparateConfirmedLossErrorsAndBoundRecovery(t *testing.T) {
	store := &Store{}
	store.observeLeaseHeartbeat(readyQueueClaimTask, false, nil)
	store.observeLeaseHeartbeat(readyQueueClaimTask, true, nil)
	store.observeLeaseHeartbeat(readyQueueClaimTask, false, errors.New("database unavailable"))
	store.observeLeaseHeartbeat(readyQueueClaimConversation, true, nil)
	store.observeLeaseHeartbeat(readyQueueClaimInteractive, false, nil)

	expiredAt := int64(1_000)
	for sample := 1; sample <= leaseRecoveryLatencySampleLimit+1; sample++ {
		store.observeLeaseTakeover(readyQueueClaimTask, expiredAt, time.UnixMilli(expiredAt+int64(sample)))
	}
	store.observeLeaseTakeover(readyQueueClaimConversation, expiredAt, time.UnixMilli(expiredAt+10))
	store.observeLeaseTakeover(readyQueueClaimInteractive, expiredAt, time.UnixMilli(expiredAt+20))

	snapshot := store.leaseRuntime.snapshot()
	if snapshot.Aggregate.Heartbeats != 5 || snapshot.Aggregate.HeartbeatErrors != 1 || snapshot.Aggregate.LeaseLost != 2 {
		t.Fatalf("aggregate heartbeat outcomes=%+v", snapshot.Aggregate)
	}
	if snapshot.Task.Heartbeats != 3 || snapshot.Task.HeartbeatErrors != 1 || snapshot.Task.LeaseLost != 1 {
		t.Fatalf("Task heartbeat outcomes=%+v", snapshot.Task)
	}
	if snapshot.Task.Takeovers != leaseRecoveryLatencySampleLimit+1 || snapshot.Task.Recovery.Samples != leaseRecoveryLatencySampleLimit || snapshot.Task.Recovery.P50Milliseconds != 1025 || snapshot.Task.Recovery.P95Milliseconds != 1947 || snapshot.Task.Recovery.P99Milliseconds != 2029 {
		t.Fatalf("bounded Task recovery=%+v", snapshot.Task)
	}
	if snapshot.Conversation.Takeovers != 1 || snapshot.Conversation.Recovery.P50Milliseconds != 10 || snapshot.Interactive.Takeovers != 1 || snapshot.Interactive.Recovery.P50Milliseconds != 20 {
		t.Fatalf("mode recovery=%+v", snapshot)
	}
	if snapshot.Aggregate.Takeovers != leaseRecoveryLatencySampleLimit+3 || snapshot.Aggregate.Recovery.Samples != leaseRecoveryLatencySampleLimit+2 {
		t.Fatalf("aggregate recovery=%+v", snapshot.Aggregate)
	}
}
