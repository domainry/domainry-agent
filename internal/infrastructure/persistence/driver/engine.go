package driver

import (
	ormdriver "github.com/domainry/domainry-orm/driver"
	"github.com/domainry/domainry-orm/query"
)

// Engine is the complete database behavior selected at composition time.
// Database-specific SQL never branches inside repositories: each concrete
// PostgreSQL, MySQL or SQLite engine owns its locking semantics here.
type Engine interface {
	ormdriver.Profile
	ApplyReadyQueueClaimLock(*query.SelectBuilder, string, bool) (*query.SelectBuilder, error)
	BuildAgentTaskToolLedgerLock(query.Renderer, string, string, query.Predicate, []string) (string, []any, error)
	SupportsHarnessSetBasedMaintenance() bool
}
