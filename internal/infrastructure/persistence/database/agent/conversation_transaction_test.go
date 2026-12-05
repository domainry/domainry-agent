package agent

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
)

func TestConversationTransactionPreservesOperationError(t *testing.T) {
	store, _ := openAgentStore(t)
	repository := NewConversationStore(store)
	want := errors.New("operation failed")

	err := repository.transaction(t.Context(), func(*sql.Tx) error {
		return want
	})
	if !errors.Is(err, want) {
		t.Fatalf("transaction lost the operation error: %v", err)
	}
	if !strings.Contains(err.Error(), "execute Conversation transaction") {
		t.Fatalf("transaction error lacks operation context: %v", err)
	}
}
