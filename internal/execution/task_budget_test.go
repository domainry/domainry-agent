package execution_test

import (
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/definition"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func TestDiagnosticReadPlanFitsCallsButMustAlsoFitCost(t *testing.T) {
	// Three source gets, then policy, links, batched messages and six evidence
	// pages: exactly 12 calls but 21 weighted units. A call-only hint is wrong.
	plan, _ := agentharness.NewToolBudgetUsage(12, int64(3*definition.TaskToolCostUnits(agentsdk.AgentToolGetRecord)+9*definition.TaskToolCostUnits(agentsdk.AgentToolQueryRecords)))
	standard, _ := agentharness.NewToolBudgetPolicy(12, int64(execution.TaskCostBudgetUnits("standard")))
	if _, err := standard.Reserve(agentharness.BudgetUsage{}, plan); !errors.Is(err, agentharness.ErrBudgetExceeded) {
		t.Fatal("underfunded diagnostic plan accepted", err)
	}
	high, _ := agentharness.NewToolBudgetPolicy(12, int64(execution.TaskCostBudgetUnits("high")))
	if _, err := high.Reserve(agentharness.BudgetUsage{}, plan); err != nil {
		t.Fatal(err)
	}
}
