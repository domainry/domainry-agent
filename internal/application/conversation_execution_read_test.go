package application

import (
	"context"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

type archivedExecutionLinkRepository struct {
	persistence.ConversationRepository
	runs map[string]agentsdk.ConversationRun
}

func (r *archivedExecutionLinkRepository) Run(_ context.Context, conversationID, runID string, _ agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	return r.runs[conversationID+"\x00"+runID], nil
}

func TestExecutionLinksAreLeadingPrivateSystemMetadata(t *testing.T) {
	history := []agentsdk.ConversationMessage{
		{ID: "user-1", ConversationID: "conversation-1", Seq: 1, Role: "user", Content: "first"},
		{ID: "assistant-1", ConversationID: "conversation-1", RunID: "run-1", Seq: 2, Role: "assistant", Content: "first answer"},
		{ID: "user-2", ConversationID: "conversation-1", Seq: 3, Role: "user", Content: "second"},
		{ID: "assistant-2", ConversationID: "conversation-1", RunID: "run-2", Seq: 4, Role: "assistant", Content: "second answer"},
		{ID: "user-3", ConversationID: "conversation-1", Seq: 5, Role: "user", Content: "current request"},
	}
	messages := appendConversationHistoryMessages([]agentsdk.ConversationModelMessage{{Role: "system", Content: "stable instructions"}}, history, true)
	if len(messages) != len(history)+2 || messages[1].Role != "system" || !strings.HasPrefix(messages[1].Content, "Recent execution links") {
		t.Fatalf("execution locators were not kept in one leading system message: %#v", messages)
	}
	if strings.Index(messages[1].Content, `"run_id":"run-2"`) > strings.Index(messages[1].Content, `"run_id":"run-1"`) {
		t.Fatal("execution locators are not newest first")
	}
	for _, message := range messages[2:] {
		if strings.Contains(message.Content, "Recent execution links") {
			t.Fatal("private execution metadata leaked into public conversation roles")
		}
	}
	if messages[len(messages)-1].Role != "user" || messages[len(messages)-1].Content != "current request" {
		t.Fatal("current user request is no longer the last conversation message")
	}
}

func TestExecutionLinksAreOmittedWithoutHistoricalAssistantRun(t *testing.T) {
	history := []agentsdk.ConversationMessage{{ID: "user-1", ConversationID: "conversation-1", Seq: 1, Role: "user", Content: "current request"}}
	messages := appendConversationHistoryMessages(nil, history, true)
	if len(messages) != 1 || messages[0].Role != "user" {
		t.Fatalf("empty execution metadata was injected: %#v", messages)
	}
}

func TestArchivedExecutionLinksRecoverExactFactsWithoutCopyingValues(t *testing.T) {
	authority := agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", WorkspaceID: "workspace", UserID: "user"}
	secret := "verification-code-never-copy"
	repo := &archivedExecutionLinkRepository{runs: map[string]agentsdk.ConversationRun{
		"conversation-1\x00run-source": {
			ID: "run-source", ConversationID: "conversation-1", UserSeq: 1,
			Steps: []agentsdk.ConversationStepView{{Number: 0, Calls: []agentsdk.ConversationToolView{{
				Name: "get_record", Status: "completed", Arguments: `{"record_id":"` + secret + `"}`,
				Citations: []agentsdk.ConversationCitation{{Operation: "get_record", ObjectKey: "deployment", RecordID: "record-42", Excerpt: secret}},
			}}}},
		},
		"conversation-1\x00run-filler": {ID: "run-filler", ConversationID: "conversation-1", UserSeq: 3},
	}}
	service := &ConversationService{repo: repo}
	message, err := service.conversationArchivedExecutionLinkMessage(t.Context(), agentsdk.ConversationSummary{
		ID: "summary-1", ThroughSeq: 4,
		Sources: &agentsdk.ConversationSources{Version: 1, Runs: []agentsdk.ConversationRunReference{
			{ConversationID: "conversation-1", RunID: "run-filler"},
			{ConversationID: "conversation-1", RunID: "run-source"},
		}},
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{`"run_id":"run-source"`, `"user_seq":1`, `"tools":["get_record"]`, `"object_key":"deployment"`, `"record_id":"record-42"`, "never guess", "tool_result_read"} {
		if !strings.Contains(message.Content, required) {
			t.Fatalf("archived locator missing %q: %s", required, message.Content)
		}
	}
	for _, forbidden := range []string{secret, `"run_id":"run-filler"`, `"arguments"`, `"excerpt"`} {
		if strings.Contains(message.Content, forbidden) {
			t.Fatalf("archived locator leaked %q: %s", forbidden, message.Content)
		}
	}
}
