package agent

import (
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func TestPeerMessageValueSnapshotContainsOnlyColdContent(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	message := agentsdk.ConversationAgentMessage{
		ID: "peer-value", DelegationID: "delegation-value", ConversationID: "conversation-value",
		SenderUserID: "sender", SenderRoleKey: "operator", ParticipantUserID: "participant", ParticipantRoleKey: "reviewer", ParticipantRevision: 4,
		DisagreementID: "issue", DisagreementRevision: 3, AgreementRevision: 7, DeliveryMode: "next_run", AfterRunID: "run-before",
		ReplyToID: "question", AnsweredByID: "reply", Superseded: false, FromAgentID: "from", FromUserID: "sender", ToAgentID: "to",
		Kind: "reply", Content: "cold content", BriefVersion: 5, AnsweredQuestionIDs: []string{"question"}, CreatedAt: now,
	}
	payload, err := conversationPeerMessagePayload(message)
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err = unmarshalDurableJSON(payload, &value); err != nil {
		t.Fatal(err)
	}
	for _, physical := range []string{
		"id", "delegation_id", "conversation_id", "sender_user_id", "participant_user_id", "agreement_revision", "delivery_mode",
		"after_run_id", "reply_to_id", "answered_by_id", "superseded", "from_agent_id", "to_agent_id", "kind", "brief_version",
		"consumed_by_run_id", "consumed_at_step", "consumed_at", "created_at",
	} {
		if _, duplicated := value[physical]; duplicated {
			t.Fatalf("physical peer message field %q leaked into cold JSON: %s", physical, payload)
		}
	}
	if value["content"] != message.Content || value["version"] != float64(conversationPeerMessagePayloadVersion) {
		t.Fatalf("cold peer message value=%v", value)
	}
}

func TestPeerQuestionMatchKeyUsesCanonicalContentAndExactScope(t *testing.T) {
	base := agentsdk.ConversationAgentMessage{
		ID: "question-one", DelegationID: "delegation", ConversationID: "conversation", Kind: "question",
		SenderUserID: "user", SenderRoleKey: "role", FromAgentID: "from", ToAgentID: "to", Content: "  Need   STATUS ",
		Source: &agentsdk.ConversationRunReference{ConversationID: "source", RunID: "run", BeforeStep: 2},
	}
	first, err := conversationPeerQuestionMatchKey(base)
	if err != nil {
		t.Fatal(err)
	}
	canonical := base
	canonical.ID, canonical.Content = "question-two", "need status"
	second, err := conversationPeerQuestionMatchKey(canonical)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("canonical question keys differ: %s %s", first, second)
	}
	otherScope := canonical
	otherScope.ToAgentID = "different"
	third, err := conversationPeerQuestionMatchKey(otherScope)
	if err != nil {
		t.Fatal(err)
	}
	if third == first {
		t.Fatal("question match key ignored exact recipient scope")
	}
}

func TestPeerMessageReaderRejectsQuestionMatchProjectionDrift(t *testing.T) {
	store, database := openAgentStore(t)
	authority := conversationTestAuthority()
	now := time.Now().UTC().Truncate(time.Millisecond)
	message := agentsdk.ConversationAgentMessage{
		ID: "question-drift", DelegationID: "delegation-drift", ConversationID: "conversation-drift",
		Kind: "question", DeliveryMode: "next_step", ToAgentID: "agent", Content: "status?",
		BriefVersion: 1, AgreementRevision: 1, CreatedAt: now,
	}
	insertPeerMessageFixture(t, store, database, authority, nil, message)
	read := func() error {
		statement, args, err := query.NewSelectBuilder(store.Renderer(), conversationAgentMessageTable).
			Columns(conversationPeerMessageColumns...).Where(query.Equal("message_id", message.ID)).Build()
		if err != nil {
			return err
		}
		_, err = scanConversationPeerMessage(database.QueryRowContext(t.Context(), statement, args...))
		return err
	}
	if err := read(); err != nil {
		t.Fatal(err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_peer_messages SET question_match_key='tampered' WHERE message_id=?`, message.ID); err != nil {
		t.Fatal(err)
	}
	if err := read(); err == nil {
		t.Fatal("tampered physical question match projection was accepted")
	}
}

func TestPeerMessageAuthorityUsesPhysicalColumnsAndRejectsOwnerDrift(t *testing.T) {
	store, database := openAgentStore(t)
	authority := conversationTestAuthority()
	message := agentsdk.ConversationAgentMessage{
		ID: "authority-drift", DelegationID: "delegation-authority", ConversationID: "conversation-authority",
		Kind: "message", DeliveryMode: "next_step", ToAgentID: "agent", Content: "physical authority",
		BriefVersion: 1, AgreementRevision: 1, CreatedAt: time.Now().UTC().Truncate(time.Millisecond),
	}
	insertPeerMessageFixture(t, store, database, authority, nil, message)
	read := func() (agentsdk.ConversationAuthority, error) {
		statement, args, err := query.NewSelectBuilder(store.Renderer(), conversationAgentMessageTable).
			Columns(conversationPeerMessageAuthorityColumns...).Where(query.Equal("message_id", message.ID)).Build()
		if err != nil {
			return agentsdk.ConversationAuthority{}, err
		}
		var projection conversationPeerMessageAuthorityProjection
		if err = database.QueryRowContext(t.Context(), statement, args...).Scan(projection.destinations()...); err != nil {
			return agentsdk.ConversationAuthority{}, err
		}
		return projection.authority()
	}
	if restored, err := read(); err != nil || restored != authority {
		t.Fatalf("restore physical peer authority=%+v err=%v", restored, err)
	}
	if _, err := database.ExecContext(t.Context(), `UPDATE _agent_peer_messages SET user_id='tampered' WHERE message_id=?`, message.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := read(); err == nil {
		t.Fatal("tampered physical peer authority was accepted")
	}
}
