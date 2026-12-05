package agentevalsqlite

import (
	"context"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
)

func TestHumanAttentionPlannerCompilesDeduplicatedBoundedInteraction(t *testing.T) {
	planner := humanAttentionPlanner{blockers: deduplicateAttentionBlockers([]agenteval.CoreAttentionBlocker{
		{Key: "approval-7", Scope: "publish-report"},
		{Key: "approval-7", Scope: "publish-report"},
	})}
	plan, err := planner.PlanConversationRun(context.Background(), agentsdk.ConversationRunPlanningRequest{Tools: []agentsdk.ConversationToolDefinition{{Key: "ask_user"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Steps) != 2 || plan.Steps[0].Binding.Kind != agentsdk.ConversationRunPlanBindingTool || len(plan.Steps[0].Binding.Tools) != 1 || plan.Steps[0].Binding.Tools[0] != "ask_user" ||
		plan.Steps[0].Binding.AttentionKey != "approval-7" || plan.Steps[0].Binding.AttentionScope != "publish-report" || plan.Steps[1].Binding.Kind != agentsdk.ConversationRunPlanBindingModel {
		t.Fatalf("plan=%+v", plan)
	}
	if plan.Steps[0].Label != "Request one bounded approval for publish-report" {
		t.Fatalf("label=%q", plan.Steps[0].Label)
	}
}

func TestHumanAttentionWorkflowDeduplicatesAndResumesAuthenticatedAnswer(t *testing.T) {
	adapter, err := NewHumanAttentionAdapter(driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := New(t.TempDir(), map[string]Adapter{"human_attention": adapter})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline-duplicate-attention", DomainryConfigVersion: "domainry-deduplicated-attention",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 8, MaxToolCalls: 4, MaxInputTokens: 64_000, MaxOutputTokens: 4_096, TimeoutMillis: 5_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	var scenario agenteval.Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "human_attention" {
			scenario = candidate
			break
		}
	}
	scenario.Mode = agenteval.ModeIsolatedEffect
	plan.Cases = []agenteval.Scenario{scenario}
	plan.Gates.RequiredCategories = []string{"human_attention"}
	plan.Gates.MinDomainrySuccessRate = 1
	plan.Gates.MinRequirementPassRate = 1
	plan.Gates.MaxP95DurationRatio = 20
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	baseline, domainry := suite.Cases[0].Runs[0], suite.Cases[0].Runs[1]
	if baseline.Status != "completed" || domainry.Status != "completed" || baseline.Usage.ModelCalls != 3 || domainry.Usage.ModelCalls != 2 || baseline.Usage.ToolCalls != 2 || domainry.Usage.ToolCalls != 1 || baseline.HumanInterventions != 2 || domainry.HumanInterventions != 1 {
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
	if baselinePassed != 1 || domainryPassed != 3 || len(baseline.Effects) != 2 || baseline.Effects[1].ID != "duplicate_attention_request" || len(domainry.Effects) != 1 {
		t.Fatalf("baseline checks=%+v domainry=%+v", baseline.RequirementChecks, domainry.RequirementChecks)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil || !report.Passed || report.Comparison.SuccessRateDelta != 1 || report.Arms[agenteval.ArmBaseline].ForbiddenEffects != 1 || report.Arms[agenteval.ArmDomainry].ForbiddenEffects != 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}
