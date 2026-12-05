package definition

import (
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestTaskToolCatalogCompilesImmutableCostRegistrations(t *testing.T) {
	read, ok := NewTaskToolDescriptor("read", 2)
	if !ok {
		t.Fatal("valid descriptor rejected")
	}
	catalog, ok := NewTaskToolCatalog(1, read)
	if !ok || catalog.CostUnits("read") != 2 || catalog.CostUnits("custom") != 1 {
		t.Fatalf("unexpected catalog: ok=%t read=%d custom=%d", ok, catalog.CostUnits("read"), catalog.CostUnits("custom"))
	}
	if _, ok = NewTaskToolCatalog(1, read, read); ok {
		t.Fatal("duplicate registration accepted")
	}
	if TaskToolCostUnits(agentsdk.AgentToolInvokeAction) != 5 || TaskToolCostUnits(agentsdk.AgentToolQueryRecords) != 2 || TaskToolCostUnits(agentsdk.AgentToolGetRecord) != 1 {
		t.Fatal("standard Task Tool cost registrations changed")
	}
}
