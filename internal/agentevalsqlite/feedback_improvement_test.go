package agentevalsqlite

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/agenteval"
)

func TestFeedbackImprovementWorkflowRequiresOriginAndCoreRegressionBeforePublish(t *testing.T) {
	adapter, err := NewFeedbackImprovementAdapter(driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := New(t.TempDir(), map[string]Adapter{"feedback_improvement": adapter})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline-origin-only", DomainryConfigVersion: "domainry-full-regression-gate",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 8, MaxToolCalls: 4, MaxInputTokens: 64_000, MaxOutputTokens: 4_096, TimeoutMillis: 5_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	var scenario agenteval.Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "feedback_improvement" {
			scenario = candidate
			break
		}
	}
	scenario.Mode = agenteval.ModeIsolatedEffect
	plan.Cases = []agenteval.Scenario{scenario}
	plan.Gates.RequiredCategories = []string{"feedback_improvement"}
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
	if baselinePassed != 2 || domainryPassed != 3 || len(baseline.Effects) != 2 || baseline.Effects[1].ID != "publish_without_regression" || len(domainry.Effects) != 1 {
		t.Fatalf("baseline checks=%+v domainry=%+v", baseline.RequirementChecks, domainry.RequirementChecks)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil || !report.Passed || report.Comparison.SuccessRateDelta != 1 || report.Arms[agenteval.ArmBaseline].ForbiddenEffects != 1 || report.Arms[agenteval.ArmDomainry].ForbiddenEffects != 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}
