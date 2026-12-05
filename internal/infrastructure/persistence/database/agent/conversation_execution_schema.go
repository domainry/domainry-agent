package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	ormschema "github.com/domainry/domainry-orm/schema"
)

func conversationExecutionMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	m := modulehost.SchemaMigration{Version: 3, Name: "agent_conversation_execution"}
	scope := func() []ormschema.ColumnDefinition {
		return []ormschema.ColumnDefinition{
			required("owner_key", ormschema.TextKey(64)),
			required("conversation_id", ormschema.TextKey(96)),
			required("run_id", ormschema.TextKey(96)),
			required("step_no", ormschema.BigInt()),
		}
	}
	tables := []*ormschema.TableBuilder{
		// Query/recovery metadata is physical. payload_json retains only the
		// model result body required for exact replay.
		ormschema.NewTableWithRequiredColumns(d, conversationRunStepTable, physicalID()).IfNotExists().Columns(append(scope(),
			required("input_hash", ormschema.TextKey(64)),
			required("tools_hash", ormschema.TextKey(64)),
			required("result_present", ormschema.BigInt()).DefaultValue(0),
			required("finish_reason", ormschema.TextKey(64)).DefaultValue(""),
			required("tool_call_count", ormschema.BigInt()).DefaultValue(0),
			required("interactive_terminal", ormschema.BigInt()).DefaultValue(0),
			required("max_output_bytes", ormschema.BigInt()),
			required("max_argument_bytes", ormschema.BigInt()),
			required("max_tool_calls", ormschema.BigInt()),
			required("max_parallel_tools", ormschema.BigInt()),
			required("created_at", ormschema.BigInt()),
			required("updated_at", ormschema.BigInt()),
			required("payload_json", ormschema.LongText()),
		)...).PrimaryKey("id").Unique("owner_key", "conversation_id", "run_id", "step_no"),
		// Immutable exact request (without the separately referenced tools and sources).
		ormschema.NewTableWithRequiredColumns(d, conversationStepInputTable, physicalID()).IfNotExists().Columns(append(scope(),
			required("input_revision", ormschema.BigInt()).DefaultValue(1),
			required("input_status", ormschema.TextKey(32)).DefaultValue("frozen"),
			required("lineage_digest", ormschema.TextKey(64)).DefaultValue(""),
			required("authorization_epoch", ormschema.TextKey(128)).DefaultValue(""),
			required("invalidated_code", ormschema.TextKey(128)).DefaultValue(""),
			required("invalidated_at", ormschema.BigInt()).DefaultValue(0),
			optional("memory_snapshot_id", ormschema.TextKey(255)),
			optional("memory_content_hash", ormschema.TextKey(128)),
			required("memory_present", ormschema.Boolean()).DefaultValue(false),
			required("memory_frozen_at", ormschema.BigInt()).DefaultValue(0),
			required("memory_candidate_count", ormschema.BigInt()).DefaultValue(0),
			required("memory_selected_count", ormschema.BigInt()).DefaultValue(0),
			required("memory_selected_bytes", ormschema.BigInt()).DefaultValue(0),
			required("memory_degraded", ormschema.Boolean()).DefaultValue(false),
			required("tools_hash", ormschema.TextKey(64)), required("payload_json", ormschema.LongText()), required("source_context_json", ormschema.LongText()),
		)...).PrimaryKey("id").Unique("owner_key", "conversation_id", "run_id", "step_no"),
		// Conversation scope also makes erasure and catalog privacy explicit.
		ormschema.NewTableWithRequiredColumns(d, conversationToolCatalogTable, physicalID()).IfNotExists().Columns(
			required("owner_key", ormschema.TextKey(64)), required("conversation_id", ormschema.TextKey(96)),
			required("catalog_hash", ormschema.TextKey(64)), required("payload_json", ormschema.LongText()),
		).PrimaryKey("id").Unique("owner_key", "conversation_id", "catalog_hash"),
		ormschema.NewTableWithRequiredColumns(d, conversationToolCallTable, physicalID()).IfNotExists().Columns(append(scope(),
			required("call_key", ormschema.TextKey(64)),
			required("call_id", ormschema.TextKey(256)),
			required("parent_call_id", ormschema.TextKey(256)).DefaultValue(""),
			required("dispatch_index", ormschema.BigInt()).DefaultValue(0),
			required("tool_key", ormschema.TextKey(256)),
			required("tool_version", ormschema.TextKey(128)),
			required("action_key", ormschema.TextKey(256)),
			required("effect_kind", ormschema.TextKey(32)),
			required("idempotency_key", ormschema.TextKey(255)),
			required("state", ormschema.TextKey(32)),
			required("authorization_status", ormschema.TextKey(32)).DefaultValue(""),
			required("authorization_revision", ormschema.TextKey(128)).DefaultValue(""),
			required("result_status", ormschema.TextKey(32)).DefaultValue(""),
			required("error_code", ormschema.TextKey(128)).DefaultValue(""),
			required("lease_owner", ormschema.TextKey(255)).DefaultValue(""),
			required("fencing_token", ormschema.BigInt()).DefaultValue(0),
			required("created_at", ormschema.BigInt()),
			required("updated_at", ormschema.BigInt()),
			required("payload_json", ormschema.LongText()),
		)...).PrimaryKey("id").Unique("owner_key", "conversation_id", "run_id", "step_no", "call_key"),
		// One row per source edge; the ordinal preserves the exact frozen order.
		ormschema.NewTableWithRequiredColumns(d, conversationStepSourceTable, physicalID()).IfNotExists().Columns(append(scope(),
			required("source_no", ormschema.BigInt()), required("source_conversation_id", ormschema.TextKey(96)),
			required("source_run_id", ormschema.TextKey(96)), required("before_step", ormschema.BigInt()),
		)...).PrimaryKey("id").Unique("owner_key", "conversation_id", "run_id", "step_no", "source_no"),
	}
	for _, table := range tables {
		statement, _, err := table.Build()
		if err != nil {
			return m, err
		}
		m.Statements = append(m.Statements, statement)
	}
	statement, _, err := ormschema.NewIndex(d, "idx_agent_step_input_memory_sli_v3", conversationStepInputTable).Columns("memory_present", "memory_frozen_at").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, statement)
	return m, nil
}
