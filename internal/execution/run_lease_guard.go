package execution

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// RunLeaseGuard is the single cancellation, timeout and heartbeat owner used
// by every claimed Run mode. Product executors receive only Context and do not
// start their own heartbeat goroutine.
type RunLeaseGuard struct {
	ctx       context.Context
	cancel    context.CancelCauseFunc
	timeout   context.CancelFunc
	heartbeat *LeaseHeartbeat
	once      sync.Once
	err       error
}

type RunLeaseGuardSpec struct {
	LeaseTTL       time.Duration
	RenewalTimeout time.Duration
	RunTimeout     time.Duration
	LostCause      error
}

func NewRunLeaseGuard(parent context.Context, spec RunLeaseGuardSpec, renew LeaseHeartbeatFunc) (*RunLeaseGuard, error) {
	if parent == nil || spec.LeaseTTL <= 0 || spec.RenewalTimeout <= 0 || spec.RenewalTimeout >= spec.LeaseTTL/3 || renew == nil {
		return nil, fmt.Errorf("Run lease guard configuration is invalid")
	}
	if err := parent.Err(); err != nil {
		return nil, err
	}
	base, timeout := parent, context.CancelFunc(func() {})
	if spec.RunTimeout > 0 {
		base, timeout = context.WithTimeout(parent, spec.RunTimeout)
	}
	ctx, cancel := context.WithCancelCause(base)
	guard := &RunLeaseGuard{ctx: ctx, cancel: cancel, timeout: timeout}
	heartbeat, err := StartLeaseHeartbeat(ctx, spec.LeaseTTL/3, spec.RenewalTimeout, renew, func(cause error) {
		if spec.LostCause != nil {
			cause = errors.Join(spec.LostCause, cause)
		}
		cancel(cause)
	})
	if err != nil {
		cancel(err)
		timeout()
		return nil, fmt.Errorf("start Run lease heartbeat: %w", err)
	}
	guard.heartbeat = heartbeat
	return guard, nil
}

// LeaseRenewalTimeout keeps one renewal attempt bounded well inside the lease
// interval. Callers use the same policy for every Run mode so a stuck database
// call cannot pin shutdown or silently outlive the fencing lease.
func LeaseRenewalTimeout(leaseTTL time.Duration) time.Duration {
	timeout := leaseTTL / 6
	if timeout > 5*time.Second {
		return 5 * time.Second
	}
	return timeout
}

func (guard *RunLeaseGuard) Context() context.Context {
	if guard == nil || guard.ctx == nil {
		return nil
	}
	return guard.ctx
}

func (guard *RunLeaseGuard) Cancel(cause error) {
	if guard != nil && guard.cancel != nil {
		guard.cancel(cause)
	}
}

func (guard *RunLeaseGuard) Close() error {
	if guard == nil {
		return nil
	}
	guard.once.Do(func() {
		guard.cancel(nil)
		guard.err = guard.heartbeat.Stop()
		guard.timeout()
	})
	return guard.err
}
