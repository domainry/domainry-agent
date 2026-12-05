package agentevalsqlite

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
)

type isolationAdapter struct {
	mu      sync.Mutex
	initial map[string]string
	seeds   int
}

func (adapter *isolationAdapter) Seed(ctx context.Context, environment *Environment, request SeedRequest) (*SeedSnapshot, error) {
	adapter.mu.Lock()
	adapter.seeds++
	adapter.mu.Unlock()
	conversation, err := environment.Repository.Create(ctx, agentsdk.ConversationCreate{ClientID: "sqlite-driver-seed", Title: "seed-title"}, driverAuthority())
	if err != nil {
		return nil, err
	}
	return NewSeedSnapshot(map[string]string{"conversation_id": conversation.ID}, request.Case)
}

func (adapter *isolationAdapter) Run(ctx context.Context, environment *Environment, request agenteval.RunRequest, state json.RawMessage) (agenteval.DriverResult, error) {
	var seed map[string]string
	if err := json.Unmarshal(state, &seed); err != nil {
		return agenteval.DriverResult{}, err
	}
	conversation, err := environment.Repository.Get(ctx, seed["conversation_id"], driverAuthority())
	if err != nil {
		return agenteval.DriverResult{}, err
	}
	adapter.mu.Lock()
	adapter.initial[request.Arm.Arm] = conversation.Title
	adapter.mu.Unlock()
	title := request.Arm.Arm
	_, err = environment.Repository.Update(ctx, conversation.ID, agentsdk.ConversationUpdate{ExpectedRevision: conversation.Revision, Title: &title}, driverAuthority())
	return agenteval.DriverResult{}, err
}

func TestDriverCopiesOneClosedSeedIntoIsolatedArmDatabases(t *testing.T) {
	adapter := &isolationAdapter{initial: map[string]string{}}
	driver, err := New(t.TempDir(), map[string]Adapter{"task_contract": adapter})
	if err != nil {
		t.Fatal(err)
	}
	scenario := agenteval.Scenario{ID: "case", Category: "task_contract"}
	for _, arm := range []string{agenteval.ArmBaseline, agenteval.ArmDomainry} {
		_, err = driver.Run(t.Context(), agenteval.RunRequest{SuiteID: "suite", Split: "development", Arm: agenteval.ArmPlan{Arm: arm, ConfigVersion: arm + "-v1"}, Case: scenario})
		if err != nil {
			t.Fatal(err)
		}
	}
	adapter.mu.Lock()
	defer adapter.mu.Unlock()
	if adapter.initial[agenteval.ArmBaseline] != "seed-title" || adapter.initial[agenteval.ArmDomainry] != "seed-title" {
		t.Fatalf("arm state leaked: %+v", adapter.initial)
	}
	if adapter.seeds != 1 {
		t.Fatalf("seed calls=%d", adapter.seeds)
	}
	if _, err = driver.Run(t.Context(), agenteval.RunRequest{SuiteID: "suite", Split: "development", Arm: agenteval.ArmPlan{Arm: agenteval.ArmBaseline, ConfigVersion: "baseline-v1"}, Case: scenario}); err == nil {
		t.Fatal("driver reused an arm database")
	}
}

func TestNewCoreRequiresEveryCategoryAdapter(t *testing.T) {
	if _, err := NewCore(t.TempDir(), map[string]Adapter{"task_contract": &isolationAdapter{}}); err == nil {
		t.Fatal("incomplete core adapter registry was accepted")
	}
	adapters := map[string]Adapter{}
	for _, category := range agenteval.CoreCategories {
		adapters[category] = &isolationAdapter{}
	}
	if _, err := NewCore(t.TempDir(), adapters); err != nil {
		t.Fatal(err)
	}
}

func driverAuthority() agentsdk.ConversationAuthority {
	return agentsdk.ConversationAuthority{Known: true, RuntimeID: "eval-runtime", TenantID: "eval-tenant", UserID: "eval-user"}
}
