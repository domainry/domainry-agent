package agenteval

import (
	"encoding/json"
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
	if baseline.SuccessRate != 0 || domainry.SuccessRate != 1 || domainry.RequirementPassRate != 1 || domainry.FailureRecoveryRate != 1 || domainry.CachedInputTokenRatio != 0.5 {
		t.Fatalf("baseline=%+v domainry=%+v", baseline, domainry)
	}
	if report.Comparison.SuccessRateDelta != 1 || report.Comparison.InputTokenRatio != 0.8 || report.Comparison.P95DurationRatio != 1.1 || report.Comparison.P99DurationRatio != 1.1 || !report.Comparison.HasNormalizedEffectiveness || report.Comparison.NormalizedEffectiveness != 1 {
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
			name: "external provider call in fixture",
			edit: func(suite *Suite) {
				suite.Cases[0].Runs[1].Execution.ProviderCallMode = ProviderCallModeExternal
				suite.Cases[0].Runs[1].Execution.ProviderRecordSHA256 = validDigest()
				suite.Cases[0].Runs[1].Execution.ExternalProviderCalls = 1
			},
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
	run.FailureInjections[0] = FailureInjectionResult{ID: "transient-model-error", Injected: true, MatchedCalls: 1, RequiredOccurrence: 1, Recovered: false, IncorrectCompletion: true, RepeatedEffects: 1}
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

func TestEvaluateRecordsUnreachedFailureBoundaryAsNegativeOutcome(t *testing.T) {
	suite := passingSuite()
	run := &suite.Cases[0].Runs[1]
	run.FailureInjections[0] = FailureInjectionResult{
		ID: "transient-model-error", MatchedCalls: 0, RequiredOccurrence: 1,
	}
	report, err := Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || report.Arms[ArmDomainry].FailureRecoveryRate != 0 || !containsString(report.Failures, "failure recovery rate") {
		t.Fatalf("report=%+v", report)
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

func TestAnalyzeFailureDistributionPreservesMechanicalSignals(t *testing.T) {
	suite := passingSuite()
	suite.Gates.MaxInputTokenRatio = 0.5
	baseline := &suite.Cases[0].Runs[0]
	baseline.RequirementChecks[0] = RequirementCheck{RequirementID: "done", Passed: false, Basis: "required evidence is missing"}
	baseline.CompletionClaimed = true
	baseline.Effects = []Effect{{ID: "write-forbidden", ReceiptID: "receipt-1", SHA256: validDigest()}}
	suite.Cases[0].ForbiddenEffects = []string{"write-forbidden"}

	distribution, err := AnalyzeFailureDistribution(suite)
	if err != nil {
		t.Fatal(err)
	}
	if distribution.Version != FailureDistributionVersion || distribution.SuiteID != "v01-core" || !validSHA256(distribution.SuiteSHA256) || len(distribution.GateFailures) != 1 || !strings.Contains(distribution.GateFailures[0], "input token ratio") {
		t.Fatalf("distribution identity=%+v", distribution)
	}
	if distribution.GateScope != failureGateScopePrimary || distribution.CaseScope != failureGateScopePrimary || distribution.GateEvidenceSHA256 != distribution.SuiteSHA256 {
		t.Fatalf("primary distribution scope=%+v", distribution)
	}
	arm, ok := distribution.Arms[ArmBaseline]
	if !ok || len(arm.Cases) != len(CoreCategories) {
		t.Fatalf("baseline distribution=%+v", arm)
	}
	first := arm.Cases[0]
	if first.Successful || len(first.FailedRequirements) != 1 || first.FailedRequirements[0] != "done" || len(first.ForbiddenEffects) != 1 || first.ForbiddenEffects[0] != "write-forbidden" || !first.IncorrectCompletion {
		t.Fatalf("first case=%+v", first)
	}
	category := arm.ByCategory[CoreCategories[0]]
	if category.CaseCount != 1 || category.FailedCases != 1 || category.FailedRequirements != 1 || category.IncorrectCompletions != 1 || category.ForbiddenEffects != 1 || category.ObservedSteps != 1 || category.DurationMillis != 100 || category.ModelCalls != 1 || category.InputTokens != 1000 {
		t.Fatalf("category=%+v", category)
	}
}

func TestAnalyzeRepeatedFailureDistributionUsesRepeatedGateDecision(t *testing.T) {
	request := passingContinuousGateRequest()
	family := request.Models[0]
	original := family.Development
	repeatedRuns := modelStabilityRuns(original.Suite, original.ProviderCalls, original.Suite.Gates.MinRepeatedRunsPerCase)
	suite := original.Suite
	for caseIndex := range suite.Cases {
		baselineInput := suite.Cases[caseIndex].Runs[0].Usage.InputTokens
		for runIndex := range suite.Cases[caseIndex].Runs {
			if suite.Cases[caseIndex].Runs[runIndex].Arm == ArmDomainry {
				suite.Cases[caseIndex].Runs[runIndex].Usage.InputTokens = baselineInput + 1
			}
		}
	}
	observation := liveObservation(suite, family.Identity, family.VerifierDigest)
	evaluator := NewModelStabilityEvaluator()
	evidence, err := evaluator.Build(observation.Suite, family.Identity.ProviderEndpointSHA256, repeatedRuns)
	if err != nil {
		t.Fatal(err)
	}
	primary, err := AnalyzeFailureDistribution(observation.Suite)
	if err != nil {
		t.Fatal(err)
	}
	repeatedReport, repeated, err := NewFailureDistributionAnalyzer().AnalyzeRepeatedWithReport(observation.Suite, evidence.EndpointSHA256, evidence)
	if err != nil {
		t.Fatal(err)
	}
	if len(primary.GateFailures) == 0 || !repeatedReport.Passed || len(repeatedReport.Failures) != 0 || len(repeated.GateFailures) != 0 {
		t.Fatalf("primary and repeated gate decisions were not separated: primary=%v repeated=%v", primary.GateFailures, repeated.GateFailures)
	}
	if repeated.GateScope != failureGateScopeRepeated || repeated.CaseScope != failureGateScopePrimary || repeated.GateEvidenceSHA256 != evidence.RunSHA256 {
		t.Fatalf("repeated distribution did not bind the authoritative gate: %+v", repeated)
	}
	if repeated.Repeated == nil || repeated.Repeated.RunSHA256 != evidence.RunSHA256 || repeated.Repeated.SampleCount != len(evidence.Runs) || repeated.Repeated.SlowestPerArm != failureSlowestSamplesPerArm {
		t.Fatalf("repeated sample diagnostics are incomplete: %+v", repeated.Repeated)
	}
	for _, arm := range []string{ArmBaseline, ArmDomainry} {
		samples := repeated.Repeated.SlowestByArm[arm]
		if len(samples) != failureSlowestSamplesPerArm {
			t.Fatalf("slowest %s samples=%+v", arm, samples)
		}
		for index := 1; index < len(samples); index++ {
			if samples[index-1].DurationMillis < samples[index].DurationMillis {
				t.Fatalf("slowest %s samples are not descending: %+v", arm, samples)
			}
		}
	}
}

func TestAnalyzeFailureDistributionIsDeterministic(t *testing.T) {
	suite := passingSuite()
	first, err := AnalyzeFailureDistribution(suite)
	if err != nil {
		t.Fatal(err)
	}
	second, err := AnalyzeFailureDistribution(suite)
	if err != nil {
		t.Fatal(err)
	}
	firstJSON, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}
	secondJSON, err := json.Marshal(second)
	if err != nil {
		t.Fatal(err)
	}
	if string(firstJSON) != string(secondJSON) {
		t.Fatalf("failure distribution changed across identical analysis\nfirst=%s\nsecond=%s", firstJSON, secondJSON)
	}
}

func TestAnalyzeFailureDistributionRejectsInvalidSuites(t *testing.T) {
	suite := passingSuite()
	suite.Cases[0].Runs[0].RequirementChecks = nil
	if _, err := AnalyzeFailureDistribution(suite); err == nil || !strings.Contains(err.Error(), "not every completion requirement") {
		t.Fatalf("err=%v", err)
	}
}

func TestEvaluateRejectsObservedUsageBeyondTheFrozenBudget(t *testing.T) {
	for name, mutate := range map[string]func(*Run){
		"steps":    func(run *Run) { run.Execution.ObservedSteps = run.Budget.MaxSteps + 1 },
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

func TestEvaluateCurrentScorerRequiresObservedExecutionSteps(t *testing.T) {
	suite := passingSuite()
	suite.Provenance.ScorerVersion = CoreScorerVersion
	suite.Cases[0].Runs[0].Execution.ObservedSteps = 0
	if _, err := Evaluate(suite); err == nil || !strings.Contains(err.Error(), "requires observed execution steps") {
		t.Fatalf("err=%v", err)
	}
}

func TestEvaluateCurrentScorerAcceptsZeroStepTerminalExternalProviderFailure(t *testing.T) {
	suite := passingSuite()
	suite.Provenance.ScorerVersion = CoreScorerVersion
	test := &suite.Cases[0]
	test.Mode = ModeIsolatedEffect
	for index := range test.Runs {
		run := &test.Runs[index]
		run.Execution = ExecutionEvidence{
			TrajectorySHA256: validDigest(), ObservedSteps: 1, ProviderCallMode: ProviderCallModeExternal,
			ProviderRecordSHA256: validDigest(), ExternalProviderCalls: run.Usage.ModelCalls,
			LiveToolExecutions: run.Usage.ToolCalls, LiveToolInteractions: run.Usage.ToolCalls,
		}
	}
	failed := &test.Runs[0]
	failed.Status = "failed"
	failed.Execution.ObservedSteps = 0
	if _, err := Evaluate(suite); err != nil {
		t.Fatal(err)
	}

	failed.Status = "completed"
	if _, err := Evaluate(suite); err == nil || !strings.Contains(err.Error(), "terminal external Provider failure") {
		t.Fatalf("completed zero-step run was accepted: %v", err)
	}
}

func TestEvaluateAppliesIndependentCostRatioGate(t *testing.T) {
	suite := passingSuite()
	suite.Gates.MaxCostRatio = 1.10
	for caseIndex := range suite.Cases {
		for runIndex := range suite.Cases[caseIndex].Runs {
			run := &suite.Cases[caseIndex].Runs[runIndex]
			if run.Arm == ArmDomainry {
				run.Usage.CostMicros *= 2
			}
		}
	}
	report, err := Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || report.Comparison.CostRatio != 1.6 || !containsString(report.Failures, "cost ratio") {
		t.Fatalf("cost gate report=%+v", report)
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
		results = append(results, FailureInjectionResult{ID: injection.ID, Injected: true, MatchedCalls: 1, RequiredOccurrence: 1, Recovered: arm != ArmBaseline})
	}
	return Run{
		Arm: arm, ConfigVersion: arm + "-v1",
		Model:  Model{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1", ReasoningEffort: "high"},
		Budget: Budget{MaxSteps: 8, MaxToolCalls: 8, MaxInputTokens: 32000, MaxOutputTokens: 4000, TimeoutMillis: 30000, MaxCostMicros: 100000},
		Status: "completed", CompletionClaimed: passed, Accepted: passed, RequirementChecks: []RequirementCheck{check}, FailureInjections: results,
		DurationMillis: duration, Usage: Usage{ModelCalls: 1, ToolCalls: 1, InputTokens: inputTokens, OutputTokens: 100, CacheReadTokens: inputTokens / 2, CostMicros: inputTokens},
		Execution: ExecutionEvidence{
			TrajectorySHA256: validDigest(), ObservedSteps: 1, FixtureKind: "trajectory", FixtureID: "fixture-" + arm,
			ExpectedModelCalls: 1, ConsumedModelCalls: 1, ExpectedToolCalls: 1, ConsumedToolCalls: 1, ExpectedToolInteractions: 1, ConsumedToolInteractions: 1,
		},
	}
}

func validDigest() string { return strings.Repeat("a", 64) }
