package agent

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-orm/query"
)

func TestEnterpriseHistoryMemoryUsesOneCollectionQuery(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	owner := conversationOwner(authority)
	createdAt := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	messages := []agentsdk.ConversationMessage{
		{ID: "current-message", ConversationID: "current-conversation", RunID: "current-run", Seq: 1, Role: "user", Content: "Agent architecture current input", CreatedAt: createdAt.Add(4 * time.Minute)},
		{ID: "recent-assistant", ConversationID: "older-conversation", RunID: "older-run", Seq: 2, Role: "assistant", Content: "Recent transformed answer", CreatedAt: createdAt.Add(3 * time.Minute)},
		{ID: "recent-user", ConversationID: "older-conversation", RunID: "older-run", Seq: 3, Role: "user", Content: "Unrelated recent input", CreatedAt: createdAt.Add(2 * time.Minute)},
		{ID: "matching-user", ConversationID: "older-conversation", RunID: "older-run", Seq: 4, Role: "user", Content: "Agent architecture uses Go for runtime execution", CreatedAt: createdAt},
	}
	insert := query.NewInsertBuilder(store.Renderer(), conversationItemTable).Columns(
		"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq",
		"message_role", "message_has_content", "created_at", "search_text", "payload_json",
	)
	for _, message := range messages {
		payload, err := marshalDurableJSON(message)
		if err != nil {
			t.Fatal(err)
		}
		insert.Values(owner, message.ConversationID, conversationItemMessage, fmt.Sprintf("%d", message.Seq), message.ID, message.RunID, message.Seq,
			message.Role, true, message.CreatedAt.UnixMilli(), conversationMessageSearchText(message), payload)
	}
	statement, args, err := insert.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readTx.Rollback() }()
	counting := &countingConversationDB{conversationDB: readTx}
	fixture.postgresql.ResetStatementCount()
	hits, err := repository.memoryHistory(t.Context(), counting, enterprisememory.HistoryQuery{
		Terms: []string{"Agent architecture", "runtime execution", "unused term"}, ExcludeConversationID: "current-conversation", Limit: 8, IncludeRecent: true,
	}, authority)
	if statements := fixture.postgresql.StatementCount(); err != nil || counting.queries != 1 || statements != 1 {
		t.Fatalf("hits=%+v SQL=%d PostgreSQL statements=%d err=%v", hits, counting.queries, statements, err)
	}
	if len(hits) != 3 || hits[0].MessageID != "matching-user" || hits[1].MessageID != "recent-user" || hits[2].MessageID != "recent-assistant" {
		t.Fatalf("History collection lost lexical priority, recent pool, or exclusion: %+v", hits)
	}
}

func TestEnterprisePersonalRecallFiltersPhysicalEligibilityInOneQuery(t *testing.T) {
	fixture := newPostgresHarnessFixture(t)
	store, database := fixture.store, fixture.postgresql.Database()
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	owner := conversationOwner(authority)
	observedAt := time.Date(2026, 12, 4, 11, 0, 0, 0, time.UTC)
	past, future := observedAt.Add(-time.Minute), observedAt.Add(time.Minute)
	memories := []agentsdk.ConversationMemory{
		{ID: "tenant-active", Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Style", Content: "Be concise", Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}, Importance: 0.9},
		{ID: "project-active", Kind: agentsdk.ConversationMemoryKindProjectFact, Title: "Runtime", Content: "Uses Go", Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeProject, ProjectID: "project-a"}, Importance: 0.8},
		{ID: "project-other", Kind: agentsdk.ConversationMemoryKindProjectFact, Title: "Other", Content: "Uses Rust", Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeProject, ProjectID: "project-b"}},
		{ID: "disabled", Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Disabled", Content: "Hidden", Enabled: false, Status: agentsdk.AgentMemoryStatusRetracted, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}},
		{ID: "expired", Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Expired", Content: "Old", Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}, ValidUntil: &past},
		{ID: "future", Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Future", Content: "Not yet", Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}, ValidFrom: &future},
		{ID: "suppressed", Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Suppressed", Content: "Do not mention", Enabled: true, Status: agentsdk.AgentMemoryStatusActive, DoNotMention: true, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}},
	}
	insert := query.NewInsertBuilder(store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...)
	for index := range memories {
		memories[index].AppliesTo = []string{}
		memories[index].Revision = 1
		memories[index].CreatedAt, memories[index].UpdatedAt = observedAt.Add(-time.Hour), observedAt.Add(-time.Duration(index)*time.Minute)
		record, err := newConversationMemoryRecord(owner, memories[index])
		if err != nil {
			t.Fatal(err)
		}
		insert.Values(record.values()...)
	}
	statement, args, err := insert.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = readTx.Rollback() }()
	counting := &countingConversationDB{conversationDB: readTx}
	fixture.postgresql.ResetStatementCount()
	items, err := repository.recallMemories(t.Context(), counting, enterprisememory.PersonalRecallQuery{ProjectID: "project-a", ObservedAt: observedAt}, authority)
	if statements := fixture.postgresql.StatementCount(); err != nil || counting.queries != 1 || statements != 1 || len(items) != 2 || items[0].ID != "tenant-active" || items[1].ID != "project-active" {
		t.Fatalf("items=%+v SQL=%d PostgreSQL statements=%d err=%v", items, counting.queries, statements, err)
	}
}
