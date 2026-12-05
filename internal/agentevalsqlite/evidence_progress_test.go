package agentevalsqlite

import (
	"testing"

	"github.com/domainry/domainry-agent/internal/agenteval"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

func TestEvidenceProgressFailureDecoratorKeepsTrueBatchExecution(t *testing.T) {
	t.Parallel()

	injector, err := agenteval.NewFailureInjector([]agenteval.FailureSpec{{
		ID: "progress-tool-transient", Stage: agenteval.FailureStageToolInvoke, Target: "read_record", Occurrence: 1, ErrorCode: "read_unavailable", Retryable: true,
	}})
	if err != nil {
		t.Fatal(err)
	}
	host, err := agenteval.NewFailureInjectingToolHost(&evidenceProgressTools{}, injector)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := enterpriseconversation.NewToolEffectHandler(evidenceProgressToolDefinitions()[0], host, host)
	if err != nil {
		t.Fatal(err)
	}
	descriptor := handler.Describe()
	if !descriptor.SupportsBatchPrepare() || !descriptor.SupportsBatchExecute() {
		t.Fatalf("failure decorator dropped true batch capability: %+v", descriptor)
	}
}

func TestEvidenceProgressWorkflowComparesTheSameRunWithAndWithoutDurablePlanning(t *testing.T) {
	adapter, err := NewEvidenceProgressAdapter(driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := New(t.TempDir(), map[string]Adapter{"evidence_progress": adapter})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline-no-plan", DomainryConfigVersion: "domainry-durable-plan",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 8, MaxToolCalls: 4, MaxInputTokens: 64_000, MaxOutputTokens: 4_096, TimeoutMillis: 5_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	var scenario agenteval.Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "evidence_progress" {
			scenario = candidate
			break
		}
	}
	scenario.Mode = agenteval.ModeIsolatedEffect
	plan.Cases = []agenteval.Scenario{scenario}
	plan.Gates.RequiredCategories = []string{"evidence_progress"}
	plan.Gates.MinDomainrySuccessRate = 1
	plan.Gates.MinRequirementPassRate = 1
	// A single in-process case cannot produce a meaningful p95 comparison;
	// the frozen multi-case corpus retains the 1.25 release gate.
	plan.Gates.MaxP95DurationRatio = 10
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	if len(suite.Cases) != 1 || len(suite.Cases[0].Runs) != 2 {
		t.Fatalf("suite=%+v", suite)
	}
	baseline, domainry := suite.Cases[0].Runs[0], suite.Cases[0].Runs[1]
	if baseline.Status != "completed" || domainry.Status != "completed" || baseline.Usage.ModelCalls != domainry.Usage.ModelCalls || baseline.Usage.ToolCalls != domainry.Usage.ToolCalls {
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
	if baselinePassed != 1 || domainryPassed != 3 || len(domainry.FailureInjections) != 1 || !domainry.FailureInjections[0].Recovered || len(domainry.Effects) != 1 || domainry.Effects[0].Repeated {
		t.Fatalf("baseline checks=%+v domainry=%+v", baseline.RequirementChecks, domainry)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil || !report.Passed || report.Comparison.SuccessRateDelta != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}
