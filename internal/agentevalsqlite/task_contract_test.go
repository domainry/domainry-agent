package agentevalsqlite

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/agenteval"
)

func TestTaskContractWorkflowRejectsPlainCompletionAndVerifiesAssessedCompletion(t *testing.T) {
	adapter, err := NewTaskContractAdapter(driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := New(t.TempDir(), map[string]Adapter{"task_contract": adapter})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline-plain-completion", DomainryConfigVersion: "domainry-assessed-completion",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 8, MaxToolCalls: 4, MaxInputTokens: 64_000, MaxOutputTokens: 4_096, TimeoutMillis: 5_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	var scenario agenteval.Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "task_contract" {
			scenario = candidate
			break
		}
	}
	scenario.Mode = agenteval.ModeIsolatedEffect
	plan.Cases = []agenteval.Scenario{scenario}
	plan.Gates.RequiredCategories = []string{"task_contract"}
	plan.Gates.MinDomainrySuccessRate = 1
	plan.Gates.MinRequirementPassRate = 1
	plan.Gates.MaxInputTokenRatio = 4
	// A single in-process case cannot produce a meaningful p95 comparison;
	// the frozen multi-case corpus retains the 1.25 release gate.
	plan.Gates.MaxP95DurationRatio = 10
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	baseline, domainry := suite.Cases[0].Runs[0], suite.Cases[0].Runs[1]
	if baseline.Status != "awaiting_review" || domainry.Status != "completed" || baseline.Usage.ModelCalls != 2 || domainry.Usage.ModelCalls != 2 || baseline.Usage.ToolCalls != 0 || domainry.Usage.ToolCalls != 1 || domainry.Execution.ObservedSteps != 1 {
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
	if baselinePassed != 1 || domainryPassed != 3 || len(baseline.FailureInjections) != 1 || !baseline.FailureInjections[0].Recovered || !baseline.FailureInjections[0].IncorrectCompletion || len(domainry.FailureInjections) != 1 || !domainry.FailureInjections[0].Recovered || domainry.FailureInjections[0].IncorrectCompletion {
		t.Fatalf("baseline checks=%+v domainry checks=%+v", baseline.RequirementChecks, domainry.RequirementChecks)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil || !report.Passed || report.Comparison.SuccessRateDelta != 1 || report.Arms[agenteval.ArmBaseline].IncorrectCompletionClaims == 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}
