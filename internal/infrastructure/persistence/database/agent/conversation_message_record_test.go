package agent

import (
	"encoding/json"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationMessagePayloadOmitsPhysicalAndReadProjectionFacts(t *testing.T) {
	message := agentsdk.ConversationMessage{
		Generation: &agentsdk.ConversationMessageGeneration{Step: 2, RunAttempt: 1, ModelAttempt: 3, Status: "completed"},
		ID:         "message-1", ConversationID: "conversation-1", RunID: "run-1", Seq: 7, Role: "assistant",
		Content: "cold content", InteractionID: "interaction-1", BackgroundTaskID: "task-1",
		Citations: []agentsdk.ConversationCitation{{}}, AccessError: "withheld", CreatedAt: time.Unix(10, 0).UTC(),
	}
	raw, err := marshalDurableJSON(conversationMessagePayloadOf(message))
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]json.RawMessage
	if err = json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"id", "conversation_id", "run_id", "seq", "role", "created_at", "citations", "access_error"} {
		if _, exists := payload[forbidden]; exists {
			t.Errorf("cold Message payload retained physical/read-projection field %q: %s", forbidden, raw)
		}
	}
	for _, required := range []string{"generation", "interaction_id", "content", "background_task_id"} {
		if _, exists := payload[required]; !exists {
			t.Errorf("cold Message payload omitted content field %q: %s", required, raw)
		}
	}
}
