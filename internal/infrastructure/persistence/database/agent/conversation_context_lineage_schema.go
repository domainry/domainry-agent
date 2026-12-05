package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	ormschema "github.com/domainry/domainry-orm/schema"
)

const (
	conversationContextFragmentTable = "_agent_context_fragments"
	conversationContextParentTable   = "_agent_context_fragment_parents"
)

// Context lineage is a read model, not another copy of the model request.
// Fields used by revocation, recovery and reverse-dependency queries are
// physical columns. fragment_json is retained only as the immutable value
// snapshot used to reconstruct and verify the Harness value object.
func conversationContextLineageMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	fragments, _, err := ormschema.NewTableWithRequiredColumns(d, conversationContextFragmentTable, physicalID()).IfNotExists().Columns(
		required("owner_key", ormschema.TextKey(64)),
		required("conversation_id", ormschema.TextKey(96)),
		required("run_id", ormschema.TextKey(96)),
		required("step_no", ormschema.BigInt()),
		required("input_revision", ormschema.BigInt()),
		required("fragment_no", ormschema.BigInt()),
		required("message_no", ormschema.BigInt()),
		required("provider_visible", ormschema.Boolean()),
		required("fragment_id", ormschema.TextKey(255)),
		required("fragment_kind", ormschema.TextKey(32)),
		required("trust_class", ormschema.TextKey(32)),
		required("origin_class", ormschema.TextKey(32)),
		required("origin_locator", ormschema.TextKey(512)),
		required("origin_locator_digest", ormschema.TextKey(64)),
		required("source_revision", ormschema.TextKey(128)),
		required("source_digest", ormschema.TextKey(64)),
		required("scope_digest", ormschema.TextKey(64)),
		required("expires_at", ormschema.BigInt()),
		required("payload_digest", ormschema.TextKey(64)),
		required("lineage_digest", ormschema.TextKey(64)),
		required("fragment_digest", ormschema.TextKey(64)),
		required("fragment_json", ormschema.LongText()),
	).PrimaryKey("id").
		Unique("owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no").
		Unique("owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_id").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	parents, _, err := ormschema.NewTableWithRequiredColumns(d, conversationContextParentTable, physicalID()).IfNotExists().Columns(
		required("owner_key", ormschema.TextKey(64)),
		required("conversation_id", ormschema.TextKey(96)),
		required("run_id", ormschema.TextKey(96)),
		required("step_no", ormschema.BigInt()),
		required("input_revision", ormschema.BigInt()),
		required("fragment_no", ormschema.BigInt()),
		required("parent_no", ormschema.BigInt()),
		required("parent_id", ormschema.TextKey(255)),
		required("parent_digest", ormschema.TextKey(64)),
		required("parent_trust", ormschema.TextKey(32)),
	).PrimaryKey("id").Unique("owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no", "parent_no").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	byInput, _, err := ormschema.NewIndex(d, "idx_agent_context_input_v38", conversationContextFragmentTable).
		Columns("owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	bySource, _, err := ormschema.NewIndex(d, "idx_agent_context_source_v38", conversationContextFragmentTable).
		Columns("owner_key", "origin_class", "origin_locator_digest", "source_revision", "source_digest").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	byScope, _, err := ormschema.NewIndex(d, "idx_agent_context_scope_v38", conversationContextFragmentTable).
		Columns("owner_key", "scope_digest", "expires_at").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	byParent, _, err := ormschema.NewIndex(d, "idx_agent_context_parent_v38", conversationContextParentTable).
		Columns("owner_key", "parent_id", "parent_digest").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	return modulehost.SchemaMigration{
		Version: 38,
		Name:    "agent_context_lineage",
		Statements: []string{
			fragments, parents, byInput, bySource, byScope, byParent,
		},
	}, nil
}
