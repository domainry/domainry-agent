package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	ormschema "github.com/domainry/domainry-orm/schema"
)

const (
	conversationPeerLinkTable           = "_agent_peer_links"
	conversationPeerLinkKindInstance    = "peer_instance"
	conversationPeerLinkKindDelegation  = "delegation"
	conversationPeerLinkKindParticipant = "participant"
	conversationPeerLinkKindUseGrant    = "use_grant"
)
const conversationAgentMessageTable = "_agent_peer_messages"

func conversationCollaborationMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	m := modulehost.SchemaMigration{Version: 20, Name: "agent_peer_collaboration"}
	tables := []*ormschema.TableBuilder{
		// Current peer state shares one typed aggregate. scope_key preserves the
		// old family-specific uniqueness without making unrelated empty headers
		// collide: agent/delegation ID for grants and participants, conversation
		// ID for delegations, and agent ID for peer instances.
		ormschema.NewTableWithRequiredColumns(d, conversationPeerLinkTable, physicalID()).IfNotExists().Columns(
			required("link_kind", ormschema.TextKey(32)),
			required("owner_key", ormschema.TextKey(64)),
			required("link_id", ormschema.TextKey(96)),
			required("peer_key", ormschema.TextKey(64)).DefaultValue(""),
			required("scope_key", ormschema.TextKey(191)),
			required("owner_user_id", ormschema.TextKey(255)).DefaultValue(""),
			required("conversation_id", ormschema.TextKey(96)).DefaultValue(""),
			required("source_conversation_id", ormschema.TextKey(96)).DefaultValue(""),
			required("root_conversation_id", ormschema.TextKey(96)).DefaultValue(""),
			required("status", ormschema.TextKey(32)).DefaultValue(""),
			required("revision", ormschema.BigInt()).DefaultValue(0),
			required("created_at", ormschema.BigInt()).DefaultValue(0),
			required("updated_at", ormschema.BigInt()).DefaultValue(0),
			required("agent_enabled", ormschema.Boolean()).DefaultValue(false),
			required("agent_max_concurrent", ormschema.BigInt()).DefaultValue(0),
			required("agent_model_key", ormschema.TextKey(255)).DefaultValue(""),
			required("agent_reasoning_effort", ormschema.TextKey(64)).DefaultValue(""),
			required("agent_delegation_execution", ormschema.TextKey(32)).DefaultValue(""),
			required("agent_delegation_role_key", ormschema.TextKey(255)).DefaultValue(""),
			required("agent_definition_key", ormschema.TextKey(255)).DefaultValue(""),
			required("agent_definition_version", ormschema.TextKey(128)).DefaultValue(""),
			required("agent_definition_digest", ormschema.TextKey(128)).DefaultValue(""),
			required("agent_external", ormschema.Boolean()).DefaultValue(false),
			required("grantee_user_id", ormschema.TextKey(255)).DefaultValue(""),
			required("payload_json", ormschema.LongText()).DefaultValue("{}"),
		).PrimaryKey("id").Unique("link_kind", "owner_key", "link_id", "peer_key").Unique("link_kind", "owner_key", "scope_key", "peer_key"),
		ormschema.NewTableWithRequiredColumns(d, conversationAgentMessageTable, physicalID()).IfNotExists().Columns(
			required("runtime_id", ormschema.TextKey(255)), required("authority_tenant_id", ormschema.TextKey(255)),
			required("user_id", ormschema.TextKey(255)), required("role_key", ormschema.TextKey(255)).DefaultValue(""),
			required("agent_json", ormschema.LongText()),
			required("owner_key", ormschema.TextKey(64)), required("message_id", ormschema.TextKey(96)),
			required("delegation_id", ormschema.TextKey(96)), required("conversation_id", ormschema.TextKey(96)),
			required("sender_user_id", ormschema.TextKey(255)).DefaultValue(""),
			required("sender_role_key", ormschema.TextKey(96)).DefaultValue(""),
			required("participant_user_id", ormschema.TextKey(255)).DefaultValue(""),
			required("participant_role_key", ormschema.TextKey(96)).DefaultValue(""),
			required("participant_revision", ormschema.BigInt()).DefaultValue(0),
			required("disagreement_id", ormschema.TextKey(96)).DefaultValue(""),
			required("disagreement_revision", ormschema.BigInt()).DefaultValue(0),
			required("agreement_revision", ormschema.BigInt()).DefaultValue(0),
			required("delivery_mode", ormschema.TextKey(32)).DefaultValue("next_step"),
			required("after_run_id", ormschema.TextKey(96)).DefaultValue(""),
			required("reply_to_id", ormschema.TextKey(96)).DefaultValue(""),
			required("answered_by_id", ormschema.TextKey(96)).DefaultValue(""),
			required("superseded", ormschema.Boolean()).DefaultValue(false),
			required("from_agent_id", ormschema.TextKey(96)).DefaultValue(""),
			required("from_user_id", ormschema.TextKey(255)).DefaultValue(""),
			required("to_agent_id", ormschema.TextKey(96)).DefaultValue(""),
			required("kind", ormschema.TextKey(32)).DefaultValue("message"),
			required("brief_version", ormschema.BigInt()).DefaultValue(0),
			required("question_match_key", ormschema.TextKey(64)).DefaultValue(""),
			required("delivery_status", ormschema.TextKey(32)).DefaultValue("pending"),
			required("terminal_code", ormschema.TextKey(64)).DefaultValue(""),
			required("consumed_run_id", ormschema.TextKey(96)).DefaultValue(""),
			required("consumed_at_step", ormschema.BigInt()).DefaultValue(0),
			required("consumed_at", ormschema.BigInt()).DefaultValue(0),
			required("payload_version", ormschema.BigInt()).DefaultValue(1),
			required("payload_json", ormschema.LongText()), required("created_at", ormschema.BigInt()),
		).PrimaryKey("id").Unique("owner_key", "message_id"),
	}
	for _, table := range tables {
		statement, _, err := table.Build()
		if err != nil {
			return m, err
		}
		m.Statements = append(m.Statements, statement)
	}
	for _, index := range []*ormschema.IndexBuilder{
		ormschema.NewIndex(d, "idx_agent_peer_link_delegation_source_v20", conversationPeerLinkTable).Columns("link_kind", "owner_key", "source_conversation_id", "created_at", "link_id"),
		ormschema.NewIndex(d, "idx_agent_peer_link_delegation_root_v20", conversationPeerLinkTable).Columns("link_kind", "root_conversation_id", "link_id"),
		ormschema.NewIndex(d, "idx_agent_peer_link_participant_v20", conversationPeerLinkTable).Columns("link_kind", "peer_key", "created_at", "link_id"),
		ormschema.NewIndex(d, "idx_agent_peer_link_use_grant_v20", conversationPeerLinkTable).Columns("link_kind", "peer_key", "link_id"),
		ormschema.NewIndex(d, "idx_agent_peer_inbox_v20", conversationAgentMessageTable).Columns("owner_key", "conversation_id", "delivery_status", "created_at", "id"),
		ormschema.NewIndex(d, "idx_agent_peer_inbox_claim_v20", conversationAgentMessageTable).Columns("runtime_id", "delivery_status", "created_at", "id"),
		ormschema.NewIndex(d, "idx_agent_peer_question_match_v20", conversationAgentMessageTable).Columns("owner_key", "delegation_id", "question_match_key", "kind", "superseded", "answered_by_id", "delivery_status"),
		ormschema.NewIndex(d, "idx_agent_peer_disagreement_v20", conversationAgentMessageTable).Columns("owner_key", "delegation_id", "disagreement_id", "delivery_status"),
		ormschema.NewIndex(d, "idx_agent_peer_consumed_v20", conversationAgentMessageTable).Columns("owner_key", "conversation_id", "consumed_run_id", "created_at", "id"),
	} {
		statement, _, err := index.Build()
		if err != nil {
			return m, err
		}
		m.Statements = append(m.Statements, statement)
	}
	return m, nil
}
