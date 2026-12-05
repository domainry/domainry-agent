package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	ormschema "github.com/domainry/domainry-orm/schema"
)

func conversationArtifactMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	m := modulehost.SchemaMigration{Version: 6, Name: "agent_conversation_artifacts"}
	tables := []*ormschema.TableBuilder{
		ormschema.NewTableWithRequiredColumns(d, "_agent_artifacts", physicalID()).IfNotExists().Columns(
			required("owner_key", ormschema.TextKey(64)), required("artifact_id", ormschema.TextKey(96)), required("version", ormschema.BigInt()),
			required("title", ormschema.LongText()), required("search_title", ormschema.LongText()), required("kind", ormschema.TextKey(32)),
			required("sha256", ormschema.TextKey(64)), required("byte_count", ormschema.BigInt()),
			required("source_conversation_id", ormschema.TextKey(96)), required("source_run_id", ormschema.TextKey(96)),
			required("created_at", ormschema.BigInt()), required("updated_at", ormschema.BigInt()),
		).PrimaryKey("id").Unique("artifact_id"),
		ormschema.NewTableWithRequiredColumns(d, "_agent_artifact_versions", physicalID()).IfNotExists().Columns(required("owner_key", ormschema.TextKey(64)), required("artifact_id", ormschema.TextKey(96)), required("version", ormschema.BigInt()), required("payload_json", ormschema.LongText())).PrimaryKey("id").Unique("owner_key", "artifact_id", "version"),
		ormschema.NewTableWithRequiredColumns(d, "_agent_artifact_mutations", physicalID()).IfNotExists().Columns(required("owner_key", ormschema.TextKey(64)), required("client_key", ormschema.TextKey(64)), required("created_at", ormschema.BigInt()), required("payload_json", ormschema.LongText())).PrimaryKey("id").Unique("owner_key", "client_key"),
	}
	for _, table := range tables {
		statement, _, err := table.Build()
		if err != nil {
			return m, err
		}
		m.Statements = append(m.Statements, statement)
	}
	statement, _, err := ormschema.NewIndex(d, "idx_agent_artifacts_owner_v6", "_agent_artifacts").Columns("owner_key", "created_at", "id").Build()
	if err != nil {
		return m, err
	}
	m.Statements = append(m.Statements, statement)
	return m, nil
}
