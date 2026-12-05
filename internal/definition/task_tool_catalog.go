package definition

import (
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// TaskToolDescriptor is immutable registration data compiled before Task or
// Interactive execution starts. Execution code consumes the resulting cost;
// it never branches on a concrete Tool key.
type TaskToolDescriptor struct {
	key       string
	costUnits int
}

func NewTaskToolDescriptor(key string, costUnits int) (TaskToolDescriptor, bool) {
	key = strings.TrimSpace(key)
	if key == "" || costUnits < 1 {
		return TaskToolDescriptor{}, false
	}
	return TaskToolDescriptor{key: key, costUnits: costUnits}, true
}

func (descriptor TaskToolDescriptor) Key() string    { return descriptor.key }
func (descriptor TaskToolDescriptor) CostUnits() int { return descriptor.costUnits }

type TaskToolCatalog struct {
	byKey        map[string]TaskToolDescriptor
	defaultUnits int
}

func NewTaskToolCatalog(defaultUnits int, descriptors ...TaskToolDescriptor) (TaskToolCatalog, bool) {
	if defaultUnits < 1 {
		return TaskToolCatalog{}, false
	}
	byKey := make(map[string]TaskToolDescriptor, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor.key == "" || descriptor.costUnits < 1 {
			return TaskToolCatalog{}, false
		}
		if _, duplicate := byKey[descriptor.key]; duplicate {
			return TaskToolCatalog{}, false
		}
		byKey[descriptor.key] = descriptor
	}
	return TaskToolCatalog{byKey: byKey, defaultUnits: defaultUnits}, true
}

func (catalog TaskToolCatalog) CostUnits(toolKey string) int {
	if descriptor, found := catalog.byKey[strings.TrimSpace(toolKey)]; found {
		return descriptor.costUnits
	}
	return catalog.defaultUnits
}

func mustTaskToolDescriptor(key string, costUnits int) TaskToolDescriptor {
	descriptor, ok := NewTaskToolDescriptor(key, costUnits)
	if !ok {
		panic("invalid standard Task Tool descriptor")
	}
	return descriptor
}

func mustTaskToolCatalog(defaultUnits int, descriptors ...TaskToolDescriptor) TaskToolCatalog {
	catalog, ok := NewTaskToolCatalog(defaultUnits, descriptors...)
	if !ok {
		panic("invalid standard Task Tool catalog")
	}
	return catalog
}

var standardTaskToolCatalog = mustTaskToolCatalog(1,
	mustTaskToolDescriptor(agentsdk.AgentToolInvokeAction, 5),
	mustTaskToolDescriptor(agentsdk.AgentToolQueryRecords, 2),
)

func TaskToolCostUnits(toolKey string) int {
	return standardTaskToolCatalog.CostUnits(toolKey)
}
