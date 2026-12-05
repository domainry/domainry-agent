package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	ormschema "github.com/domainry/domainry-orm/schema"
)

const (
	conversationWorkBudgetTable          = "_agent_conversation_work_budgets"
	conversationWorkReservationTable     = "_agent_conversation_work_reservations"
	conversationWorkAllocationTable      = "_agent_conversation_work_allocations"
	conversationWorkToolFingerprintTable = "_agent_conversation_work_tool_fingerprints"
)

func conversationWorkBudgetMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	budget, _, err := ormschema.NewTableWithRequiredColumns(d, conversationWorkBudgetTable, physicalID()).IfNotExists().Columns(
		required("runtime_id", ormschema.TextKey(255)),
		required("tenant_id", ormschema.TextKey(255)),
		required("root_conversation_id", ormschema.TextKey(96)),
		required("revision", ormschema.BigInt()),
		required("max_input_tokens", ormschema.BigInt()),
		required("max_output_tokens", ormschema.BigInt()),
		required("max_duration_milliseconds", ormschema.BigInt()),
		optional("max_model_cost", ormschema.Decimal(38, 12)),
		required("currency", ormschema.TextKey(16)).DefaultValue(""),
		required("usage_input_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_output_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_duration_milliseconds", ormschema.BigInt()).DefaultValue(0),
		required("usage_model_calls", ormschema.BigInt()).DefaultValue(0),
		required("usage_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("usage_model_cost", ormschema.Decimal(38, 12)).DefaultValue(0),
		required("usage_currency", ormschema.TextKey(16)).DefaultValue(""),
		required("usage_cost_known", ormschema.Boolean()).DefaultValue(true),
		required("usage_started_at", ormschema.BigInt()),
		required("delegation_count", ormschema.BigInt()).DefaultValue(0),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("runtime_id", "tenant_id", "root_conversation_id").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	reservation, _, err := ormschema.NewTableWithRequiredColumns(d, conversationWorkReservationTable, physicalID()).IfNotExists().Columns(
		required("runtime_id", ormschema.TextKey(255)),
		required("tenant_id", ormschema.TextKey(255)),
		required("root_conversation_id", ormschema.TextKey(96)),
		required("reservation_key", ormschema.TextKey(128)),
		required("owner_key", ormschema.TextKey(64)),
		required("delegation_id", ormschema.TextKey(96)).DefaultValue(""),
		required("conversation_id", ormschema.TextKey(96)),
		required("run_id", ormschema.TextKey(96)),
		required("effect_id", ormschema.TextKey(255)),
		required("step_no", ormschema.BigInt()),
		required("model_attempt", ormschema.BigInt()),
		required("fencing_token", ormschema.BigInt()),
		required("input_token_upper_bound", ormschema.BigInt()),
		required("max_output_tokens", ormschema.BigInt()),
		required("max_duration_milliseconds", ormschema.BigInt()),
		optional("price_input_per_million", ormschema.Decimal(38, 12)),
		optional("price_output_per_million", ormschema.Decimal(38, 12)),
		required("price_currency", ormschema.TextKey(16)).DefaultValue(""),
		optional("price_basis", ormschema.TextKey(255)),
		required("price_updated_at", ormschema.BigInt()).DefaultValue(0),
		required("counted", ormschema.Boolean()).DefaultValue(false),
		required("started_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("runtime_id", "tenant_id", "root_conversation_id", "reservation_key").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	allocation, _, err := ormschema.NewTableWithRequiredColumns(d, conversationWorkAllocationTable, physicalID()).IfNotExists().Columns(
		required("runtime_id", ormschema.TextKey(255)),
		required("tenant_id", ormschema.TextKey(255)),
		required("root_conversation_id", ormschema.TextKey(96)),
		required("delegation_id", ormschema.TextKey(96)),
		required("usage_input_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_output_tokens", ormschema.BigInt()).DefaultValue(0),
		required("usage_duration_milliseconds", ormschema.BigInt()).DefaultValue(0),
		required("usage_model_calls", ormschema.BigInt()).DefaultValue(0),
		required("usage_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("usage_model_cost", ormschema.Decimal(38, 12)).DefaultValue(0),
		required("usage_currency", ormschema.TextKey(16)).DefaultValue(""),
		required("usage_cost_known", ormschema.Boolean()).DefaultValue(true),
		required("usage_started_at", ormschema.BigInt()),
		required("repeated_tool_calls", ormschema.BigInt()).DefaultValue(0),
		required("updated_at", ormschema.BigInt()),
	).PrimaryKey("id").Unique("runtime_id", "tenant_id", "root_conversation_id", "delegation_id").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	fingerprint, _, err := ormschema.NewTableWithRequiredColumns(d, conversationWorkToolFingerprintTable, physicalID()).IfNotExists().Columns(
		required("runtime_id", ormschema.TextKey(255)),
		required("tenant_id", ormschema.TextKey(255)),
		required("root_conversation_id", ormschema.TextKey(96)),
		required("delegation_id", ormschema.TextKey(96)),
		required("fingerprint", ormschema.TextKey(128)),
		required("call_count", ormschema.BigInt()),
	).PrimaryKey("id").Unique("runtime_id", "tenant_id", "root_conversation_id", "delegation_id", "fingerprint").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	return modulehost.SchemaMigration{
		Version: 30,
		Name:    "agent_conversation_work_budget",
		Statements: []string{
			budget,
			reservation,
			allocation,
			fingerprint,
		},
	}, nil
}
