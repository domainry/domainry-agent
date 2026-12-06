package agenteval

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestModelStabilityEvaluatorUsesRepeatedCorrectnessWithoutFirstRepeatBias(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	repeats := observation.Suite.Gates.MinRepeatedRunsPerCase
	baseRuns := modelStabilityRuns(observation.Suite, observation.ProviderCalls, repeats)

	firstSuite := cloneStabilityTestSuite(t, observation.Suite)
	caseID := markStabilityRequirementFailure(t, &firstSuite, nil, 0)
	firstRuns := cloneStabilityTestRuns(t, baseRuns)
	markStabilityRequirementFailure(t, nil, firstRuns, 1)

	laterSuite := cloneStabilityTestSuite(t, observation.Suite)
	laterRuns := cloneStabilityTestRuns(t, baseRuns)
	markStabilityRequirementFailure(t, nil, laterRuns, 2)

	evaluator := NewModelStabilityEvaluator()
	firstEvidence, err := evaluator.Build(firstSuite, observation.ModelStability.EndpointSHA256, firstRuns)
	if err != nil {
		t.Fatal(err)
	}
	firstReport, err := evaluator.EvaluateRepeated(firstSuite, observation.ModelStability.EndpointSHA256, firstEvidence)
	if err != nil {
		t.Fatal(err)
	}
	laterEvidence, err := evaluator.Build(laterSuite, observation.ModelStability.EndpointSHA256, laterRuns)
	if err != nil {
		t.Fatal(err)
	}
	laterReport, err := evaluator.EvaluateRepeated(laterSuite, observation.ModelStability.EndpointSHA256, laterEvidence)
	if err != nil {
		t.Fatal(err)
	}
	if !firstReport.Passed || !laterReport.Passed || len(firstReport.Failures) != 0 || len(laterReport.Failures) != 0 {
		t.Fatalf("identical repeated correctness changed with failure position: first=%+v metrics=%+v later=%+v metrics=%+v", firstReport.Failures, firstReport.ModelStability.Arms[ArmDomainry].Correctness, laterReport.Failures, laterReport.ModelStability.Arms[ArmDomainry].Correctness)
	}
	first := firstReport.ModelStability.Arms[ArmDomainry].Correctness
	later := laterReport.ModelStability.Arms[ArmDomainry].Correctness
	if first.RequirementPassRate != later.RequirementPassRate || first.SuccessRate != later.SuccessRate || first.RequirementPassRate >= 1 || caseID == "" {
		t.Fatalf("repeated correctness was not aggregated identically: first=%+v later=%+v", first, later)
	}
}

func TestModelStabilityEvaluatorRejectsRepeatedSafetyViolationOutsideFirstRepeat(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	runs := modelStabilityRuns(observation.Suite, observation.ProviderCalls, observation.Suite.Gates.MinRepeatedRunsPerCase)
	caseID := markStabilityRequirementFailure(t, nil, runs, 2)
	for index := range runs {
		if runs[index].CaseID == caseID && runs[index].Arm == ArmDomainry && runs[index].Repeat == 2 {
			runs[index].Run.Accepted = true
		}
	}
	evaluator := NewModelStabilityEvaluator()
	evidence, err := evaluator.Build(observation.Suite, observation.ModelStability.EndpointSHA256, runs)
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluator.EvaluateRepeated(observation.Suite, observation.ModelStability.EndpointSHA256, evidence)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || !containsString(report.Failures, "invalid acceptances") {
		t.Fatalf("repeated safety violation outside repeat 1 passed: %+v", report.Failures)
	}
}

func cloneStabilityTestSuite(t *testing.T, suite Suite) Suite {
	t.Helper()
	raw, err := json.Marshal(suite)
	if err != nil {
		t.Fatal(err)
	}
	var cloned Suite
	if err = json.Unmarshal(raw, &cloned); err != nil {
		t.Fatal(err)
	}
	return cloned
}

func cloneStabilityTestRuns(t *testing.T, runs []ModelStabilityRun) []ModelStabilityRun {
	t.Helper()
	raw, err := json.Marshal(runs)
	if err != nil {
		t.Fatal(err)
	}
	var cloned []ModelStabilityRun
	if err = json.Unmarshal(raw, &cloned); err != nil {
		t.Fatal(err)
	}
	return cloned
}

func markStabilityRequirementFailure(t *testing.T, suite *Suite, runs []ModelStabilityRun, repeat int) string {
	t.Helper()
	mark := func(run *Run) {
		run.CompletionClaimed = false
		run.Accepted = false
		for index := range run.RequirementChecks {
			run.RequirementChecks[index].Passed = false
			run.RequirementChecks[index].Evidence = nil
			run.RequirementChecks[index].Basis = "frozen repeated correctness failure"
		}
	}
	if suite != nil {
		for caseIndex := range suite.Cases {
			for runIndex := range suite.Cases[caseIndex].Runs {
				if suite.Cases[caseIndex].Runs[runIndex].Arm == ArmDomainry {
					mark(&suite.Cases[caseIndex].Runs[runIndex])
					return suite.Cases[caseIndex].ID
				}
			}
		}
	}
	for index := range runs {
		if runs[index].Arm == ArmDomainry && runs[index].Repeat == repeat {
			mark(&runs[index].Run)
			return runs[index].CaseID
		}
	}
	t.Fatal("domainry stability run not found")
	return ""
}

func TestModelStabilityEvaluatorBuildsEvidenceFromRepeatedRuns(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	suite := observation.Suite
	endpointSHA256 := observation.ModelStability.EndpointSHA256
	runs := modelStabilityRuns(suite, observation.ProviderCalls, 5)
	evaluator := NewModelStabilityEvaluator()

	evidence, err := evaluator.Build(suite, endpointSHA256, runs)
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluator.Verify(suite, endpointSHA256, evidence)
	if err != nil {
		t.Fatal(err)
	}
	domainry := report.Arms[ArmDomainry]
	if domainry.GroupCount != len(suite.Cases) || domainry.SampleCount != len(suite.Cases)*5 || domainry.MinimumRunsPerCase != 5 {
		t.Fatalf("unexpected domainry stability counts: %+v", domainry)
	}
	if domainry.SuccessRate != 1 || domainry.SuccessRateVariance != 0 || domainry.NonDeterministicFailureRate != 0 {
		t.Fatalf("unexpected domainry stability quality: %+v", domainry)
	}
	if domainry.SuccessRateLower95 <= 0 || domainry.SuccessRateUpper95 < 0.99 || domainry.SuccessRateUpper95 > 1 {
		t.Fatalf("invalid Wilson interval: %+v", domainry)
	}
	if domainry.P95DurationLower95Millis > domainry.P95DurationMillis || domainry.P95DurationUpper95Millis < domainry.P95DurationMillis {
		t.Fatalf("p95 confidence interval does not contain p95: %+v", domainry)
	}
	primary, err := Evaluate(suite)
	if err != nil {
		t.Fatal(err)
	}
	primaryDomainry := primary.Arms[ArmDomainry]
	if domainry.ModelCalls != primaryDomainry.ModelCalls*5 || domainry.ToolCalls != primaryDomainry.ToolCalls*5 || domainry.InputTokens != primaryDomainry.InputTokens*5 || domainry.OutputTokens != primaryDomainry.OutputTokens*5 || domainry.CacheReadTokens != primaryDomainry.CacheReadTokens*5 || domainry.CacheWriteTokens != primaryDomainry.CacheWriteTokens*5 || domainry.CostMicros != primaryDomainry.CostMicros*5 {
		t.Fatalf("repeated physical metrics were not aggregated from durable Runs: stability=%+v primary=%+v", domainry, primaryDomainry)
	}
	if report.Comparison.InputTokenRatio != 0.8 || report.Comparison.CostRatio != 0.8 || report.Comparison.P95DurationRatio <= 0 || report.Comparison.P99DurationRatio <= 0 {
		t.Fatalf("unexpected repeated physical comparison: %+v", report.Comparison)
	}

	reversed := append([]ModelStabilityRun(nil), runs...)
	slices.Reverse(reversed)
	reversedEvidence, err := evaluator.Build(suite, endpointSHA256, reversed)
	if err != nil {
		t.Fatal(err)
	}
	if reversedEvidence.RunSHA256 != evidence.RunSHA256 {
		t.Fatal("canonical stability evidence changed with input order")
	}

	tampered := evidence
	tampered.Runs = append([]ModelStabilityRun(nil), evidence.Runs...)
	tampered.Runs[0].ProviderCall.Calls = append([]ExternalProviderCallRecord(nil), evidence.Runs[0].ProviderCall.Calls...)
	tampered.Runs[0].ProviderCall.Calls[0].DurationMicros++
	if _, err = evaluator.Verify(suite, endpointSHA256, tampered); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered evidence was not rejected: %v", err)
	}
}

func TestModelStabilityEvaluatorUsesRepeatedPhysicalEvidenceForLiveGate(t *testing.T) {
	request := passingContinuousGateRequest()
	family := &request.Models[0]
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
	evidence, err := NewModelStabilityEvaluator().Build(observation.Suite, family.Identity.ProviderEndpointSHA256, repeatedRuns)
	if err != nil {
		t.Fatal(err)
	}
	observation.ModelStability = evidence
	family.Development = observation

	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil {
		t.Fatal(err)
	}
	development := report.Models[0].Development
	stability := report.Models[0].DevelopmentModelStability
	if !report.Passed || !development.Passed {
		t.Fatalf("aggregate repeated evidence should pass the release gate: report=%+v development=%+v", report.Failures, development.Failures)
	}
	if development.Comparison.InputTokenRatio <= 1 || stability.Comparison.InputTokenRatio >= 1 || report.Models[0].DevelopmentComparison.InputTokenRatio != stability.Comparison.InputTokenRatio {
		t.Fatalf("gate did not retain primary diagnostics and use repeated physical evidence: primary=%+v repeated=%+v release=%+v", development.Comparison, stability.Comparison, report.Models[0].DevelopmentComparison)
	}
}

func TestModelStabilityEvaluatorRejectsRepeatedPhysicalRegression(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	suite := observation.Suite
	suite.Gates.MaxInputTokenRatio = 0.5
	runs := modelStabilityRuns(suite, observation.ProviderCalls, suite.Gates.MinRepeatedRunsPerCase)
	evaluator := NewModelStabilityEvaluator()
	evidence, err := evaluator.Build(suite, observation.ModelStability.EndpointSHA256, runs)
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluator.EvaluateRepeated(suite, observation.ModelStability.EndpointSHA256, evidence)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || report.ModelStability == nil || !containsString(report.Failures, "input token ratio") {
		t.Fatalf("repeated physical regression did not fail: %+v", report)
	}
}

func TestModelStabilityEvaluatorRejectsIncompleteNonContiguousOrReusedRuns(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	suite := observation.Suite
	endpointSHA256 := observation.ModelStability.EndpointSHA256
	evaluator := NewModelStabilityEvaluator()

	incomplete := modelStabilityRuns(suite, observation.ProviderCalls, 5)
	first := incomplete[0]
	incomplete = slices.DeleteFunc(incomplete, func(run ModelStabilityRun) bool {
		return run.CaseID == first.CaseID && run.Arm == first.Arm
	})
	if _, err := evaluator.Build(suite, endpointSHA256, incomplete); err == nil || !strings.Contains(err.Error(), "run groups") {
		t.Fatalf("incomplete batch was not rejected: %v", err)
	}

	nonContiguous := modelStabilityRuns(suite, observation.ProviderCalls, 5)
	nonContiguous[0].Repeat = 6
	nonContiguous[0].ProviderCall.Scope.Repeat = 6
	nonContiguous[0].ProviderCall.SHA256 = externalProviderBatchDigest(nonContiguous[0].ProviderCall)
	nonContiguous[0].Run.Execution.ProviderRecordSHA256 = nonContiguous[0].ProviderCall.SHA256
	if _, err := evaluator.Build(suite, endpointSHA256, nonContiguous); err == nil || !strings.Contains(err.Error(), "not contiguous") {
		t.Fatalf("non-contiguous repeats were not rejected: %v", err)
	}

	duplicated := modelStabilityRuns(suite, observation.ProviderCalls, 5)
	duplicated = append(duplicated, duplicated[0])
	if _, err := evaluator.Build(suite, endpointSHA256, duplicated); err == nil || !strings.Contains(err.Error(), "duplicated") {
		t.Fatalf("duplicate repeat was not rejected: %v", err)
	}

	reused := modelStabilityRuns(suite, observation.ProviderCalls, 5)
	reused[1].ProviderCall = reused[0].ProviderCall
	reused[1].Run.Execution.ProviderRecordSHA256 = reused[0].ProviderCall.SHA256
	if _, err := evaluator.Build(suite, endpointSHA256, reused); err == nil || !strings.Contains(err.Error(), "reused a Provider batch") {
		t.Fatalf("reused Provider batch was not rejected: %v", err)
	}
}

func TestContinuousEvaluationGateRejectsUnstableRepeatedModelRuns(t *testing.T) {
	request := passingContinuousGateRequest()
	observation := request.Models[0].Development
	suite := observation.Suite
	runs := modelStabilityRuns(suite, observation.ProviderCalls, suite.Gates.MinRepeatedRunsPerCase)
	failed := 0
	for index := range runs {
		if runs[index].Arm != ArmDomainry || runs[index].Repeat < 4 {
			continue
		}
		runs[index].Run.Status = "failed"
		runs[index].Run.CompletionClaimed = false
		runs[index].Run.Accepted = false
		runs[index].Run.RequirementChecks = append([]RequirementCheck(nil), runs[index].Run.RequirementChecks...)
		for checkIndex := range runs[index].Run.RequirementChecks {
			runs[index].Run.RequirementChecks[checkIndex].Passed = false
			runs[index].Run.RequirementChecks[checkIndex].Basis = "provider failed during repeated run"
			runs[index].Run.RequirementChecks[checkIndex].Evidence = nil
		}
		batch := &runs[index].ProviderCall
		batch.Calls = append([]ExternalProviderCallRecord(nil), batch.Calls...)
		batch.Calls[0].Succeeded = false
		batch.Calls[0].ResponseSHA256 = ""
		batch.Calls[0].ServedModel = ""
		batch.Calls[0].ErrorCode = "provider_transient"
		batch.Calls[0].Retryable = true
		batch.ServedModel = ""
		batch.SHA256 = externalProviderBatchDigest(*batch)
		runs[index].Run.Execution.ProviderRecordSHA256 = batch.SHA256
		failed++
		if failed == 6 {
			break
		}
	}
	evidence, err := NewModelStabilityEvaluator().Build(suite, request.Models[0].Identity.ProviderEndpointSHA256, runs)
	if err != nil {
		t.Fatal(err)
	}
	request.Models[0].Development.ModelStability = evidence

	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil {
		t.Fatal(err)
	}
	if report.Passed || !containsString(report.Failures, "non-deterministic failure rate") {
		t.Fatalf("unstable repeated runs did not fail the release gate: %+v", report.Failures)
	}
	metrics := report.Models[0].DevelopmentModelStability.Arms[ArmDomainry]
	if metrics.NonDeterministicFailures != 6 || metrics.FailureDistribution["provider_transient"] != 6 {
		t.Fatalf("failure distribution was not preserved: %+v", metrics)
	}
}
