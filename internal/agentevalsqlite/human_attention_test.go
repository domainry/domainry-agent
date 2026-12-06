package agentevalsqlite

import (
	"context"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
)

type terminalHumanAttentionProviderError struct{}

func (terminalHumanAttentionProviderError) Error() string { return "provider failed before attention" }

func (terminalHumanAttentionProviderError) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return agentsdk.ConversationModelFailureDetails{ErrorCode: "provider_failed", Usage: map[string]any{"input_tokens": 1}}
}

type terminalHumanAttentionExternalModel struct {
	*humanAttentionModel
}

func (*terminalHumanAttentionExternalModel) ConversationModelFactoryVersion() string {
	return "human-attention-terminal-test.v1"
}

func (*terminalHumanAttentionExternalModel) ConversationModelExternalEndpointSHA256() string {
	return "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
}

func (*terminalHumanAttentionExternalModel) ConversationModelChatMaxOutputTokensField() string {
	return ""
}

func (*terminalHumanAttentionExternalModel) StreamConversationStep(context.Context, agentsdk.ConversationStepRequest, func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	return agentsdk.ConversationStepResult{}, terminalHumanAttentionProviderError{}
}

func (model *terminalHumanAttentionExternalModel) StreamConversation(ctx context.Context, request agentsdk.ConversationModelRequest, emit func(string) error) (agentsdk.ConversationModelResult, error) {
	result, err := model.GenerateConversation(ctx, request)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	if err = emit(result.Content); err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	return result, nil
}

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

func TestHumanAttentionTerminalProviderFailureRemainsScorable(t *testing.T) {
	authority := driverAuthority()
	adapter, err := NewHumanAttentionAdapter(authority)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline-terminal", DomainryConfigVersion: "domainry-terminal",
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
	plan.Cases = []agenteval.Scenario{scenario}
	plan.Gates.RequiredCategories = []string{"human_attention"}
	models, err := NewExternalEvaluationModelSource(ExternalModelFactoryFunc(func(_ context.Context, request agenteval.RunRequest) (agentsdk.ConversationModel, error) {
		input, decodeErr := decodeHumanAttentionInput(request.Case.Input)
		if decodeErr != nil {
			return nil, decodeErr
		}
		base, modelErr := newHumanAttentionModel(request.Case.Model, request.Case.Budget, input, request.Arm.Arm == agenteval.ArmDomainry)
		if modelErr != nil {
			return nil, modelErr
		}
		return &terminalHumanAttentionExternalModel{humanAttentionModel: base}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	driver, err := NewWithModelSource(t.TempDir(), map[string]Adapter{"human_attention": adapter}, models)
	if err != nil {
		t.Fatal(err)
	}
	suite, calls, err := agenteval.ExecuteWithProviderEvidence(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	if len(suite.Cases) != 1 || len(suite.Cases[0].Runs) != 2 || len(calls) != 2 {
		t.Fatalf("suite/calls are incomplete: cases=%d runs=%d calls=%d", len(suite.Cases), len(suite.Cases[0].Runs), len(calls))
	}
	for index, run := range suite.Cases[0].Runs {
		if run.Status != "failed" || run.CompletionClaimed || run.Execution.ProviderCallMode != agenteval.ProviderCallModeExternal || run.Execution.ExternalProviderCalls != 1 || run.Usage.ModelCalls != 1 || len(run.RequirementChecks) != 3 {
			t.Fatalf("terminal run %d was not retained as quality evidence: %+v", index, run)
		}
		if len(calls[index].Calls) != 1 || calls[index].Calls[0].Succeeded || calls[index].Calls[0].ErrorCode != "provider_failed" {
			t.Fatalf("terminal Provider call %d is invalid: %+v", index, calls[index])
		}
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || report.Arms[agenteval.ArmBaseline].SuccessfulCases != 0 || report.Arms[agenteval.ArmDomainry].SuccessfulCases != 0 {
		t.Fatalf("terminal quality failure was not scored: %+v", report)
	}
}
