package base

import (
	"errors"
	"strings"
	"testing"
)

func TestConnectionCloseJoinsAllCleanupCausesWithStableContext(t *testing.T) {
	startupCause := errors.New("startup release failed")
	localCause := errors.New("local release failed")
	connection := &Connection{
		ReleaseStartup: func() error { return startupCause },
		closeLocal:     func() error { return localCause },
	}

	err := connection.Close()
	if !errors.Is(err, startupCause) || !errors.Is(err, localCause) {
		t.Fatalf("Close() = %v, want both cleanup causes", err)
	}
	for _, context := range []string{"release database startup ownership", "release local database ownership"} {
		if !strings.Contains(err.Error(), context) {
			t.Fatalf("Close() = %v, want %q context", err, context)
		}
	}
	if connection.closeLocal != nil {
		t.Fatal("Close() retained local release after cleanup")
	}
}

func TestConnectionCloseIsIdempotentAfterCleanup(t *testing.T) {
	startupCalls, localCalls := 0, 0
	connection := &Connection{
		ReleaseStartup: func() error { startupCalls++; return nil },
		closeLocal:     func() error { localCalls++; return nil },
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	if err := connection.Close(); err != nil {
		t.Fatal(err)
	}
	if startupCalls != 1 || localCalls != 1 {
		t.Fatalf("release calls = startup:%d local:%d, want 1 each", startupCalls, localCalls)
	}
}
