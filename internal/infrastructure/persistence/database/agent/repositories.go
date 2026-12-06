package agent

import (
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type Repositories struct {
	definitions DefinitionStore
	state       AgentStateStore
	runs        *AgentTaskRunStore
	lifecycle   LifecycleStore
}

func NewRepositories(store *Store) *Repositories {
	if store == nil {
		return &Repositories{}
	}
	return &Repositories{definitions: NewDefinitionStore(store), state: NewAgentStateStore(store), runs: NewAgentTaskRunStore(store), lifecycle: NewLifecycleStore(store)}
}

func (r *Repositories) LifecycleBatchRepository() dataaccess.LifecycleBatchRepository {
	if r == nil {
		return nil
	}
	return r.lifecycle
}

func (r *Repositories) DefinitionRepository() agentpersistence.DefinitionRepository {
	if r == nil {
		return nil
	}
	return r.definitions
}

func (r *Repositories) AgentStateRepository() agentpersistence.AgentStateRepository {
	if r == nil {
		return nil
	}
	return r.state
}
func (r *Repositories) AgentTaskRunRepository() agentpersistence.AgentTaskRunRepository {
	if r == nil {
		return nil
	}
	return r.runs
}

// TaskRunStore is exposed only for startup composition of the immutable
// Harness projector registry. Application code continues to consume the
// narrow AgentTaskRunRepository port.
func (r *Repositories) TaskRunStore() *AgentTaskRunStore {
	if r == nil {
		return nil
	}
	return r.runs
}

var _ agentpersistence.Binding = (*Repositories)(nil)
