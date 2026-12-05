package application

import (
	"context"
	"sync"

	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/execution"
)

type conversationActive struct {
	cancel      context.CancelCauseFunc
	session     *execution.RunSession
	delegations map[string]struct{}
	owner       string
	fence       int64
	attempt     int
}

type conversationRunWaiters struct {
	next    uint64
	byRunID map[string]map[uint64]chan struct{}
}

// conversationRunControl owns the process-local control plane for claimed
// Conversation Runs. Durable state remains authoritative; this object only
// coordinates cancellation latency, an active RunSession and local waiters.
type conversationRunControl struct {
	activeMu sync.Mutex
	active   map[string]conversationActive

	waitersMu sync.Mutex
	waiters   conversationRunWaiters
}

func newConversationRunControl() *conversationRunControl {
	return &conversationRunControl{
		active:  map[string]conversationActive{},
		waiters: conversationRunWaiters{byRunID: map[string]map[uint64]chan struct{}{}},
	}
}

func (control *conversationRunControl) Register(claim persistence.ConversationClaim, cancel context.CancelCauseFunc) {
	control.activeMu.Lock()
	control.active[claim.Run.ID] = conversationActive{
		cancel: cancel, delegations: conversationActiveDelegations(claim.Run.BackgroundTask),
		owner: claim.Owner, fence: claim.Fence, attempt: claim.Run.Attempt,
	}
	control.activeMu.Unlock()
}

func (control *conversationRunControl) BindSession(runID string, fence int64, session *execution.RunSession) {
	control.activeMu.Lock()
	if active, ok := control.active[runID]; ok && active.fence == fence {
		active.session = session
		control.active[runID] = active
	}
	control.activeMu.Unlock()
}

func (control *conversationRunControl) Unregister(runID string, fence int64) {
	control.activeMu.Lock()
	if active, ok := control.active[runID]; ok && active.fence == fence {
		delete(control.active, runID)
	}
	control.activeMu.Unlock()
}

func (control *conversationRunControl) Current(runID string, attempt int) (context.CancelCauseFunc, *execution.RunSession) {
	control.activeMu.Lock()
	defer control.activeMu.Unlock()
	active, ok := control.active[runID]
	if !ok || active.attempt != attempt {
		return nil, nil
	}
	return active.cancel, active.session
}

func (control *conversationRunControl) LeaseSnapshot() (map[string]string, map[string]int64) {
	control.activeMu.Lock()
	defer control.activeMu.Unlock()
	owners := make(map[string]string, len(control.active))
	fences := make(map[string]int64, len(control.active))
	for id, active := range control.active {
		owners[id] = active.owner
		fences[id] = active.fence
	}
	return owners, fences
}

func (control *conversationRunControl) Interrupt(ids []string, owners map[string]string, fences map[string]int64, cause error) {
	cancels := make([]context.CancelCauseFunc, 0, len(ids))
	control.activeMu.Lock()
	for _, id := range ids {
		active, ok := control.active[id]
		if !ok || active.owner != owners[id] || active.fence != fences[id] {
			continue
		}
		cancels = append(cancels, active.cancel)
	}
	control.activeMu.Unlock()
	for _, cancel := range cancels {
		cancel(cause)
	}
}

func (control *conversationRunControl) CancelDelegation(delegationID string, cause error) {
	cancels := []context.CancelCauseFunc{}
	control.activeMu.Lock()
	for _, active := range control.active {
		if _, affected := active.delegations[delegationID]; affected {
			cancels = append(cancels, active.cancel)
		}
	}
	control.activeMu.Unlock()
	for _, cancel := range cancels {
		cancel(cause)
	}
}

func (control *conversationRunControl) Subscribe(runID string) (<-chan struct{}, func()) {
	changed := make(chan struct{})
	control.waitersMu.Lock()
	control.waiters.next++
	registration := control.waiters.next
	waiters := control.waiters.byRunID[runID]
	if waiters == nil {
		waiters = map[uint64]chan struct{}{}
		control.waiters.byRunID[runID] = waiters
	}
	waiters[registration] = changed
	control.waitersMu.Unlock()

	var once sync.Once
	return changed, func() {
		once.Do(func() {
			control.waitersMu.Lock()
			waiters := control.waiters.byRunID[runID]
			if waiters[registration] == changed {
				delete(waiters, registration)
				if len(waiters) == 0 {
					delete(control.waiters.byRunID, runID)
				}
			}
			control.waitersMu.Unlock()
		})
	}
}

func (control *conversationRunControl) Signal(runID string) {
	control.waitersMu.Lock()
	waiters := control.waiters.byRunID[runID]
	delete(control.waiters.byRunID, runID)
	for _, changed := range waiters {
		close(changed)
	}
	control.waitersMu.Unlock()
}
