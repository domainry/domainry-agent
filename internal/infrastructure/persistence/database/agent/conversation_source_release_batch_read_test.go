package agent

import (
	"fmt"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func TestConversationSourceReleaseBatchReadKeepsPostgreSQLStatementsConstant(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("releases_%d", size), func(t *testing.T) {
			fixture := newPostgresHarnessFixture(t)
			repository := newTestConversationStore(t, fixture.store)
			reader := conversationTestAuthority()
			producer := reader
			producer.RoleKey = "publisher-role"
			requests := make([]dataaccess.ConversationSourceReleaseQuery, size)
			prepared := make([]preparedConversationSourceRelease, size)
			for index := 0; index < size; index++ {
				ref := sdk.ConversationRunReference{ConversationID: fmt.Sprintf("release-conversation-%03d", index), RunID: fmt.Sprintf("release-run-%03d", index), BeforeStep: 2}
				requests[index] = dataaccess.ConversationSourceReleaseQuery{Reference: ref, Reader: reader}
				publisher := producer
				prepared[index] = preparedConversationSourceRelease{
					owner:     conversationOwner(reader),
					releaseID: fmt.Sprintf("release-%03d", index),
					release: persistence.ConversationSourceRelease{
						DelegationID: "delegation", Purpose: "delivery",
						Reference: sdk.ConversationRunReference{ConversationID: ref.ConversationID, RunID: ref.RunID, BeforeStep: 3},
						Producer:  producer, Publisher: &publisher,
					},
				}
			}
			statements, err := conversationSourceReleaseInsertStatements(fixture.store.Renderer(), prepared)
			if err != nil {
				t.Fatal(err)
			}
			for _, statement := range statements {
				if _, err = fixture.postgresql.Database().ExecContext(t.Context(), statement.query, statement.args...); err != nil {
					t.Fatal(err)
				}
			}

			fixture.postgresql.ResetStatementCount()
			results, err := repository.ConversationSourceReleasesBatch(t.Context(), requests)
			if err != nil {
				t.Fatal(err)
			}
			if statements := fixture.postgresql.StatementCount(); len(results) != size || statements != 1 {
				t.Fatalf("release results=%d/%d PostgreSQL statements=%d want=1", len(results), size, statements)
			}
			for index, result := range results {
				if result.Query != requests[index] || result.Err != nil || len(result.Releases) != 1 || result.Releases[0].Reference.ConversationID != requests[index].Reference.ConversationID {
					t.Fatalf("release result %d changed identity: %+v", index, result)
				}
			}
		})
	}
}
