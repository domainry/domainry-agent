package application

import (
	"fmt"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func conversationRecallTestClaim() persistence.ConversationClaim {
	return persistence.ConversationClaim{
		Authority: agentsdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user"},
		Run:       agentsdk.ConversationRun{ID: "run", ConversationID: "conversation"},
	}
}

func TestConversationRecallQueriesPreferSpecificTerms(t *testing.T) {
	history := []agentsdk.ConversationMessage{
		{Seq: 7, Role: "assistant", Content: "We discussed project Granite and ticket OPS-317."},
		{Seq: 8, Role: "user", Content: "之前 Granite 的 OPS-317 任务最后决定是什么？"},
	}
	query := conversationRecallQuery(history)
	if !strings.Contains(query, "OPS-317") || !strings.Contains(query, "Recent unsummarized context") {
		t.Fatalf("recall query lost the active reference: %q", query)
	}
	queries := conversationRecallSearchQueries(history)
	joined := strings.Join(queries, " ")
	if !strings.Contains(joined, "OPS") && !strings.Contains(joined, "Granite") {
		t.Fatalf("specific lookup terms were not retained: %#v", queries)
	}
	for _, value := range queries {
		if weakConversationRecallTerm(value) {
			t.Fatalf("weak lookup term escaped filtering: %q", value)
		}
	}
	if !conversationRecallIntent(query) {
		t.Fatal("backward-looking request was not recognized")
	}
	if conversationRecallIntent("Write a new deployment script") {
		t.Fatal("a forward-only request should not trigger historical recall")
	}
}

func TestConversationRecallMessageIsBoundedAndChronological(t *testing.T) {
	candidates := map[string]*conversationRecallCandidate{}
	for index := 0; index < 12; index++ {
		id := fmt.Sprintf("message-%02d", index)
		addConversationRecallCandidate(candidates, agentsdk.ConversationHistoryHit{
			ConversationID: "conversation", MessageID: id, RunID: fmt.Sprintf("run-%02d", index), Seq: int64(index + 1),
			Role: "user", Excerpt: fmt.Sprintf("fact-%02d %s", index, strings.Repeat("内容", 600)),
		}, 0.9-float64(index)/100, true, false)
	}
	message, err := conversationRecallMessage(conversationRecallTestClaim(), agentsdk.ConversationSummary{ID: "summary", ConversationID: "conversation", ThroughSeq: 20}, "current question", candidates, conversationRecallMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if message.Role != agentharness.ContextDataRole || !strings.Contains(message.Content, `"context_type":"conversation_recall"`) {
		t.Fatalf("missing recall framing: %+v", message)
	}
	if len(message.Content) > conversationRecallMaxBytes {
		t.Fatalf("recall block is %d bytes, limit %d", len(message.Content), conversationRecallMaxBytes)
	}
	if strings.Count(message.Content, `"message_id"`) > conversationRecallMaxItems {
		t.Fatalf("recall block exceeded the item limit: %s", message.Content)
	}
	first, second := strings.Index(message.Content, `"seq":1`), strings.Index(message.Content, `"seq":2`)
	if first < 0 || second < 0 || first > second {
		t.Fatalf("selected evidence is not chronological: %s", message.Content)
	}
	compact, err := conversationRecallMessage(conversationRecallTestClaim(), agentsdk.ConversationSummary{ID: "summary", ConversationID: "conversation", ThroughSeq: 20}, "current question", candidates, 768)
	if err != nil {
		t.Fatal(err)
	}
	if compact.Content != "" && len(compact.Content) > 768 {
		t.Fatalf("recall did not honor the available context budget: %d", len(compact.Content))
	}
}

func TestConversationRecallRejectsUnsummarizedAndIrrelevantCandidates(t *testing.T) {
	candidates := map[string]*conversationRecallCandidate{}
	addConversationRecallCandidate(candidates, agentsdk.ConversationHistoryHit{ConversationID: "conversation", MessageID: "irrelevant", Seq: 2, Role: "user", Excerpt: "unrelated"}, 0.49, false, true)
	message, err := conversationRecallMessage(conversationRecallTestClaim(), agentsdk.ConversationSummary{ID: "summary", ConversationID: "conversation", ThroughSeq: 4}, "question", candidates, conversationRecallMaxBytes)
	if err != nil {
		t.Fatal(err)
	}
	if message.Content != "" {
		t.Fatalf("irrelevant evidence was injected: %s", message.Content)
	}
}
