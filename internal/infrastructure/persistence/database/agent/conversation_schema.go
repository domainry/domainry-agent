package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	ormschema "github.com/domainry/domainry-orm/schema"
)

const (
	conversationItemTable                  = "_agent_conversation_items"
	conversationItemMessage                = "message"
	conversationItemSummary                = "summary"
	conversationItemRunEvent               = "run_event"
	conversationItemAgreement              = "task_agreement"
	conversationItemCompletion             = "task_completion"
	conversationItemTaskPlan               = "task_plan"
	conversationItemDelegationAgreement    = "delegation_agreement"
	conversationItemDelegationAssignment   = "delegation_assignment"
	conversationItemDelegationDelivery     = "delegation_delivery"
	conversationItemDelegationDisagreement = "delegation_disagreement"
)

// Conversation roots and mutable runs stay separate. Immutable messages,
// model inputs, summaries, run events, task agreements and task completions
// share one typed item journal.
func conversationMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	scope := func() ormschema.ColumnDefinition { return required("owner_key", ormschema.TextKey(64)) }
	id := func(n string) ormschema.ColumnDefinition { return required(n, ormschema.TextKey(96)) }
	text := func(n string) ormschema.ColumnDefinition { return required(n, ormschema.LongText()) }
	number := func(n string) ormschema.ColumnDefinition { return required(n, ormschema.BigInt()) }
	tables := []*ormschema.TableBuilder{
		ormschema.NewTableWithRequiredColumns(d, "_agent_conversations", physicalID()).IfNotExists().Columns(
			scope(), id("conversation_id"), id("client_id"), text("request_hash"),
			required("binding_kind", ormschema.TextKey(96)), required("binding_key", ormschema.TextKey(96)), required("binding_hash", ormschema.TextKey(96)),
			required("runtime_id", ormschema.TextKey(255)), required("authority_tenant_id", ormschema.TextKey(255)), required("user_id", ormschema.TextKey(255)),
			required("delegation_id", ormschema.TextKey(96)).DefaultValue(""), required("agent_id", ormschema.TextKey(96)).DefaultValue(""),
			required("fork_conversation_id", ormschema.TextKey(96)).DefaultValue(""), required("fork_run_id", ormschema.TextKey(96)).DefaultValue(""),
			number("fork_boundary_event_seq").DefaultValue(0), number("fork_created_at").DefaultValue(0),
			text("title"), text("search_title"), required("title_origin", ormschema.TextKey(32)), required("title_status", ormschema.TextKey(32)),
			required("memory_enabled", ormschema.Boolean()).DefaultValue(false),
			required("memory_preference_mode", ormschema.TextKey(32)).DefaultValue(""), required("memory_retrieval_mode", ormschema.TextKey(32)).DefaultValue(""),
			required("memory_project_only", ormschema.Boolean()).DefaultValue(false), required("memory_project_id", ormschema.TextKey(255)).DefaultValue(""),
			number("created_at"), number("updated_at"), number("archived"), number("revision"),
			number("last_seq").DefaultValue(0), required("active_run_id", ormschema.TextKey(255)).DefaultValue(""), required("summary_id", ormschema.TextKey(96)).DefaultValue(""),
		).PrimaryKey("id").Unique("conversation_id").Unique("owner_key", "client_id").Unique("owner_key", "binding_hash"),
		ormschema.NewTableWithRequiredColumns(d, conversationItemTable, physicalID()).IfNotExists().Columns(
			scope(), id("conversation_id"), required("item_kind", ormschema.TextKey(32)), required("item_key", ormschema.TextKey(191)), required("reference_id", ormschema.TextKey(191)), ormschema.Column("subject_id", ormschema.TextKey(191)), id("run_id"), number("seq"),
			required("message_role", ormschema.TextKey(32)).DefaultValue(""), required("message_has_content", ormschema.Boolean()).DefaultValue(false), required("created_at", ormschema.BigInt()).DefaultValue(0),
			required("compaction_kind", ormschema.TextKey(32)).DefaultValue(""), number("compaction_attempt").DefaultValue(0), number("compaction_step").DefaultValue(0), number("compaction_version").DefaultValue(0),
			number("compaction_from_seq").DefaultValue(0), number("compaction_through_seq").DefaultValue(0), number("compaction_messages").DefaultValue(0), number("compaction_results").DefaultValue(0), number("compaction_intervals").DefaultValue(0),
			number("compaction_before_bytes").DefaultValue(0), number("compaction_after_bytes").DefaultValue(0), required("compaction_rebuild", ormschema.Boolean()).DefaultValue(false),
			ormschema.Column("search_text", ormschema.LongText()), text("payload_json"),
		).PrimaryKey("id").Unique("owner_key", "conversation_id", "item_kind", "item_key").Unique("owner_key", "item_kind", "reference_id"),
		ormschema.NewTableWithRequiredColumns(d, "_agent_user_memories", physicalID()).IfNotExists().Columns(
			scope(), id("memory_id"),
			required("kind", ormschema.TextKey(32)), required("enabled", ormschema.Boolean()), required("status", ormschema.TextKey(32)),
			required("scope_kind", ormschema.TextKey(32)), required("scope_key", ormschema.TextKey(191)).DefaultValue(""),
			required("do_not_mention", ormschema.Boolean()).DefaultValue(false),
			required("importance", ormschema.Double()).DefaultValue(0), required("confidence", ormschema.Double()).DefaultValue(0),
			required("supersedes_id", ormschema.TextKey(96)).DefaultValue(""),
			required("valid_from", ormschema.BigInt()).DefaultValue(0), required("valid_until", ormschema.BigInt()).DefaultValue(0),
			required("last_verified_at", ormschema.BigInt()).DefaultValue(0),
			required("source_kind", ormschema.TextKey(64)).DefaultValue(""), required("source_provider_key", ormschema.TextKey(128)).DefaultValue(""),
			required("source_id", ormschema.TextKey(512)).DefaultValue(""), required("source_revision", ormschema.TextKey(128)).DefaultValue(""),
			required("source_uri", ormschema.TextKey(2048)).DefaultValue(""),
			required("source_conversation_id", ormschema.TextKey(96)).DefaultValue(""), required("source_message_id", ormschema.TextKey(96)).DefaultValue(""),
			required("source_run_id", ormschema.TextKey(96)).DefaultValue(""), required("source_task_id", ormschema.TextKey(96)).DefaultValue(""),
			required("source_artifact_id", ormschema.TextKey(96)).DefaultValue(""), required("source_artifact_version", ormschema.BigInt()).DefaultValue(0),
			required("source_feedback_id", ormschema.TextKey(96)).DefaultValue(""),
			required("source_captured_at", ormschema.BigInt()).DefaultValue(0),
			number("revision"), number("created_at"), number("updated_at"), text("payload_json"),
		).PrimaryKey("id").Unique("owner_key", "memory_id"),
	}
	m := modulehost.SchemaMigration{Version: 2, Name: "agent_conversations"}
	for _, table := range tables {
		sql, _, err := table.Build()
		if err != nil {
			return m, err
		}
		m.Statements = append(m.Statements, sql)
	}
	// Ready Queue selection has equality on run_kind/runtime_id and a mixed
	// priority DESC + fairness ASC order. Putting status before that order made
	// PostgreSQL bitmap-scan every queued/running row and sort wide heap tuples;
	// the previous all-ASC index could not satisfy the mixed direction either.
	// Keep eligibility columns as trailing filters so an ordered scan can stop
	// at the first eligible row. This is final-schema DDL: the project has not
	// shipped, so there is no compatibility migration or duplicate index.
	var err error
	sql := conversationReadyQueueIndexSQL(d)
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_run_conversation_scope_v2", agentRunTable).Columns("run_kind", "owner_key", "conversation_id", "run_id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_conversation_item_subject_v2", conversationItemTable).Columns("owner_key", "item_kind", "subject_id", "seq").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_conversation_item_sequence_v2", conversationItemTable).Columns("owner_key", "conversation_id", "item_kind", "seq", "item_key").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_conversation_item_run_v2", conversationItemTable).Columns("owner_key", "conversation_id", "item_kind", "run_id", "seq").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_conversation_message_history_v2", conversationItemTable).Columns("owner_key", "item_kind", "message_role", "message_has_content", "created_at", "id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_conversation_compaction_sli_v2", conversationItemTable).Columns("item_kind", "created_at", "compaction_kind").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_conversation_list_v2", "_agent_conversations").Columns("owner_key", "archived", "updated_at", "id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_conversation_binding_v2", "_agent_conversations").Columns("owner_key", "binding_kind", "binding_key", "archived").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_memory_recall_v2", "_agent_user_memories").Columns("owner_key", "status", "enabled", "scope_kind", "scope_key", "valid_until", "updated_at", "memory_id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_memory_supersession_v2", "_agent_user_memories").Columns("owner_key", "supersedes_id", "status", "memory_id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_memory_source_run_v2", "_agent_user_memories").Columns("owner_key", "source_conversation_id", "source_run_id", "status", "memory_id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	sql, _, err = ormschema.NewIndex(d, "idx_agent_memory_source_locator_v2", "_agent_user_memories").Columns("owner_key", "source_provider_key", "source_id", "source_revision", "memory_id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, sql)
	return m, nil
}

func conversationReadyQueueIndexSQL(d modulehost.Dialect) string {
	return "CREATE INDEX " + d.Identifier("idx_agent_run_conversation_claim_v2") + " ON " + d.Table(agentRunTable) + " (" +
		d.Identifier("run_kind") + ", " + d.Identifier("runtime_id") + ", " + d.Identifier("priority") + " DESC, " +
		d.Identifier("tenant_turn_seq") + " ASC, " + d.Identifier("user_turn_seq") + " ASC, " + d.Identifier("ready_at") + " ASC, " +
		d.Identifier("created_at") + " ASC, " + d.Identifier("run_id") + " ASC, " + d.Identifier("status") + ", " + d.Identifier("lease_expires_at") + ")"
}
