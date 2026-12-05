package agent

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAgentOperationCommandUsesBoundedStableIdempotencyKey(t *testing.T) {
	authority := conversationTestAuthority()
	first, err := agentOperationCommand("agent.conversation_delete", "conversation.delete", "delete-request", []any{"conversation", int64(3)}, authority)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := agentOperationCommand("agent.conversation_delete", "conversation.delete", "delete-request", []any{"conversation", int64(3)}, authority)
	if err != nil {
		t.Fatal(err)
	}

	if len(first.IdempotencyKey) != 64 {
		t.Fatalf("Agent idempotency key length = %d; want one SHA-256 digest that fits the shared 128-character column", len(first.IdempotencyKey))
	}
	if first.IdempotencyKey != replay.IdempotencyKey || first.OperationID != replay.OperationID {
		t.Fatal("Agent operation identity is not stable for an exact replay")
	}

	differentRequest, err := agentOperationCommand("agent.conversation_delete", "conversation.delete", "another-delete-request", []any{"conversation", int64(3)}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if differentRequest.IdempotencyKey == first.IdempotencyKey || differentRequest.OperationID == first.OperationID {
		t.Fatal("different Agent requests share one operation identity")
	}

	otherAuthority := authority
	otherAuthority.UserID = "another-user"
	differentOwner, err := agentOperationCommand("agent.conversation_delete", "conversation.delete", "delete-request", []any{"conversation", int64(3)}, otherAuthority)
	if err != nil {
		t.Fatal(err)
	}
	if differentOwner.IdempotencyKey == first.IdempotencyKey || differentOwner.OperationID == first.OperationID {
		t.Fatal("different Agent owners share one operation identity")
	}
}

func TestAgentOperationCommandReturnsRequestHashError(t *testing.T) {
	_, err := agentOperationCommand("agent.collaboration_mutation", "agent.collaboration.mutate", "invalid-request", json.RawMessage(`{"broken":`), conversationTestAuthority())
	if err == nil || !strings.Contains(err.Error(), "hash Agent operation request") {
		t.Fatalf("invalid operation request hash was discarded: %v", err)
	}
}
