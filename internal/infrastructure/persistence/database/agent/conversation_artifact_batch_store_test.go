package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

func TestConversationArtifactRecordBatchKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("records_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			requests := make([]dataaccess.ConversationArtifactRecordQuery, size)
			insert := query.NewInsertBuilder(fixture.store.Renderer(), "_agent_artifact_versions").Columns("owner_key", "artifact_id", "version", "payload_json")
			for index := 0; index < size; index++ {
				request := dataaccess.ConversationArtifactRecordQuery{ArtifactID: fmt.Sprintf("artifact-batch-%03d", index), Version: int64(index + 1)}
				requests[index] = request
				record := persistence.ConversationArtifactRecord{Artifact: agentsdk.ConversationArtifact{ID: request.ArtifactID, Version: request.Version}, Sources: &agentsdk.ConversationSources{Version: 1}}
				payload, err := marshalDurableJSON(record)
				if err != nil {
					t.Fatal(err)
				}
				insert.Values(conversationOwner(authority), request.ArtifactID, request.Version, payload)
			}
			statement, args, err := insert.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}

			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationArtifactRecords(t.Context(), requests, authority)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("Artifact records=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Err != nil || result.Query != requests[index] || result.Record.Artifact.ID != requests[index].ArtifactID || result.Record.Artifact.Version != requests[index].Version {
					t.Fatalf("result %d changed identity: %+v", index, result)
				}
			}
		})
	}
}

func TestConversationTaskArtifactBatchKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("task_artifacts_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			authority := conversationTestAuthority()
			now := time.Now().UTC().Truncate(time.Millisecond)
			requests := make([]dataaccess.ConversationTaskArtifactQuery, size)
			insert := query.NewInsertBuilder(fixture.store.Renderer(), "_agent_artifacts").Columns(
				"owner_key", "artifact_id", "version", "title", "search_title", "kind", "sha256", "byte_count",
				"source_conversation_id", "source_run_id", "created_at", "updated_at",
			)
			for index := range requests {
				conversationID := fmt.Sprintf("task-artifact-conversation-%03d", index)
				runID := fmt.Sprintf("task-artifact-run-%03d", index)
				artifact := agentsdk.ConversationArtifact{
					ID: fmt.Sprintf("task-artifact-item-%03d", index), Version: 1, Title: "Artifact", Kind: "markdown",
					SHA256: strings.Repeat("a", 64), Bytes: 1, SourceConversationID: conversationID, SourceRunID: runID,
					CreatedAt: now.Add(time.Duration(index) * time.Millisecond), UpdatedAt: now.Add(time.Duration(index) * time.Millisecond),
				}
				insert.Values(newConversationArtifactRecord(artifact).insertValues(conversationOwner(authority))...)
				requests[index] = dataaccess.ConversationTaskArtifactQuery{ConversationID: conversationID, RunID: runID, Authority: authority}
			}
			statement, args, err := insert.Build()
			if err != nil {
				t.Fatal(err)
			}
			if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement, args...); err != nil {
				t.Fatal(err)
			}

			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationTaskArtifacts(t.Context(), requests)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("Task Artifact results=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != requests[index] || result.Err != nil || len(result.Items) != 1 || result.Items[0].SourceRunID != requests[index].RunID {
					t.Fatalf("Task Artifact result %d changed identity/value: %+v", index, result)
				}
			}
		})
	}
}

func TestConversationTaskArtifactBatchBoundsEachRunPartition(t *testing.T) {
	store, database := openAgentStore(t)
	repository := newTestConversationStore(t, store)
	authority := conversationTestAuthority()
	now := time.Now().UTC().Truncate(time.Millisecond)
	insert := query.NewInsertBuilder(store.Renderer(), "_agent_artifacts").Columns(
		"owner_key", "artifact_id", "version", "title", "search_title", "kind", "sha256", "byte_count",
		"source_conversation_id", "source_run_id", "created_at", "updated_at",
	)
	for runIndex, count := range []int{51, 3} {
		for artifactIndex := 0; artifactIndex < count; artifactIndex++ {
			id := fmt.Sprintf("task-artifact-%d-%03d", runIndex, artifactIndex)
			created := now.Add(time.Duration(artifactIndex) * time.Millisecond)
			artifact := agentsdk.ConversationArtifact{
				ID: id, Version: 1, Title: "Artifact " + id, Kind: "markdown", SHA256: strings.Repeat("a", 64), Bytes: 1,
				SourceConversationID: fmt.Sprintf("conversation-%d", runIndex), SourceRunID: fmt.Sprintf("run-%d", runIndex), CreatedAt: created, UpdatedAt: created,
			}
			insert.Values(newConversationArtifactRecord(artifact).insertValues(conversationOwner(authority))...)
		}
	}
	statement, args, err := insert.Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
	requests := []dataaccess.ConversationTaskArtifactQuery{
		{ConversationID: "conversation-0", RunID: "run-0", Authority: authority},
		{ConversationID: "conversation-1", RunID: "run-1", Authority: authority},
	}
	results, err := repository.ConversationTaskArtifacts(t.Context(), requests)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || len(results[0].Items) != 50 || results[0].Complete || len(results[1].Items) != 3 || !results[1].Complete {
		t.Fatalf("Task Artifact batch result=%+v", results)
	}
	if results[0].Items[0].ID != "task-artifact-0-050" || results[1].Items[0].ID != "task-artifact-1-002" {
		t.Fatalf("Task Artifact ordering changed: first=%q second=%q", results[0].Items[0].ID, results[1].Items[0].ID)
	}
}
