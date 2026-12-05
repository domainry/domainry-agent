package agent

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestConversationRunHotExecutionFieldsStayOutOfColdPayload(t *testing.T) {
	store, database := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	a := conversationTestAuthority()
	conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "hot-projection"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "hot-projection-message", Message: "stream"}, a)
	if err != nil {
		t.Fatal(err)
	}
	var payload []byte
	if err = database.QueryRowContext(t.Context(), `SELECT payload_json FROM _agent_runs WHERE run_kind='conversation' AND run_id=?`, run.ID).Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var cold map[string]json.RawMessage
	if err = json.Unmarshal(payload, &cold); err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"agent": true, "lifecycle": true, "plan": true, "steps": true, "interaction": true,
		"write_scope": true, "background_task": true, "usage": true, "context": true,
		"memory": true, "_domainry_trace_context": true,
	}
	for key := range cold {
		if !allowed[key] {
			t.Errorf("Conversation Run payload contains non-cold field %q: %s", key, payload)
		}
	}
	for _, forbidden := range [][]byte{[]byte(`"draft_text"`), []byte(`"draft_bytes"`), []byte(`"draft_message_id"`), []byte(`"draft_message_seq"`), []byte(`"model"`), []byte(`"_domainry_eligible_at"`)} {
		if bytes.Contains(payload, forbidden) {
			t.Fatalf("cold Conversation Run payload still contains hot field %s: %s", forbidden, payload)
		}
	}
	eligible := time.Now().UTC().Add(time.Second).Truncate(time.Millisecond)
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET conversation_draft_text=?, conversation_draft_bytes=?, conversation_draft_message_id=?, conversation_draft_message_seq=?, conversation_model=?, conversation_eligible_at=? WHERE run_kind='conversation' AND run_id=?`, "partial", 7, "draft-message", 4, "model-v2", eligible.UnixMilli(), run.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.Run(t.Context(), conversation.ID, run.ID, a)
	if err != nil {
		t.Fatal(err)
	}
	if stored.DraftText != "partial" || stored.DraftBytes != 7 || stored.DraftMessageID != "draft-message" || stored.DraftMessageSeq != 4 || stored.Model != "model-v2" {
		t.Fatalf("physical Conversation projection was not authoritative: %+v", stored)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_runs SET conversation_draft_bytes=8 WHERE run_kind='conversation' AND run_id=?`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Run(t.Context(), conversation.ID, run.ID, a); err == nil || !strings.Contains(err.Error(), "physical execution projection drift") {
		t.Fatalf("corrupt draft byte projection error=%v", err)
	}
}
