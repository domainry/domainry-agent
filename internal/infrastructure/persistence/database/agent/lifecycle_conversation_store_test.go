package agent

import (
	"bytes"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationLifecycleArchivesCompleteGraphAndFencesPurge(t *testing.T) {
	store, db := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	a := conversationTestAuthority()
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	conversation, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "retained", Title: "Retained"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repo.Enqueue(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "retained-message", Message: "retained user input"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Cancel(t.Context(), conversation.ID, run.ID, a); err != nil {
		t.Fatal(err)
	}
	conversation, err = repo.Get(t.Context(), conversation.ID, a)
	if err != nil {
		t.Fatal(err)
	}
	archived := true
	conversation, err = repo.Update(t.Context(), conversation.ID, agentsdk.ConversationUpdate{ExpectedRevision: conversation.Revision, Archived: &archived}, a)
	if err != nil {
		t.Fatal(err)
	}
	conversation.UpdatedAt = old
	if _, err = db.ExecContext(t.Context(), `UPDATE _agent_conversations SET created_at=?, updated_at=? WHERE owner_key=? AND conversation_id=?`, old.UnixMilli(), old.UnixMilli(), conversationOwner(a), conversation.ID); err != nil {
		t.Fatal(err)
	}
	externalResult := agentsdk.ConversationToolResult{Status: "completed", Content: []byte(`{"content":"retained external response"}`)}
	externalCall := agentpersistence.ConversationToolExecution{
		Step: 1, Call: agentsdk.ConversationToolCall{ID: "web_fetch", Name: "web_fetch", Arguments: `{}`},
		Definition:     agentsdk.ConversationToolDefinition{Key: "web_fetch", Version: "1", ActionKey: "web.fetch", Effect: "read"},
		IdempotencyKey: "lifecycle-test", State: "completed", Result: &externalResult, CreatedAt: old, UpdatedAt: old,
	}
	external := agentTestDurableJSON(t, externalCall)
	statement, args, buildErr := query.NewInsertBuilder(store.Renderer(), conversationToolCallTable).Columns(conversationToolRecordColumns...).
		Values(conversationToolRecordValues(conversationOwner(a), conversation.ID, run.ID, 1, externalCall, external)...).Build()
	if buildErr != nil {
		t.Fatal(buildErr)
	}
	if _, err = db.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	active, err := repo.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "active", Title: "Active"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.Enqueue(t.Context(), active.ID, agentsdk.ConversationSend{ClientMessageID: "active-message", Message: "must not purge"}, a); err != nil {
		t.Fatal(err)
	}
	active, err = repo.Get(t.Context(), active.ID, a)
	if err != nil {
		t.Fatal(err)
	}
	active.Archived, active.UpdatedAt = true, old
	if _, err = db.ExecContext(t.Context(), `UPDATE _agent_conversations SET archived=1, created_at=?, updated_at=? WHERE owner_key=? AND conversation_id=?`, old.UnixMilli(), old.UnixMilli(), conversationOwner(a), active.ID); err != nil {
		t.Fatal(err)
	}
	lifecycle := NewLifecycleStore(store)
	candidates, err := lifecycle.ListLifecycleCandidates(t.Context(), a.TenantID, agentpersistence.LifecycleQuery{PolicyKey: "agent.dialog.v1", Now: now, Retention: 24 * time.Hour, StatusRetention: map[string]time.Duration{"archived": 24 * time.Hour}})
	if err != nil || len(candidates) != 1 {
		t.Fatalf("candidates=%+v err=%v", candidates, err)
	}
	candidate := candidates[0]
	if candidate.ResourceType != "agent.conversation" || candidate.ResourceID != conversation.ID || candidate.Revision != conversation.Revision || !candidate.UpdatedAt.Equal(old) || !bytes.Contains(candidate.Payload, []byte("retained user input")) || !bytes.Contains(candidate.Payload, []byte("retained external response")) {
		t.Fatalf("candidate=%+v payload=%s", candidate, candidate.Payload)
	}
	if deleted, err := lifecycle.DeleteLifecycleCandidates(t.Context(), "another-tenant", lifecycleDeleteCandidates(candidate)); err != nil || deleted != 0 {
		t.Fatalf("cross-tenant deleted=%d err=%v", deleted, err)
	}
	stale := candidate
	stale.Revision++
	if deleted, err := lifecycle.DeleteLifecycleCandidates(t.Context(), a.TenantID, lifecycleDeleteCandidates(stale)); err != nil || deleted != 0 {
		t.Fatalf("stale deleted=%d err=%v", deleted, err)
	}
	if deleted, err := lifecycle.DeleteLifecycleCandidates(t.Context(), a.TenantID, lifecycleDeleteCandidates(candidate)); err != nil || deleted != 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	if _, err = repo.Get(t.Context(), conversation.ID, a); err == nil {
		t.Fatal("eligible conversation survived purge")
	}
	var calls int
	if err = db.QueryRowContext(t.Context(), `SELECT count(*) FROM _agent_tool_calls WHERE owner_key=? AND conversation_id=?`, conversationOwner(a), conversation.ID).Scan(&calls); err != nil || calls != 0 {
		t.Fatalf("tool calls=%d err=%v", calls, err)
	}
	if _, err = repo.Get(t.Context(), active.ID, a); err != nil {
		t.Fatal("active run was purged", err)
	}
}
