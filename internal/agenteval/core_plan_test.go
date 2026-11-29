package agenteval

import "testing"

func TestCoreDevelopmentPlanOwnsAllSevenMechanicalScenarioContracts(t *testing.T) {
	model := Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"}
	budget := Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000}
	plan, err := NewCoreDevelopmentPlan(CorePlanOptions{
		SourceCommit: "commit-1", BaselineConfigVersion: "baseline-1", DomainryConfigVersion: "domainry-1", Model: model, Budget: budget,
	})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Frozen || plan.Split != "development" || len(plan.Cases) != len(CoreCategories) || !validSHA256(plan.Provenance.DatasetSHA256) || !validSHA256(plan.Provenance.MethodSHA256) || plan.Provenance.ScorerVersion != CoreScorerVersion {
		t.Fatalf("plan=%+v", plan)
	}
	categories := map[string]bool{}
	for _, scenario := range plan.Cases {
		categories[scenario.Category] = true
		if scenario.Mode != ModeIsolatedEffect || len(scenario.Requirements) < 3 || !jsonValidObject(scenario.Input) || scenario.Model != model || scenario.Budget != budget {
			t.Fatalf("scenario=%+v", scenario)
		}
	}
	for _, category := range CoreCategories {
		if !categories[category] {
			t.Fatalf("missing category %s", category)
		}
	}
	second, err := NewCoreDevelopmentPlan(CorePlanOptions{
		SourceCommit: "commit-1", BaselineConfigVersion: "baseline-1", DomainryConfigVersion: "domainry-1", Model: model, Budget: budget,
	})
	if err != nil || second.Provenance != plan.Provenance {
		t.Fatalf("second provenance=%+v err=%v", second.Provenance, err)
	}
	model.Fingerprint = "frontier-v2"
	third, err := NewCoreDevelopmentPlan(CorePlanOptions{
		SourceCommit: "commit-1", BaselineConfigVersion: "baseline-1", DomainryConfigVersion: "domainry-1", Model: model, Budget: budget,
	})
	if err != nil || third.Provenance.DatasetSHA256 != plan.Provenance.DatasetSHA256 {
		t.Fatalf("model selection changed dataset provenance: provenance=%+v err=%v", third.Provenance, err)
	}
}

func jsonValidObject(raw []byte) bool {
	return len(raw) > 1 && raw[0] == '{' && raw[len(raw)-1] == '}'
}

func TestCoreDevelopmentPlanRejectsAnUntraceableConfiguration(t *testing.T) {
	_, err := NewCoreDevelopmentPlan(CorePlanOptions{})
	if err == nil {
		t.Fatal("expected invalid core plan")
	}
}

func TestCoreHoldoutPlanIsFrozenAndIndependentFromDevelopment(t *testing.T) {
	options := CorePlanOptions{
		SourceCommit: "commit-1", BaselineConfigVersion: "baseline-1", DomainryConfigVersion: "domainry-1",
		Model:  Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: Budget{MaxSteps: 12, MaxToolCalls: 8, MaxInputTokens: 64_000, MaxOutputTokens: 8_000, TimeoutMillis: 60_000},
	}
	development, err := NewCoreDevelopmentPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	holdout, err := NewCoreHoldoutPlan(options)
	if err != nil {
		t.Fatal(err)
	}
	if !holdout.Frozen || holdout.Split != "holdout" || holdout.ID == development.ID || holdout.DatasetVersion != CoreHoldoutDatasetVersion || holdout.Provenance.DatasetSHA256 == development.Provenance.DatasetSHA256 || holdout.Provenance.MethodSHA256 != development.Provenance.MethodSHA256 || len(holdout.Cases) != len(CoreCategories) {
		t.Fatalf("development=%+v holdout=%+v", development, holdout)
	}
	for index, scenario := range holdout.Cases {
		if scenario.Mode != ModeIsolatedEffect || scenario.ID == development.Cases[index].ID || string(scenario.Input) == string(development.Cases[index].Input) {
			t.Fatalf("holdout scenario %d is not independent: %+v", index, scenario)
		}
	}
	if err = ValidatePlan(holdout); err != nil {
		t.Fatal(err)
	}
}
