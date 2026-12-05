package ports

import (
	"context"

	"github.com/domainry/domainry-agent/internal/harness"
)

// ChildJoinStore closes one parent's child-admission gate and returns its
// bounded aggregate plus every pending terminal delivery. Implementations
// must use set reads; they must not load each child through a singular Store
// method.
type ChildJoinStore interface {
	LoadPendingChildJoin(context.Context) (harness.ChildJoinBatch, bool, error)
}
