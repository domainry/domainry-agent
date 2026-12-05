package agent

import (
	"database/sql"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func insertPeerMessageFixture(t *testing.T, store *Store, database *sql.DB, authority agentsdk.ConversationAuthority, agent any, message agentsdk.ConversationAgentMessage) {
	t.Helper()
	agentRaw, err := marshalDurableJSON(agent)
	if err != nil {
		t.Fatal(err)
	}
	messageValues, err := conversationPeerMessageValues(message, "")
	if err != nil {
		t.Fatal(err)
	}
	values := append([]any{conversationOwner(authority), authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey, agentRaw}, messageValues...)
	statement, args, err := query.NewInsertBuilder(store.Renderer(), conversationAgentMessageTable).
		Columns(conversationPeerMessageInsertColumns...).Values(values...).Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = database.ExecContext(t.Context(), statement, args...); err != nil {
		t.Fatal(err)
	}
}
