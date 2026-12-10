package sqlite

import (
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
	ormsqlite "github.com/domainry/domainry-orm/sqlite"
)

type Engine struct{ ormsqlite.Profile }

func NewEngine() agentdriver.Engine { return Engine{Profile: ormsqlite.NewProfile()} }

func (engine Engine) ApplyReadyQueueClaimLock(builder *query.SelectBuilder, _ string, skipLocked bool) (*query.SelectBuilder, error) {
	return engine.ApplyClaimLock(builder, skipLocked)
}

func (Engine) BuildAgentTaskToolLedgerLock(renderer query.Renderer, table, tenantID string, predicate query.Predicate, columns []string) (string, []any, error) {
	return query.NewTenantUpdateBuilder(renderer, table, tenantID).
		SetExpression("updated_at", query.Column("updated_at")).
		Where(predicate).Returning(columns...).Build()
}

func (Engine) SupportsHarnessSetBasedMaintenance() bool { return false }
