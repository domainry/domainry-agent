package execution

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestLeaseHeartbeatStopsCleanlyAndPreservesLostCause(t *testing.T) {
	clean, err := StartLeaseHeartbeat(t.Context(), time.Millisecond, func(context.Context) (bool, error) {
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
	failed, err := StartLeaseHeartbeat(t.Context(), time.Millisecond, func(context.Context) (bool, error) {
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
	heartbeat, err := StartLeaseHeartbeat(t.Context(), time.Millisecond, func(context.Context) (bool, error) {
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
