package conversation

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

func testSnapshotRef(key string) harness.SnapshotRef {
	return harness.SnapshotRef{Key: key, Version: "1", Digest: harness.NewDigest([]byte(key))}
}

func TestRunCompilerFreezesConversationBusinessInputAndGenericSpec(t *testing.T) {
	send := agentsdk.ConversationSend{ClientMessageID: "message-1", Message: "review", References: []agentsdk.ConversationReference{{Kind: "record", Payload: json.RawMessage(`{"id":"customer-1"}`)}}}
	request := RunCompileRequest{
		RunID: "run-1", Mode: harness.RunModeInteractive, ConversationID: "conversation-1", Send: send,
		Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "actor"},
		Agent:     testSnapshotRef("agent"), Model: testSnapshotRef("model"), ToolCatalog: testSnapshotRef("tools"), HandlerDigest: harness.NewDigest([]byte("test-handler")), ReleaseDigest: harness.NewDigest([]byte("test-release")),
		PolicyRevision: "policy-1", Policy: map[string]any{"max_steps": 4}, RetryPolicy: harness.NoRetryPolicy(),
	}
	envelope, err := NewRunCompiler().Compile(request)
	if err != nil {
		t.Fatal(err)
	}
	frozenInput := string(envelope.Input().Payload())
	request.Send.Message = "mutated"
	request.Send.References[0].Payload = json.RawMessage(`{"id":"mutated"}`)
	var input map[string]any
	if err = json.Unmarshal(envelope.Input().Payload(), &input); err != nil {
		t.Fatal(err)
	}
	if input["content_digest"] == "" || string(envelope.Input().Payload()) != frozenInput || envelope.ID() != "run-1" || envelope.Mode() != harness.RunModeInteractive || envelope.Spec().Agent().Key != "agent" || envelope.Policy().Revision() != "policy-1" {
		t.Fatalf("compiled Run was not frozen: input=%v", input)
	}
	if string(envelope.Input().Payload()) == "" || containsAny(string(envelope.Input().Payload()), "review", "customer-1") {
		t.Fatal("large Conversation content was duplicated into the Harness envelope instead of referenced by digest")
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		t.Fatal(err)
	}
	var restored harness.RunEnvelope
	if err = json.Unmarshal(raw, &restored); err != nil || !restored.Equal(envelope) {
		t.Fatalf("compiled Run did not round trip: %v", err)
	}
}

func containsAny(value string, candidates ...string) bool {
	for _, candidate := range candidates {
		if strings.Contains(value, candidate) {
			return true
		}
	}
	return false
}

func TestRunCompilerRejectsTaskAndInvalidAuthority(t *testing.T) {
	base := RunCompileRequest{
		RunID: "run-1", Mode: harness.RunModeTask, ConversationID: "conversation-1", Send: agentsdk.ConversationSend{ClientMessageID: "message-1", Message: "review"},
		Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "actor"},
		Agent:     testSnapshotRef("agent"), Model: testSnapshotRef("model"), ToolCatalog: testSnapshotRef("tools"), HandlerDigest: harness.NewDigest([]byte("test-handler")), ReleaseDigest: harness.NewDigest([]byte("test-release")),
		PolicyRevision: "policy-1", Policy: struct{}{}, RetryPolicy: harness.NoRetryPolicy(),
	}
	if _, err := NewRunCompiler().Compile(base); !errors.Is(err, ErrRunCompileInvalid) {
		t.Fatalf("Conversation compiler accepted Task mode: %v", err)
	}
	base.Mode, base.Authority.Known = harness.RunModeInteractive, false
	if _, err := NewRunCompiler().Compile(base); !errors.Is(err, ErrRunCompileInvalid) {
		t.Fatalf("Conversation compiler accepted unknown authority: %v", err)
	}
}
