package mysql

import (
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	ormmysql "github.com/domainry/domainry-orm/mysql"
	"github.com/domainry/domainry-orm/query"
)

type Engine struct{ ormmysql.Profile }

func NewEngine() agentdriver.Engine { return Engine{Profile: ormmysql.NewProfile()} }

func (engine Engine) ApplyReadyQueueClaimLock(builder *query.SelectBuilder, _ string, skipLocked bool) (*query.SelectBuilder, error) {
	return engine.ApplyClaimLock(builder, skipLocked)
}

func (Engine) BuildAgentTaskToolLedgerLock(renderer query.Renderer, table, tenantID string, predicate query.Predicate, columns []string) (string, []any, error) {
	return query.NewTenantSelectBuilder(renderer, table, tenantID).Columns(columns...).Where(predicate).Limit(1).ForUpdate().Build()
}

func (Engine) SupportsHarnessSetBasedMaintenance() bool { return false }
