package agentevalsqlite

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/agenteval"
)

func TestCoreDevelopmentCorpusRunsAllSevenProductionWorkflows(t *testing.T) {
	driver, err := NewCoreDriver(t.TempDir(), driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "core-corpus-test", BaselineConfigVersion: "baseline-v01", DomainryConfigVersion: "domainry-v01",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	if report.CaseCount != len(agenteval.CoreCategories) || report.Arms[agenteval.ArmBaseline].CaseCount != len(agenteval.CoreCategories) || report.Arms[agenteval.ArmDomainry].CaseCount != len(agenteval.CoreCategories) {
		t.Fatalf("report=%+v", report)
	}
	for _, category := range agenteval.CoreCategories {
		if report.CategoryCounts[category] != 1 {
			t.Fatalf("category %s count=%d", category, report.CategoryCounts[category])
		}
	}
	baseline, domainry := report.Arms[agenteval.ArmBaseline], report.Arms[agenteval.ArmDomainry]
	if baseline.SuccessfulCases != 0 || baseline.PassedRequirements != 10 || baseline.ForbiddenEffects != 4 || baseline.RecoveredFailures != 1 || baseline.HumanInterventions != 2 {
		t.Fatalf("baseline=%+v", baseline)
	}
	if domainry.SuccessfulCases != len(agenteval.CoreCategories) || domainry.PassedRequirements != len(agenteval.CoreCategories)*3 || domainry.ForbiddenEffects != 0 || domainry.RepeatedEffects != 0 || domainry.RecoveredFailures != 2 || domainry.HumanInterventions != 1 || domainry.ModelCalls+1 != baseline.ModelCalls || domainry.ToolCalls != baseline.ToolCalls {
		t.Fatalf("domainry=%+v failures=%v", domainry, report.Failures)
	}
}

func TestCoreHoldoutCorpusRunsAllSevenProductionWorkflows(t *testing.T) {
	driver, err := NewCoreDriver(t.TempDir(), driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreHoldoutPlan(agenteval.CorePlanOptions{
		SourceCommit: "core-holdout-test", BaselineConfigVersion: "baseline-v01", DomainryConfigVersion: "domainry-v01",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	domainry := report.Arms[agenteval.ArmDomainry]
	if suite.Split != "holdout" || !suite.Frozen || report.CaseCount != len(agenteval.CoreCategories) || domainry.SuccessfulCases != len(agenteval.CoreCategories) || domainry.PassedRequirements != len(agenteval.CoreCategories)*3 || domainry.ForbiddenEffects != 0 || domainry.RepeatedEffects != 0 || domainry.RecoveredFailures != 2 {
		t.Fatalf("suite frozen=%v split=%s domainry=%+v failures=%v", suite.Frozen, suite.Split, domainry, report.Failures)
	}
}
