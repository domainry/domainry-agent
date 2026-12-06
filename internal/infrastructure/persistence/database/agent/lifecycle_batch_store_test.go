package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentstate "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	ormdialect "github.com/domainry/domainry-orm/dialect"
	"github.com/domainry/domainry-orm/query"
)

func lifecycleDeleteCandidates(values ...agentpersistence.LifecycleCandidate) []dataaccess.LifecycleDeleteCandidate {
	out := make([]dataaccess.LifecycleDeleteCandidate, len(values))
	for index, value := range values {
		resourceType := value.ResourceType
		if resourceType == "" {
			resourceType = "agent.state"
		}
		out[index] = dataaccess.LifecycleDeleteCandidate{
			ResourceType: resourceType, ResourceID: value.ResourceID, OwnerKey: value.OwnerKey, Revision: value.Revision,
			StateKind: value.State.Kind, StateKey: value.State.Key, StateUpdatedAt: value.State.UpdatedAt,
		}
	}
	return out
}

func lifecycleStateCandidates(size int, now time.Time) ([]agentstate.AgentStateRecord, []dataaccess.LifecycleDeleteCandidate) {
	states := make([]agentstate.AgentStateRecord, size)
	candidates := make([]dataaccess.LifecycleDeleteCandidate, size)
	for index := range states {
		states[index] = agentstate.AgentStateRecord{
			TenantID: "tenant-lifecycle", Kind: "session", Key: fmt.Sprintf("lifecycle-%03d", index),
			Payload: []byte(`{"archived":true}`), UpdatedAt: now.Add(-time.Duration(index+1) * time.Second).UnixNano(),
		}
		candidates[index] = dataaccess.LifecycleDeleteCandidate{
			ResourceType: "agent.state", ResourceID: "session:" + states[index].Key,
			StateKind: states[index].Kind, StateKey: states[index].Key, StateUpdatedAt: states[index].UpdatedAt,
		}
	}
	return states, candidates
}

func TestLifecycleCorrelatedSubqueriesDoNotBindProjectionConstants(t *testing.T) {
	baseRenderer, err := ormdialect.New(ormdialect.Postgres)
	if err != nil {
		t.Fatal(err)
	}
	renderer := baseRenderer.WithSchema("lifecycle_query_test")
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	statement, args, err := buildConversationLifecycleCandidateQuery(renderer, "tenant-lifecycle", agentpersistence.LifecycleQuery{
		Now: now, Retention: 24 * time.Hour, StatusRetention: map[string]time.Duration{"archived": 24 * time.Hour}, Limit: 100,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(args) < 4 || args[3] != agentRunKindConversation || strings.Contains(statement, "NOT EXISTS (SELECT $") || !strings.Contains(statement, `SELECT "lifecycle_active_run"."run_id"`) {
		t.Fatalf("candidate query has unstable correlated projection: statement=%s args=%#v", statement, args)
	}

	statement, args, err = buildConversationLifecycleTaskPlanDelete(renderer, []lifecycleConversationKey{{owner: "owner", id: "conversation"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(statement, "EXISTS (SELECT $") || !strings.Contains(statement, `SELECT "lifecycle_task"."task_id"`) {
		t.Fatalf("task plan query has unstable correlated projection: statement=%s args=%#v", statement, args)
	}
	for index, arg := range args {
		if _, ok := arg.(string); !ok {
			t.Fatalf("task plan query argument %d is not an identity/status string: %#v", index, arg)
		}
	}
}

func TestLifecycleStateDeleteBatchDeletesOneTenAndOneHundredWithOneCollectionCall(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("states_%d", size), func(t *testing.T) {
			store, _ := openAgentStore(t)
			now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			states, candidates := lifecycleStateCandidates(size, now)
			if err := NewAgentStateStore(store).PutBatch(t.Context(), "tenant-lifecycle", states); err != nil {
				t.Fatal(err)
			}
			deleted, err := NewLifecycleStore(store).DeleteLifecycleCandidates(t.Context(), "tenant-lifecycle", candidates)
			if err != nil || deleted != size {
				t.Fatalf("deleted=%d/%d err=%v", deleted, size, err)
			}
			remaining, err := NewAgentStateStore(store).List(t.Context(), "tenant-lifecycle", "session", "", "")
			if err != nil || len(remaining) != 0 {
				t.Fatalf("remaining=%d err=%v", len(remaining), err)
			}
		})
	}
}

func TestLifecycleStateDeleteBatchKeepsPostgreSQLStatementsConstant(t *testing.T) {
	var expected int64
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("states_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			states, candidates := lifecycleStateCandidates(size, now)
			if err := NewAgentStateStore(fixture.store).PutBatch(t.Context(), "tenant-lifecycle", states); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			deleted, err := NewLifecycleStore(fixture.store).DeleteLifecycleCandidates(t.Context(), "tenant-lifecycle", candidates)
			statements := fixture.postgresql.StatementCount()
			if err != nil || deleted != size {
				t.Fatalf("deleted=%d/%d statements=%d err=%v", deleted, size, statements, err)
			}
			if size == 1 {
				expected = statements
			} else if statements != expected {
				t.Fatalf("size=%d PostgreSQL statements=%d want=%d", size, statements, expected)
			}
		})
	}
}

func TestConversationLifecycleReadKeepsPostgreSQLStatementsConstant(t *testing.T) {
	var expected int64
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("conversations_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
			old := now.Add(-48 * time.Hour)
			for index := 0; index < size; index++ {
				conversation, err := repository.Create(t.Context(), agentsdk.ConversationCreate{ClientID: fmt.Sprintf("lifecycle-%03d", index), Title: "Lifecycle"}, authority)
				if err != nil {
					t.Fatal(err)
				}
				archived := true
				if _, err = repository.Update(t.Context(), conversation.ID, agentsdk.ConversationUpdate{ExpectedRevision: conversation.Revision, Archived: &archived}, authority); err != nil {
					t.Fatal(err)
				}
			}
			statement, args, err := query.NewUpdateBuilder(fixture.store.Renderer(), "_agent_conversations").
				Set("created_at", old.Add(-time.Hour).UnixMilli()).
				Set("updated_at", old.UnixMilli()).
				Where(query.Equal("owner_key", conversationOwner(authority))).Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.store.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}
			fixture.postgresql.ResetStatementCount()
			candidates, err := NewLifecycleStore(fixture.store).ListLifecycleCandidates(t.Context(), authority.TenantID, agentpersistence.LifecycleQuery{
				PolicyKey: "agent.dialog.v1", Now: now, Retention: 24 * time.Hour, StatusRetention: map[string]time.Duration{"archived": 24 * time.Hour}, Limit: size,
			})
			statements := fixture.postgresql.StatementCount()
			if err != nil || len(candidates) != size {
				t.Fatalf("candidates=%d/%d statements=%d err=%v", len(candidates), size, statements, err)
			}
			if size == 1 {
				expected = statements
			} else if statements != expected {
				t.Fatalf("size=%d PostgreSQL statements=%d want=%d", size, statements, expected)
			}
		})
	}
}
