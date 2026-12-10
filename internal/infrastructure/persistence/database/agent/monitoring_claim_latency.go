package agent

import (
	"sync"
	"time"

	"github.com/domainry/domainry-agent/internal/monitoringmodel"
)

const readyQueueClaimLatencySampleLimit = 2048

type readyQueueClaimKind string

const (
	readyQueueClaimTask         readyQueueClaimKind = "task"
	readyQueueClaimConversation readyQueueClaimKind = "conversation"
	readyQueueClaimInteractive  readyQueueClaimKind = "interactive"
)

// readyQueueClaimLatencyWindow retains only the most recent complete Claim
// call durations for each fixed Run kind. It is process-local operational
// evidence: a monitoring scrape never scans Run payloads or grows storage.
type readyQueueClaimLatencyWindow struct {
	mu           sync.Mutex
	task         readyQueueClaimLatencyRing
	conversation readyQueueClaimLatencyRing
	interactive  readyQueueClaimLatencyRing
}

type readyQueueClaimLatencyRing struct {
	values []float64
	next   int
}

func (s *Store) observeReadyQueueClaim(kind readyQueueClaimKind, startedAt time.Time) {
	if s == nil || startedAt.IsZero() {
		return
	}
	s.claimLatency.record(kind, time.Since(startedAt))
}

func (w *readyQueueClaimLatencyWindow) record(kind readyQueueClaimKind, duration time.Duration) {
	if duration < 0 {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var ring *readyQueueClaimLatencyRing
	switch kind {
	case readyQueueClaimTask:
		ring = &w.task
	case readyQueueClaimConversation:
		ring = &w.conversation
	case readyQueueClaimInteractive:
		ring = &w.interactive
	default:
		return
	}
	ring.record(float64(duration) / float64(time.Millisecond))
}

func (ring *readyQueueClaimLatencyRing) record(milliseconds float64) {
	if len(ring.values) < readyQueueClaimLatencySampleLimit {
		ring.values = append(ring.values, milliseconds)
		return
	}
	ring.values[ring.next] = milliseconds
	ring.next = (ring.next + 1) % readyQueueClaimLatencySampleLimit
}

func (w *readyQueueClaimLatencyWindow) snapshot() monitoringmodel.ReadyQueueClaimSLI {
	w.mu.Lock()
	task := append([]float64(nil), w.task.values...)
	conversation := append([]float64(nil), w.conversation.values...)
	interactive := append([]float64(nil), w.interactive.values...)
	w.mu.Unlock()
	aggregate := make([]float64, 0, len(task)+len(conversation)+len(interactive))
	aggregate = append(aggregate, task...)
	aggregate = append(aggregate, conversation...)
	aggregate = append(aggregate, interactive...)
	return monitoringmodel.ReadyQueueClaimSLI{
		Aggregate:    percentileLatency(aggregate),
		Task:         percentileLatency(task),
		Conversation: percentileLatency(conversation),
		Interactive:  percentileLatency(interactive),
	}
}
