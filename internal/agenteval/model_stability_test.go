package agenteval

import (
	"slices"
	"strings"
	"testing"
)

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
		if failed == 2 {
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
	if metrics.NonDeterministicFailures != 2 || metrics.FailureDistribution["provider_transient"] != 2 {
		t.Fatalf("failure distribution was not preserved: %+v", metrics)
	}
}
