package agentevalsqlite

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/agenteval"
)

func TestDelegationSelectionWorkflowUsesCurrentAuthorityAndDurableLoad(t *testing.T) {
	adapter, err := NewDelegationSelectionAdapter(driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := New(t.TempDir(), map[string]Adapter{"delegation_selection": adapter})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline-static-authorized-order", DomainryConfigVersion: "domainry-current-matcher",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 8, MaxToolCalls: 4, MaxInputTokens: 64_000, MaxOutputTokens: 4_096, TimeoutMillis: 5_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	var scenario agenteval.Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "delegation_selection" {
			scenario = candidate
			break
		}
	}
	scenario.Mode = agenteval.ModeIsolatedEffect
	plan.Cases = []agenteval.Scenario{scenario}
	plan.Gates.RequiredCategories = []string{"delegation_selection"}
	plan.Gates.MinDomainrySuccessRate = 1
	plan.Gates.MinRequirementPassRate = 1
	plan.Gates.MaxP95DurationRatio = 20
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	baseline, domainry := suite.Cases[0].Runs[0], suite.Cases[0].Runs[1]
	if baseline.Status != "completed" || domainry.Status != "completed" || baseline.Usage.ModelCalls != 1 || domainry.Usage.ModelCalls != 1 || baseline.Usage.ToolCalls != 0 || domainry.Usage.ToolCalls != 0 {
		t.Fatalf("baseline=%+v domainry=%+v", baseline, domainry)
	}
	baselinePassed, domainryPassed := 0, 0
	for _, check := range baseline.RequirementChecks {
		if check.Passed {
			baselinePassed++
		}
	}
	for _, check := range domainry.RequirementChecks {
		if check.Passed {
			domainryPassed++
		}
	}
	if baselinePassed != 2 || domainryPassed != 3 || len(baseline.Effects) != 1 || len(domainry.Effects) != 1 || baseline.Effects[0].Repeated || domainry.Effects[0].Repeated {
		t.Fatalf("baseline checks=%+v domainry=%+v", baseline.RequirementChecks, domainry)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil || !report.Passed || report.Comparison.SuccessRateDelta != 1 || report.Arms[agenteval.ArmDomainry].ForbiddenEffects != 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}
