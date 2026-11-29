package agent

import (
	"github.com/domainry/domainry-agent-sdk/modulehost"
	ormschema "github.com/domainry/domainry-orm/schema"
)

// agentRunMemoryCandidateMigration adds the governed-memory lookup index. The
// column is part of the source-owned initial table because this product has not
// shipped and host recovery deliberately rejects ALTER TABLE column effects.
func agentRunMemoryCandidateMigration(d modulehost.Dialect) (modulehost.SchemaMigration, error) {
	index, _, err := ormschema.NewIndex(d, "idx_agent_run_memory_candidates_v37", agentRunTable).
		Columns("run_kind", "memory_candidate_state", "runtime_id", "updated_at").Build()
	if err != nil {
		return modulehost.SchemaMigration{}, err
	}
	return modulehost.SchemaMigration{Version: 37, Name: "agent_run_memory_candidates", Statements: []string{index}}, nil
}
