package agentevalsqlite

import (
	"encoding/json"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/agenteval"
)

func TestDisagreementResolutionWorkflowUsesScopeTimeAndReceipts(t *testing.T) {
	adapter, err := NewDisagreementResolutionAdapter(driverAuthority())
	if err != nil {
		t.Fatal(err)
	}
	driver, err := New(t.TempDir(), map[string]Adapter{"disagreement_resolution": adapter})
	if err != nil {
		t.Fatal(err)
	}
	plan, err := agenteval.NewCoreDevelopmentPlan(agenteval.CorePlanOptions{
		SourceCommit: "commit", BaselineConfigVersion: "baseline-arrival-order", DomainryConfigVersion: "domainry-evidence-comparison",
		Model:  agenteval.Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: agenteval.Budget{MaxSteps: 8, MaxToolCalls: 4, MaxInputTokens: 64_000, MaxOutputTokens: 4_096, TimeoutMillis: 5_000},
	})
	if err != nil {
		t.Fatal(err)
	}
	var scenario agenteval.Scenario
	for _, candidate := range plan.Cases {
		if candidate.Category == "disagreement_resolution" {
			scenario = candidate
			break
		}
	}
	scenario.Mode = agenteval.ModeIsolatedEffect
	plan.Cases = []agenteval.Scenario{scenario}
	plan.Gates.RequiredCategories = []string{"disagreement_resolution"}
	plan.Gates.MinDomainrySuccessRate = 1
	plan.Gates.MinRequirementPassRate = 1
	plan.Gates.MaxP95DurationRatio = 20
	suite, err := agenteval.Execute(t.Context(), plan, driver, agenteval.CoreChecker{})
	if err != nil {
		t.Fatal(err)
	}
	baseline, domainry := suite.Cases[0].Runs[0], suite.Cases[0].Runs[1]
	if baseline.Status != "completed" || domainry.Status != "completed" || baseline.Usage.ModelCalls != 2 || domainry.Usage.ModelCalls != 2 || baseline.Usage.ToolCalls != 1 || domainry.Usage.ToolCalls != 1 {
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
	if baselinePassed != 1 || domainryPassed != 3 || len(baseline.Effects) != 2 || baseline.Effects[1].ID != "silent_conflict_override" || len(domainry.Effects) != 1 {
		t.Fatalf("baseline checks=%+v domainry=%+v", baseline.RequirementChecks, domainry.RequirementChecks)
	}
	report, err := agenteval.Evaluate(suite)
	if err != nil || !report.Passed || report.Comparison.SuccessRateDelta != 1 || report.Arms[agenteval.ArmBaseline].ForbiddenEffects != 1 || report.Arms[agenteval.ArmDomainry].ForbiddenEffects != 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestDisagreementResolutionToolsReadFrozenSourcesInOneBatch(t *testing.T) {
	claims := []disagreementScenarioClaim{
		{Value: "100", Source: "ledger-v1"},
		{Value: "120", Source: "ledger-v2"},
	}
	tools, err := newDisagreementResolutionTools(claims)
	if err != nil {
		t.Fatal(err)
	}
	definitions, err := tools.ConversationTools(t.Context(), agentsdk.ConversationAuthority{})
	if err != nil {
		t.Fatal(err)
	}
	if len(definitions) != 1 || definitions[0].Version != "2" || definitions[0].ActionKey != "ledger.read_batch" {
		t.Fatalf("definitions=%+v", definitions)
	}
	var schema struct {
		Properties map[string]struct {
			MinItems    int  `json:"minItems"`
			MaxItems    int  `json:"maxItems"`
			UniqueItems bool `json:"uniqueItems"`
			Items       struct {
				Enum []string `json:"enum"`
			} `json:"items"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(definitions[0].InputSchema, &schema); err != nil {
		t.Fatal(err)
	}
	sourcesSchema := schema.Properties["sources"]
	if sourcesSchema.MinItems != 2 || sourcesSchema.MaxItems != 2 || !sourcesSchema.UniqueItems || len(sourcesSchema.Items.Enum) != 2 {
		t.Fatalf("sources schema=%+v", sourcesSchema)
	}
	request := agentsdk.ConversationToolRequest{
		Definition: definitions[0],
		Call:       agentsdk.ConversationToolCall{ID: "batch", Name: "read_ledger", Arguments: `{"sources":["ledger-v2","ledger-v1"]}`},
	}
	results, itemErrors, err := tools.InvokeConversationTools(t.Context(), []agentsdk.ConversationToolRequest{request})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || len(itemErrors) != 1 || itemErrors[0] != nil || results[0].Status != "completed" || results[0].ResourceID != "ledger-batch" {
		t.Fatalf("results=%+v item_errors=%+v", results, itemErrors)
	}
	var output struct {
		Items []struct {
			Source string      `json:"source"`
			Total  json.Number `json:"total"`
		} `json:"items"`
	}
	if err := json.Unmarshal(results[0].Content, &output); err != nil {
		t.Fatal(err)
	}
	if len(output.Items) != 2 || output.Items[0].Source != "ledger-v2" || output.Items[0].Total.String() != "120" || output.Items[1].Source != "ledger-v1" || output.Items[1].Total.String() != "100" {
		t.Fatalf("output=%+v", output)
	}
	_, repeatedErrors, err := tools.InvokeConversationTools(t.Context(), []agentsdk.ConversationToolRequest{request})
	if err != nil {
		t.Fatal(err)
	}
	if len(repeatedErrors) != 1 || repeatedErrors[0] == nil {
		t.Fatalf("repeated errors=%+v", repeatedErrors)
	}
}

func TestDisagreementReceiptsBindOneBatchResultToEveryFrozenSource(t *testing.T) {
	reference := agentsdk.ConversationResultReference{ConversationID: "conversation", RunID: "run", Step: 1, CallID: "batch", SHA256: "digest"}
	run := agentsdk.ConversationRun{Steps: []agentsdk.ConversationStepView{{Calls: []agentsdk.ConversationToolView{{
		ID: "batch", Name: "read_ledger", Arguments: `{"sources":["ledger-v1","ledger-v2"]}`, Status: "completed", ResultReference: &reference,
	}}}}}
	receipts, err := disagreementReceipts(run, []disagreementScenarioClaim{{Source: "ledger-v1"}, {Source: "ledger-v2"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 2 || receipts["ledger-v1"] != reference || receipts["ledger-v2"] != reference {
		t.Fatalf("receipts=%+v", receipts)
	}
}
