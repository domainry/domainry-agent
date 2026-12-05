package agent

import (
	"database/sql"
	"fmt"
	"strconv"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationMemorySourcesUsesFixedStageBatchReadsForOneTenAndHundredItems(t *testing.T) {
	for _, width := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("items_%d", width), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			store, database := fixture.store, fixture.postgresql.Database()
			repository := newTestConversationStore(t, store)
			authority := conversationTestAuthority()
			owner := conversationOwner(authority)
			memoryRows := query.NewInsertBuilder(store.Renderer(), "_agent_user_memories").Columns(conversationMemoryRecordColumns...)
			messageRows := query.NewInsertBuilder(store.Renderer(), conversationItemTable).Columns("owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "message_role", "message_has_content", "created_at", "search_text", "payload_json")
			memoryCount, messageCount := 0, 0
			queries := make([]enterprisememory.SourceQuery, width)
			for index := 0; index < width; index++ {
				revision := int64(index + 1)
				if index%2 == 0 {
					id := fmt.Sprintf("memory_%03d", index)
					memory := agentsdk.ConversationMemory{ID: id, Kind: agentsdk.ConversationMemoryKindUserPreference, Title: "Preference", Content: fmt.Sprintf("value-%d", index), Enabled: true, Status: agentsdk.AgentMemoryStatusActive, Scope: agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeTenant}, AppliesTo: []string{}, Revision: revision, CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(revision+1, 0).UTC()}
					record, err := newConversationMemoryRecord(owner, memory)
					if err != nil {
						t.Fatal(err)
					}
					memoryRows.Values(record.values()...)
					memoryCount++
					queries[index] = enterprisememory.SourceQuery{Authority: authority, Item: agentsdk.MemoryContextItem{ID: id, ProviderKey: agentsdk.AgentMemoryProviderPersonal, Revision: strconv.FormatInt(revision, 10), Source: agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderPersonal, SourceID: id, SourceRevision: strconv.FormatInt(revision, 10)}}}
					continue
				}
				conversationID, messageID := fmt.Sprintf("conversation_%03d", index), fmt.Sprintf("message_%03d", index)
				message := agentsdk.ConversationMessage{ID: messageID, ConversationID: conversationID, RunID: fmt.Sprintf("run_%03d", index), Seq: revision, Role: "assistant", Content: fmt.Sprintf("answer-%d", index), CreatedAt: time.Unix(revision, 0).UTC()}
				messageRows.Values(owner, conversationID, conversationItemMessage, strconv.FormatInt(revision, 10), messageID, message.RunID, revision, message.Role, true, message.CreatedAt.UnixMilli(), conversationMessageSearchText(message), conversationMessagePayloadParam(message))
				messageCount++
				queries[index] = enterprisememory.SourceQuery{Authority: authority, Item: agentsdk.MemoryContextItem{ID: "history_" + messageID, ProviderKey: agentsdk.AgentMemoryProviderHistory, Revision: strconv.FormatInt(revision, 10), Source: agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderHistory, SourceID: messageID, SourceRevision: strconv.FormatInt(revision, 10), URI: "conversation://" + conversationID + "/messages/" + messageID}}}
			}
			if memoryCount > 0 {
				statement, args, err := memoryRows.Build()
				if err != nil {
					t.Fatal(err)
				}
				if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
					t.Fatal(err)
				}
			}
			if messageCount > 0 {
				statement, args, err := messageRows.Build()
				if err != nil {
					t.Fatal(err)
				}
				if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
					t.Fatal(err)
				}
			}
			readTx, err := database.BeginTx(t.Context(), &sql.TxOptions{ReadOnly: true})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = readTx.Rollback() }()
			counting := &countingConversationDB{conversationDB: readTx}
			fixture.postgresql.ResetStatementCount()
			results, err := repository.conversationMemorySources(t.Context(), counting, queries)
			wantQueries := 1
			if messageCount > 0 {
				wantQueries = 2
			}
			if statements := fixture.postgresql.StatementCount(); err != nil || len(results) != width || counting.queries != wantQueries || statements != int64(wantQueries) {
				t.Fatalf("width=%d results=%d SQL=%d PostgreSQL statements=%d want=%d err=%v", width, len(results), counting.queries, statements, wantQueries, err)
			}
			for index, result := range results {
				if result.Err != nil || result.Query.Item.ID != queries[index].Item.ID || (result.Memory == nil) == (result.Message == nil) {
					t.Fatalf("result %d lost identity or source: %#v", index, result)
				}
			}
		})
	}
}

func TestConversationMemoryReadsUsePhysicalProjectionAsAuthority(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	memory, err := repository.WriteMemory(t.Context(), agentsdk.ConversationMemoryWrite{
		ID: "memory_projection", Kind: agentsdk.ConversationMemoryKindProjectFact,
		Title: "Database", Content: "Use SQLite", Enabled: true,
		Scope:  agentsdk.ConversationMemoryScope{Kind: agentsdk.ConversationMemoryScopeProject, ProjectID: "project-a"},
		Source: &agentsdk.ConversationMemorySource{Kind: "manual", ProviderKey: agentsdk.AgentMemoryProviderPersonal, SourceID: "message-a", SourceRevision: "7", CapturedAt: time.Unix(10, 0).UTC()},
	}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), `UPDATE _agent_user_memories SET status='candidate' WHERE owner_key=? AND memory_id=?`, conversationOwner(authority), memory.ID); err != nil {
		t.Fatal(err)
	}
	stored, err := repository.Memories(t.Context(), authority)
	if err != nil || len(stored) != 1 || stored[0].Status != agentsdk.AgentMemoryStatusCandidate {
		t.Fatalf("Memory list ignored physical status: memories=%+v err=%v", stored, err)
	}
	results, err := repository.ConversationMemorySources(t.Context(), []enterprisememory.SourceQuery{{
		Authority: authority,
		Item:      agentsdk.MemoryContextItem{ID: memory.ID, ProviderKey: agentsdk.AgentMemoryProviderPersonal, Revision: strconv.FormatInt(memory.Revision, 10), Source: agentsdk.AgentMemorySource{ProviderKey: agentsdk.AgentMemoryProviderPersonal, SourceID: memory.ID, SourceRevision: strconv.FormatInt(memory.Revision, 10)}},
	}})
	if err != nil || len(results) != 1 || results[0].Err != nil || results[0].Memory == nil || results[0].Memory.Status != agentsdk.AgentMemoryStatusCandidate {
		t.Fatalf("Memory source recovery ignored physical status: results=%+v err=%v", results, err)
	}
}
