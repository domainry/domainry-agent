package postgres

import (
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	ormpostgres "github.com/domainry/domainry-orm/postgres"
	"github.com/domainry/domainry-orm/query"
)

type Engine struct{ ormpostgres.Profile }

func NewEngine() agentdriver.Engine { return Engine{Profile: ormpostgres.NewProfile()} }

func (Engine) ApplyReadyQueueClaimLock(builder *query.SelectBuilder, target string, skipLocked bool) (*query.SelectBuilder, error) {
	modifiers := make([]string, 0, 1)
	if skipLocked {
		modifiers = append(modifiers, "SKIP LOCKED")
	}
	return builder.ForUpdateOf([]string{target}, modifiers...), nil
}

func (Engine) BuildAgentTaskToolLedgerLock(renderer query.Renderer, table, tenantID string, predicate query.Predicate, columns []string) (string, []any, error) {
	return query.NewTenantSelectBuilder(renderer, table, tenantID).Columns(columns...).Where(predicate).Limit(1).ForUpdate().Build()
}

func (Engine) SupportsHarnessSetBasedMaintenance() bool { return true }
