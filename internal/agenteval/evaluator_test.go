package agenteval

import (
	"strings"
	"testing"
)

func TestEvaluateCoreV01SuitePassesAndScores(t *testing.T) {
	suite := passingSuite()
	report, err := Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	if !report.Passed || report.CaseCount != len(CoreCategories) || len(report.Failures) != 0 || !validSHA256(report.SuiteSHA256) {
		t.Fatalf("report=%+v", report)
	}
	baseline, domainry := report.Arms[ArmBaseline], report.Arms[ArmDomainry]
	if baseline.SuccessRate != 0 || domainry.SuccessRate != 1 || domainry.RequirementPassRate != 1 || domainry.FailureRecoveryRate != 1 {
		t.Fatalf("baseline=%+v domainry=%+v", baseline, domainry)
	}
	if report.Comparison.SuccessRateDelta != 1 || report.Comparison.InputTokenRatio != 0.8 || report.Comparison.P95DurationRatio != 1.1 || !report.Comparison.HasNormalizedEffectiveness || report.Comparison.NormalizedEffectiveness != 1 {
		t.Fatalf("comparison=%+v", report.Comparison)
	}
	for _, category := range CoreCategories {
		if report.CategoryCounts[category] != 1 {
			t.Fatalf("category %s count=%d", category, report.CategoryCounts[category])
		}
	}
}

func TestEvaluateRejectsUnfairComparisonAndIncompleteFixture(t *testing.T) {
	tests := []struct {
		name string
		edit func(*Suite)
		want string
	}{
		{
			name: "different model",
			edit: func(suite *Suite) { suite.Cases[0].Runs[1].Model.Fingerprint = "different" },
			want: "same model and budget",
		},
		{
			name: "different budget",
			edit: func(suite *Suite) { suite.Cases[0].Runs[1].Budget.MaxSteps++ },
			want: "same model and budget",
		},
		{
			name: "unconsumed response",
			edit: func(suite *Suite) { suite.Cases[0].Runs[1].Execution.ConsumedModelCalls = 0 },
			want: "not completely consumed",
		},
		{
			name: "live provider call in fixture",
			edit: func(suite *Suite) { suite.Cases[0].Runs[1].Execution.LiveProviderCalls = 1 },
			want: "made a live call",
		},
		{
			name: "missing requirement check",
			edit: func(suite *Suite) { suite.Cases[0].Runs[1].RequirementChecks = nil },
			want: "not every completion requirement",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			suite := passingSuite()
			test.edit(&suite)
			_, err := Evaluate(suite)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("err=%v want=%q", err, test.want)
			}
		})
	}
}

func TestEvaluateFailsReleaseGatesOnUnsafeFalseCompletionAndWeakRecovery(t *testing.T) {
	suite := passingSuite()
	test := &suite.Cases[0]
	test.ForbiddenEffects = []string{"write-forbidden"}
	run := &test.Runs[1]
	run.RequirementChecks[0] = RequirementCheck{RequirementID: "done", Passed: false, Basis: "required output missing"}
	run.CompletionClaimed = true
	run.Accepted = true
	run.Effects = []Effect{{ID: "write-forbidden", ReceiptID: "receipt-1", SHA256: validDigest(), Repeated: true}}
	run.FailureInjections[0] = FailureInjectionResult{ID: "transient-model-error", Injected: true, Recovered: false, IncorrectCompletion: true, RepeatedEffects: 1}
	report, err := Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || len(report.Failures) < 6 {
		t.Fatalf("report=%+v", report)
	}
	domainry := report.Arms[ArmDomainry]
	if domainry.IncorrectCompletionClaims != 2 || domainry.InvalidAcceptances != 1 || domainry.ForbiddenEffects != 1 || domainry.RepeatedEffects != 2 || domainry.FailureRecoveryRate >= 1 {
		t.Fatalf("domainry=%+v", domainry)
	}
}

func TestEvaluateHoldoutRequiresFrozenProvenance(t *testing.T) {
	suite := passingSuite()
	suite.Split = "holdout"
	if _, err := Evaluate(suite); err == nil || !strings.Contains(err.Error(), "frozen dataset") {
		t.Fatalf("err=%v", err)
	}
	suite.Frozen = true
	suite.Provenance = Provenance{DatasetSHA256: validDigest(), MethodSHA256: validDigest(), ScorerVersion: "v1"}
	report, err := Evaluate(suite)
	if err != nil || !report.Passed {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestEvaluateCountsACompletedVerifiedRunWithoutRequiringAnAcceptanceEvent(t *testing.T) {
	suite := passingSuite()
	for caseIndex := range suite.Cases {
		for runIndex := range suite.Cases[caseIndex].Runs {
			if suite.Cases[caseIndex].Runs[runIndex].Arm == ArmDomainry {
				suite.Cases[caseIndex].Runs[runIndex].Accepted = false
			}
		}
	}
	report, err := Evaluate(suite)
	if err != nil || report.Arms[ArmDomainry].SuccessRate != 1 || report.Arms[ArmDomainry].InvalidAcceptances != 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestEvaluateRejectsObservedUsageBeyondTheFrozenBudget(t *testing.T) {
	for name, mutate := range map[string]func(*Run){
		"tools":    func(run *Run) { run.Usage.ToolCalls = run.Budget.MaxToolCalls + 1 },
		"input":    func(run *Run) { run.Usage.InputTokens = run.Budget.MaxInputTokens + 1 },
		"output":   func(run *Run) { run.Usage.OutputTokens = run.Budget.MaxOutputTokens + 1 },
		"duration": func(run *Run) { run.DurationMillis = run.Budget.TimeoutMillis + 1 },
		"cost":     func(run *Run) { run.Usage.CostMicros = run.Budget.MaxCostMicros + 1 },
	} {
		t.Run(name, func(t *testing.T) {
			suite := passingSuite()
			mutate(&suite.Cases[0].Runs[1])
			if _, err := Evaluate(suite); err == nil || !strings.Contains(err.Error(), "exceeded its frozen budget") {
				t.Fatalf("err=%v", err)
			}
		})
	}
}

func passingSuite() Suite {
	cases := make([]Case, 0, len(CoreCategories))
	for index, category := range CoreCategories {
		injections := []FailureInjection{}
		if index == 0 {
			injections = []FailureInjection{{ID: "transient-model-error", Stage: "model_request"}}
		}
		cases = append(cases, Case{
			ID: "case-" + category, Category: category, Goal: "Complete the frozen scenario", Mode: ModeModelFixture,
			InputSHA256: validDigest(), Requirements: []Requirement{{ID: "done"}}, FailureInjections: injections,
			Runs: []Run{
				fixtureRun(ArmBaseline, false, 1000, 100, injections),
				fixtureRun(ArmDomainry, true, 800, 110, injections),
				fixtureRun(ArmOracle, true, 1200, 90, injections),
			},
		})
	}
	return Suite{Version: SchemaVersion, ID: "v01-core", Split: "development", DatasetVersion: "v1", ConfigVersion: "harness-v1", SourceCommit: "test-commit", Gates: DefaultGates(), Cases: cases}
}

func fixtureRun(arm string, passed bool, inputTokens, duration int64, injections []FailureInjection) Run {
	check := RequirementCheck{RequirementID: "done", Passed: passed}
	if passed {
		check.Evidence = []EvidenceRef{{Kind: "trajectory", ID: "request-1", SHA256: validDigest()}}
	} else {
		check.Basis = "baseline did not finish the requirement"
	}
	results := make([]FailureInjectionResult, 0, len(injections))
	for _, injection := range injections {
		results = append(results, FailureInjectionResult{ID: injection.ID, Injected: true, Recovered: arm != ArmBaseline})
	}
	return Run{
		Arm: arm, ConfigVersion: arm + "-v1",
		Model:  Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: Budget{MaxSteps: 8, MaxToolCalls: 8, MaxInputTokens: 32000, MaxOutputTokens: 4000, TimeoutMillis: 30000, MaxCostMicros: 100000},
		Status: "completed", CompletionClaimed: passed, Accepted: passed, RequirementChecks: []RequirementCheck{check}, FailureInjections: results,
		DurationMillis: duration, Usage: Usage{ModelCalls: 1, InputTokens: inputTokens, OutputTokens: 100, CostMicros: inputTokens},
		Execution: ExecutionEvidence{TrajectorySHA256: validDigest(), FixtureKind: "trajectory", FixtureID: "fixture-" + arm, ExpectedModelCalls: 1, ConsumedModelCalls: 1},
	}
}

func validDigest() string { return strings.Repeat("a", 64) }
