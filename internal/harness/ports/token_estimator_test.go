package ports

import "testing"

func TestModelContextWindowEnforcesIndependentByteAndReservedTokenLimits(t *testing.T) {
	estimate, err := NewTokenEstimate(2000, 6000, false)
	if err != nil {
		t.Fatal(err)
	}
	window, err := NewModelContextWindow(3000, 10000, estimate, 2000, 2000)
	if err != nil || !window.Fits() {
		t.Fatalf("boundary window should fit: %+v err=%v", window, err)
	}
	overTokens, _ := NewTokenEstimate(2000, 6001, false)
	window, err = NewModelContextWindow(3000, 10000, overTokens, 2000, 2000)
	if err != nil || window.Fits() {
		t.Fatalf("reserved output/continuation tokens were not enforced: %+v err=%v", window, err)
	}
	overBytes, _ := NewTokenEstimate(3001, 1, true)
	window, err = NewModelContextWindow(3000, 10000, overBytes, 2000, 2000)
	if err != nil || window.Fits() {
		t.Fatalf("independent byte hard limit was not enforced: %+v err=%v", window, err)
	}
}

func TestTokenBoundedContextRequiresOutputReservation(t *testing.T) {
	estimate, _ := NewTokenEstimate(1, 1, false)
	if _, err := NewModelContextWindow(10, 10, estimate, 0, 0); err == nil {
		t.Fatal("token-bounded context accepted no output reservation")
	}
}
