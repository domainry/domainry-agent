package execution

import (
	"context"
	"fmt"
	"sync"
	"time"
)

type LeaseHeartbeatFunc func(context.Context) (bool, error)

// LeaseHeartbeat owns the single heartbeat-loop implementation used by every
// Run mode. A lost lease cancels the caller's work through onLost and remains
// observable from Stop; normal stop or parent cancellation is not an error.
type LeaseHeartbeat struct {
	stop   chan struct{}
	done   chan struct{}
	cancel context.CancelFunc
	once   sync.Once

	mu  sync.Mutex
	err error
}

func StartLeaseHeartbeat(parent context.Context, interval, renewalTimeout time.Duration, heartbeat LeaseHeartbeatFunc, onLost func(error)) (*LeaseHeartbeat, error) {
	if parent == nil || interval <= 0 || renewalTimeout <= 0 || renewalTimeout >= interval || heartbeat == nil || onLost == nil {
		return nil, fmt.Errorf("Run lease heartbeat configuration is invalid")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	loopContext, cancel := context.WithCancel(parent)
	controller := &LeaseHeartbeat{stop: make(chan struct{}), done: make(chan struct{}), cancel: cancel}
	go controller.run(loopContext, interval, renewalTimeout, heartbeat, onLost)
	return controller, nil
}

func (heartbeat *LeaseHeartbeat) run(parent context.Context, interval, renewalTimeout time.Duration, beat LeaseHeartbeatFunc, onLost func(error)) {
	defer close(heartbeat.done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-parent.Done():
			return
		case <-heartbeat.stop:
			return
		case <-ticker.C:
			renewalContext, cancel := context.WithTimeout(parent, renewalTimeout)
			retained, err := beat(renewalContext)
			renewalCause := renewalContext.Err()
			cancel()
			if parent.Err() != nil {
				return
			}
			if err == nil && renewalCause != nil {
				err = renewalCause
			}
			if err == nil && retained {
				continue
			}
			if err == nil {
				err = ErrRunLeaseLost
			} else {
				err = fmt.Errorf("%w: %w", ErrRunLeaseLost, err)
			}
			heartbeat.mu.Lock()
			heartbeat.err = err
			heartbeat.mu.Unlock()
			onLost(err)
			return
		}
	}
}

func (heartbeat *LeaseHeartbeat) Stop() error {
	if heartbeat == nil {
		return nil
	}
	heartbeat.once.Do(func() {
		close(heartbeat.stop)
		heartbeat.cancel()
	})
	<-heartbeat.done
	heartbeat.mu.Lock()
	defer heartbeat.mu.Unlock()
	return heartbeat.err
}
