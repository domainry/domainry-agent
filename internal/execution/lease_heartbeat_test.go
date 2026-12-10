package execution

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLeaseHeartbeatStopsCleanlyAndPreservesLostCause(t *testing.T) {
	clean, err := StartLeaseHeartbeat(t.Context(), time.Millisecond, 250*time.Microsecond, func(context.Context) (bool, error) {
		return true, nil
	}, func(error) { t.Error("clean heartbeat reported a lost lease") })
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Millisecond)
	if err = clean.Stop(); err != nil {
		t.Fatal(err)
	}

	cause := errors.New("database unavailable")
	lost := make(chan error, 1)
	failed, err := StartLeaseHeartbeat(t.Context(), time.Millisecond, 250*time.Microsecond, func(context.Context) (bool, error) {
		return false, cause
	}, func(err error) { lost <- err })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-lost:
		if !errors.Is(err, ErrRunLeaseLost) || !errors.Is(err, cause) {
			t.Fatalf("lost heartbeat error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("lost heartbeat did not cancel work")
	}
	if err = failed.Stop(); !errors.Is(err, cause) {
		t.Fatalf("Stop lost heartbeat cause: %v", err)
	}
}

func TestLeaseHeartbeatTreatsFalseWithoutErrorAsLeaseLoss(t *testing.T) {
	lost := make(chan error, 1)
	heartbeat, err := StartLeaseHeartbeat(t.Context(), time.Millisecond, 250*time.Microsecond, func(context.Context) (bool, error) {
		return false, nil
	}, func(err error) { lost <- err })
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err = <-lost:
		if !errors.Is(err, ErrRunLeaseLost) {
			t.Fatalf("false heartbeat error=%v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("false heartbeat retained the lease")
	}
	_ = heartbeat.Stop()
}

func TestLeaseHeartbeatBoundsRenewalAndActivelyCancelsStop(t *testing.T) {
	t.Run("renewal timeout", func(t *testing.T) {
		lost := make(chan error, 1)
		heartbeat, err := StartLeaseHeartbeat(t.Context(), 10*time.Millisecond, time.Millisecond, func(ctx context.Context) (bool, error) {
			<-ctx.Done()
			return false, ctx.Err()
		}, func(err error) { lost <- err })
		if err != nil {
			t.Fatal(err)
		}
		select {
		case err = <-lost:
			if !errors.Is(err, ErrRunLeaseLost) || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("renewal timeout error=%v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("renewal timeout did not cancel the lease owner")
		}
		if err = heartbeat.Stop(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("timeout cause was lost: %v", err)
		}
	})

	t.Run("active stop", func(t *testing.T) {
		entered := make(chan struct{})
		heartbeat, err := StartLeaseHeartbeat(t.Context(), 10*time.Millisecond, 5*time.Millisecond, func(ctx context.Context) (bool, error) {
			close(entered)
			<-ctx.Done()
			return false, ctx.Err()
		}, func(error) { t.Error("explicit stop reported lease loss") })
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-entered:
		case <-time.After(time.Second):
			t.Fatal("heartbeat renewal did not start")
		}
		stopped := make(chan error, 1)
		go func() { stopped <- heartbeat.Stop() }()
		select {
		case err = <-stopped:
			if err != nil {
				t.Fatalf("explicit stop error=%v", err)
			}
		case <-time.After(100 * time.Millisecond):
			t.Fatal("Stop did not cancel the active renewal")
		}
	})
}
