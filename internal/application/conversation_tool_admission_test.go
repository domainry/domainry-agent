package application

import (
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationToolAdmissionReservesCollectionsAtomically(t *testing.T) {
	t.Parallel()

	policy, err := newConversationToolAdmissionPolicy(2)
	if err != nil {
		t.Fatal(err)
	}
	first := []agentsdk.ConversationToolCall{
		{ID: "one", Name: "read", Arguments: `{"id":1}`},
		{ID: "two", Name: "read", Arguments: `{"id":2}`},
	}
	if err = policy.AdmitBatch(first); err != nil {
		t.Fatal(err)
	}
	if policy.TopLevelUsed() != 2 {
		t.Fatalf("top-level usage=%d", policy.TopLevelUsed())
	}
	if err = policy.AdmitBatch([]agentsdk.ConversationToolCall{{ID: "three", Name: "read", Arguments: `{"id":3}`}}); !errors.Is(err, errConversationToolExecutionLimit) {
		t.Fatalf("over-budget error=%v", err)
	}
	if policy.TopLevelUsed() != 2 {
		t.Fatalf("failed collection partially consumed budget: %d", policy.TopLevelUsed())
	}
}

func TestConversationToolAdmissionCanonicalizesValidJSONAndDefersInvalidJSON(t *testing.T) {
	t.Parallel()

	policy, err := newConversationToolAdmissionPolicy(8)
	if err != nil {
		t.Fatal(err)
	}
	for index, arguments := range []string{`{"a":1,"b":2}`, `{ "b": 2, "a": 1 }`, `{"a":1,"b":2}`} {
		if err = policy.AdmitBatch([]agentsdk.ConversationToolCall{{ID: string(rune('a' + index)), Name: "read", Arguments: arguments}}); err != nil {
			t.Fatalf("valid call %d: %v", index, err)
		}
	}
	if err = policy.AdmitBatch([]agentsdk.ConversationToolCall{{ID: "four", Name: "read", Arguments: `{"b":2,"a":1}`}}); !errors.Is(err, errConversationToolExecutionLimit) {
		t.Fatalf("canonical repeat error=%v", err)
	}
	if policy.TopLevelUsed() != 3 {
		t.Fatalf("repeated collection partially consumed budget: %d", policy.TopLevelUsed())
	}
	if err = policy.AdmitBatch([]agentsdk.ConversationToolCall{{ID: "invalid", Name: "read", Arguments: `{`}}); err != nil {
		t.Fatalf("invalid JSON must reach durable argument rejection: %v", err)
	}
}
