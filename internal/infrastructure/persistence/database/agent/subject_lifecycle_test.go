package agent

import (
	"bytes"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	lifecyclemodel "github.com/domainry/domainry-lifecycle-sdk/model"
)

func TestAgentSubjectLifecycleErasesOwnedExecutionGraphOnly(t *testing.T) {
	store, db := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	a := conversationTestAuthority()
	a.UserID = "alice"
	b := a
	b.UserID = "bob"
	alice, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "alice-conversation", Title: "Alice"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Enqueue(t.Context(), alice.ID, agentsdk.ConversationSend{ClientMessageID: "alice-message", Message: "Alice execution secret"}, a); err != nil {
		t.Fatal(err)
	}
	bob, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "bob-conversation", Title: "Bob"}, b)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Enqueue(t.Context(), bob.ID, agentsdk.ConversationSend{ClientMessageID: "bob-message", Message: "Bob execution secret"}, b); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{alice.ID, bob.ID} {
		if _, err = db.ExecContext(t.Context(), `INSERT INTO _agent_conversation_work_budgets(runtime_id,tenant_id,root_conversation_id,revision,max_input_tokens,max_output_tokens,max_duration_milliseconds,usage_started_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, a.RuntimeID, a.TenantID, root, int64(1), int64(1), int64(1), int64(1000), int64(1), int64(1)); err != nil {
			t.Fatal(err)
		}
	}
	for _, fixture := range []struct {
		authority agentsdk.ConversationAuthority
		root      string
		source    string
	}{
		{authority: a, root: alice.ID, source: "alice-step-source-only"},
		{authority: b, root: bob.ID, source: "bob-step-source-only"},
	} {
		if _, err = db.ExecContext(t.Context(), `INSERT INTO _agent_step_sources(owner_key,conversation_id,run_id,step_no,source_no,source_conversation_id,source_run_id,before_step) VALUES(?,?,?,?,?,?,?,?)`, conversationOwner(fixture.authority), fixture.root, "subject-export-run", int64(0), int64(0), fixture.source, "subject-export-source-run", int64(0)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = repo.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{ID: "prefs:alice.v1", Title: "Alice preference", Content: "private", Enabled: true}, a); err != nil {
		t.Fatal(err)
	}
	lifecycle := NewSubjectLifecycle(store, a.RuntimeID)
	preview, err := lifecycle.PreviewSubject(t.Context(), a.TenantID, a.UserID)
	if err != nil || !bytes.Contains(preview, []byte(`"_agent_conversations":1`)) || !bytes.Contains(preview, []byte(`"_agent_runs":1`)) || !bytes.Contains(preview, []byte(`"_agent_conversation_items":`)) || !bytes.Contains(preview, []byte(`"_agent_user_memories":1`)) {
		t.Fatalf("preview=%s err=%v", preview, err)
	}
	exported, err := lifecycle.ExportSubjectForRequest(t.Context(), "export", a.TenantID, a.UserID)
	if err != nil || !bytes.Contains(exported, []byte("Alice execution secret")) || !bytes.Contains(exported, []byte("alice-step-source-only")) || bytes.Contains(exported, []byte("Bob execution secret")) || bytes.Contains(exported, []byte("bob-step-source-only")) {
		t.Fatalf("export=%s err=%v", exported, err)
	}
	if _, err = lifecycle.EraseSubjectForRequest(t.Context(), "held", a.TenantID, a.UserID, []lifecyclemodel.LegalHold{{HoldID: "hold"}}); err == nil {
		t.Fatal("legal hold did not block Agent erasure")
	}
	receipt, err := lifecycle.EraseSubjectForRequest(t.Context(), "erase-alice", a.TenantID, a.UserID, nil)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := lifecycle.EraseSubjectForRequest(t.Context(), "erase-alice", a.TenantID, a.UserID, nil)
	if err != nil || !bytes.Equal(receipt, replayed) {
		t.Fatalf("receipt replay=%s err=%v", replayed, err)
	}
	var steps int
	if err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _subject_steps WHERE tenant_id=? AND request_id=? AND owner='agent' AND operation='erase'`, a.TenantID, "erase-alice").Scan(&steps); err != nil || steps != 1 {
		t.Fatalf("shared Agent subject steps=%d err=%v", steps, err)
	}
	if _, err = repo.Get(t.Context(), alice.ID, a); err == nil {
		t.Fatal("Alice conversation survived")
	}
	if memories, err := repo.Memories(t.Context(), a); err != nil || len(memories) != 0 {
		t.Fatalf("Alice memories=%+v err=%v", memories, err)
	}
	if _, err = repo.Get(t.Context(), bob.ID, b); err != nil {
		t.Fatal("Bob conversation was removed", err)
	}
	var aliceBudgets, bobBudgets int
	if err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_conversation_work_budgets WHERE root_conversation_id=?`, alice.ID).Scan(&aliceBudgets); err != nil || aliceBudgets != 0 {
		t.Fatalf("Alice work budgets=%d err=%v", aliceBudgets, err)
	}
	if err = db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM _agent_conversation_work_budgets WHERE root_conversation_id=?`, bob.ID).Scan(&bobBudgets); err != nil || bobBudgets != 1 {
		t.Fatalf("Bob work budgets=%d err=%v", bobBudgets, err)
	}
}
