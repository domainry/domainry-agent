package dataaccess

import (
	"context"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
)

const LifecycleBatchLimit = 256

type LifecycleDeleteCandidate struct {
	ResourceType   string `json:"resource_type"`
	ResourceID     string `json:"resource_id"`
	OwnerKey       string `json:"owner_key,omitempty"`
	Revision       int64  `json:"revision,omitempty"`
	StateKind      string `json:"state_kind,omitempty"`
	StateKey       string `json:"state_key,omitempty"`
	StateUpdatedAt int64  `json:"state_updated_at,omitempty"`
}

// LifecycleBatchRepository keeps lifecycle cleanup collection-oriented at the
// application boundary. It intentionally exposes no singular delete method.
type LifecycleBatchRepository interface {
	ListLifecycleCandidates(context.Context, string, agentpersistence.LifecycleQuery) ([]agentpersistence.LifecycleCandidate, error)
	DeleteLifecycleCandidates(context.Context, string, []LifecycleDeleteCandidate) (int, error)
}
