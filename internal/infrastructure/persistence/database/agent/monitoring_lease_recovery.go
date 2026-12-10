package agent

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/domainry/domainry-agent/internal/monitoringmodel"
)

const leaseRecoveryLatencySampleLimit = 2048

// leaseRuntimeMetrics contains process-lifetime operational counters plus a
// bounded recent recovery-latency window. A confirmed lease loss is a
// successful heartbeat CAS that reports the caller no longer owns the fence;
// database errors are counted separately and never guessed to be lease loss.
type leaseRuntimeMetrics struct {
	task         leaseRuntimeMode
	conversation leaseRuntimeMode
	interactive  leaseRuntimeMode

	recoveryMu sync.Mutex
}

type leaseRuntimeMode struct {
	heartbeats      atomic.Uint64
	heartbeatErrors atomic.Uint64
	leaseLost       atomic.Uint64
	takeovers       atomic.Uint64
	recovery        leaseRecoveryLatencyRing
}

type leaseRecoveryLatencyRing struct {
	values []float64
	next   int
}

func (s *Store) observeLeaseHeartbeat(kind readyQueueClaimKind, lost bool, err error) {
	if s == nil {
		return
	}
	mode := s.leaseRuntime.mode(kind)
	if mode == nil {
		return
	}
	mode.heartbeats.Add(1)
	if err != nil {
		mode.heartbeatErrors.Add(1)
		return
	}
	if lost {
		mode.leaseLost.Add(1)
	}
}

func (s *Store) observeLeaseTakeover(kind readyQueueClaimKind, expiredAt int64, recoveredAt time.Time) {
	if s == nil || expiredAt <= 0 || recoveredAt.IsZero() || recoveredAt.UnixMilli() < expiredAt {
		return
	}
	mode := s.leaseRuntime.mode(kind)
	if mode == nil {
		return
	}
	mode.takeovers.Add(1)
	s.leaseRuntime.recoveryMu.Lock()
	mode.recovery.record(float64(recoveredAt.UnixMilli() - expiredAt))
	s.leaseRuntime.recoveryMu.Unlock()
}

func (metrics *leaseRuntimeMetrics) mode(kind readyQueueClaimKind) *leaseRuntimeMode {
	if metrics == nil {
		return nil
	}
	switch kind {
	case readyQueueClaimTask:
		return &metrics.task
	case readyQueueClaimConversation:
		return &metrics.conversation
	case readyQueueClaimInteractive:
		return &metrics.interactive
	default:
		return nil
	}
}

func (ring *leaseRecoveryLatencyRing) record(milliseconds float64) {
	if len(ring.values) < leaseRecoveryLatencySampleLimit {
		ring.values = append(ring.values, milliseconds)
		return
	}
	ring.values[ring.next] = milliseconds
	ring.next = (ring.next + 1) % leaseRecoveryLatencySampleLimit
}

func (metrics *leaseRuntimeMetrics) snapshot() monitoringmodel.LeaseRecoverySLI {
	if metrics == nil {
		return monitoringmodel.LeaseRecoverySLI{}
	}
	metrics.recoveryMu.Lock()
	taskRecovery := append([]float64(nil), metrics.task.recovery.values...)
	conversationRecovery := append([]float64(nil), metrics.conversation.recovery.values...)
	interactiveRecovery := append([]float64(nil), metrics.interactive.recovery.values...)
	metrics.recoveryMu.Unlock()
	task := leaseRuntimeModeSnapshot(&metrics.task, taskRecovery)
	conversation := leaseRuntimeModeSnapshot(&metrics.conversation, conversationRecovery)
	interactive := leaseRuntimeModeSnapshot(&metrics.interactive, interactiveRecovery)
	aggregateRecovery := make([]float64, 0, len(taskRecovery)+len(conversationRecovery)+len(interactiveRecovery))
	aggregateRecovery = append(aggregateRecovery, taskRecovery...)
	aggregateRecovery = append(aggregateRecovery, conversationRecovery...)
	aggregateRecovery = append(aggregateRecovery, interactiveRecovery...)
	return monitoringmodel.LeaseRecoverySLI{
		Aggregate: monitoringmodel.LeaseModeSLI{
			Heartbeats:      task.Heartbeats + conversation.Heartbeats + interactive.Heartbeats,
			HeartbeatErrors: task.HeartbeatErrors + conversation.HeartbeatErrors + interactive.HeartbeatErrors,
			LeaseLost:       task.LeaseLost + conversation.LeaseLost + interactive.LeaseLost,
			Takeovers:       task.Takeovers + conversation.Takeovers + interactive.Takeovers,
			Recovery:        percentileLatency(aggregateRecovery),
		},
		Task: task, Conversation: conversation, Interactive: interactive,
	}
}

func leaseRuntimeModeSnapshot(mode *leaseRuntimeMode, recovery []float64) monitoringmodel.LeaseModeSLI {
	return monitoringmodel.LeaseModeSLI{
		Heartbeats: mode.heartbeats.Load(), HeartbeatErrors: mode.heartbeatErrors.Load(),
		LeaseLost: mode.leaseLost.Load(), Takeovers: mode.takeovers.Load(), Recovery: percentileLatency(recovery),
	}
}
