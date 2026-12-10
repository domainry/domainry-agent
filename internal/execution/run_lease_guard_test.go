package execution

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunLeaseGuardOwnsTimeoutAndLeaseLoss(t *testing.T) {
	t.Run("timeout", func(t *testing.T) {
		guard, err := NewRunLeaseGuard(t.Context(), RunLeaseGuardSpec{LeaseTTL: time.Second, RenewalTimeout: 100 * time.Millisecond, RunTimeout: time.Millisecond}, func(context.Context) (bool, error) {
			return true, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		<-guard.Context().Done()
		if !errors.Is(guard.Context().Err(), context.DeadlineExceeded) {
			t.Fatalf("guard context error=%v", guard.Context().Err())
		}
		if err = guard.Close(); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("lease loss", func(t *testing.T) {
		cause := errors.New("conversation lease lost")
		guard, err := NewRunLeaseGuard(t.Context(), RunLeaseGuardSpec{LeaseTTL: 3 * time.Millisecond, RenewalTimeout: 500 * time.Microsecond, LostCause: cause}, func(context.Context) (bool, error) {
			return false, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		<-guard.Context().Done()
		if !errors.Is(context.Cause(guard.Context()), cause) || !errors.Is(context.Cause(guard.Context()), ErrRunLeaseLost) {
			t.Fatalf("guard cancellation cause=%v", context.Cause(guard.Context()))
		}
		if err = guard.Close(); !errors.Is(err, ErrRunLeaseLost) {
			t.Fatalf("guard close error=%v", err)
		}
	})
}
