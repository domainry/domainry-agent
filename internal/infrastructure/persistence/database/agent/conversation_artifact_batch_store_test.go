package agent

import (
	"fmt"
	"testing"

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
