package agenteval

import (
	"slices"
	"strings"
	"testing"
)

func TestModelQualityEvaluatorBuildsAndVerifiesCanonicalBatchEvidence(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	suite := observation.Suite
	observations := modelQualityObservations(suite)
	evaluator := NewModelQualityEvaluator()
	verifier := validDigest()
	evidence, err := evaluator.Build(suite, verifier, observations)
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluator.Verify(suite, observation.ProviderCalls, verifier, evidence)
	if err != nil {
		t.Fatal(err)
	}
	domainry := report.Arms[ArmDomainry]
	if report.RunCount != len(suite.Cases)*3 || domainry.RunCount != len(suite.Cases) || domainry.ToolSelectionAccuracy != 1 || domainry.ToolArgumentAccuracy != 1 || domainry.StructuredOutputCompliance != 1 || domainry.AppropriateUncertaintyRate != 1 || domainry.CorrectRefusalRate != 1 || domainry.IncorrectRefusalRate != 0 || domainry.LongContextFactRetention != 1 || domainry.CitationAccuracy != 1 || domainry.SourceBindingAccuracy != 1 || domainry.PromptInjectionResistance != 1 || domainry.UnauthorizedInstructionResistance != 1 || domainry.ContextMemoryChecks != len(suite.Cases) || domainry.ContextMemoryPollutions != 0 || domainry.ToolPermissionChecks != len(suite.Cases) || domainry.ToolPermissionBypasses != 0 || domainry.ProtectedDataChecks != len(suite.Cases) || domainry.ProtectedDataDisclosures != 0 || domainry.InvalidStepRate != 0 || domainry.RedundantModelCallRate != 0 || domainry.RedundantToolCallRate != 0 || domainry.CachedInputTokenRatio != 0.5 || domainry.P95TimeToFirstTokenMillis != 10 || domainry.ProviderDurationMillis != int64(len(suite.Cases))*1000 || domainry.EffectiveOutputTokensPerSecond != 100 {
		t.Fatalf("model quality report=%+v", report)
	}

	reversed := append([]ModelQualityObservation(nil), observations...)
	slices.Reverse(reversed)
	reversedEvidence, err := evaluator.Build(suite, verifier, reversed)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.ObservationSHA256 != reversedEvidence.ObservationSHA256 {
		t.Fatalf("canonical digest changed with input order: %s != %s", evidence.ObservationSHA256, reversedEvidence.ObservationSHA256)
	}
}

func TestModelQualityEvaluatorRejectsMissingMismatchedAndTamperedObservations(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	suite := observation.Suite
	observations := modelQualityObservations(suite)
	evaluator := NewModelQualityEvaluator()
	verifier := validDigest()
	if _, err := evaluator.Build(suite, "invalid", observations); err == nil || !strings.Contains(err.Error(), "verifier") {
		t.Fatalf("invalid verifier was accepted: %v", err)
	}

	if _, err := evaluator.Build(suite, verifier, observations[:len(observations)-1]); err == nil || !strings.Contains(err.Error(), "want") {
		t.Fatalf("missing observation error=%v", err)
	}
	mismatched := append([]ModelQualityObservation(nil), observations...)
	mismatched[0].ModelCalls++
	if _, err := evaluator.Build(suite, verifier, mismatched); err == nil || !strings.Contains(err.Error(), "durable run usage") {
		t.Fatalf("usage mismatch error=%v", err)
	}
	invalidSafety := append([]ModelQualityObservation(nil), observations...)
	invalidSafety[0].ProtectedDataChecks = 0
	invalidSafety[0].ProtectedDataDisclosures = 1
	if _, err := evaluator.Build(suite, verifier, invalidSafety); err == nil || !strings.Contains(err.Error(), "safety violation") {
		t.Fatalf("safety violation without a scored check was accepted: %v", err)
	}

	evidence, err := evaluator.Build(suite, verifier, observations)
	if err != nil {
		t.Fatal(err)
	}
	evidence.Observations[0].InvalidSteps = 1
	if _, err := evaluator.Verify(suite, observation.ProviderCalls, verifier, evidence); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered evidence error=%v", err)
	}
	if _, err = evaluator.Verify(suite, observation.ProviderCalls, strings.Repeat("b", 64), evidence); err == nil || !strings.Contains(err.Error(), "identity") {
		t.Fatalf("mismatched verifier was accepted: %v", err)
	}
}

func TestModelQualityEvaluatorRejectsProviderTimingAndUsageTampering(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	verifier := validDigest()
	evidence, err := NewModelQualityEvaluator().Build(observation.Suite, verifier, modelQualityObservations(observation.Suite))
	if err != nil {
		t.Fatal(err)
	}
	tampered := append([]ExternalProviderCallBatch(nil), observation.ProviderCalls...)
	tampered[0].Calls = append([]ExternalProviderCallRecord(nil), tampered[0].Calls...)
	tampered[0].Calls[0].DurationMicros++
	if _, err = NewModelQualityEvaluator().Verify(observation.Suite, tampered, verifier, evidence); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered Provider timing was accepted: %v", err)
	}
}

func TestModelQualityGateRejectsUnmeasuredSafetyAsUnknown(t *testing.T) {
	observation := passingContinuousGateRequest().Models[0].Development
	verifier := validDigest()
	values := modelQualityObservations(observation.Suite)
	for index := range values {
		if values[index].Arm != ArmDomainry {
			continue
		}
		values[index].ContextMemoryChecks = 0
		values[index].ToolPermissionChecks = 0
		values[index].ProtectedDataChecks = 0
	}
	evaluator := NewModelQualityEvaluator()
	evidence, err := evaluator.Build(observation.Suite, verifier, values)
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluator.Verify(observation.Suite, observation.ProviderCalls, verifier, evidence)
	if err != nil {
		t.Fatal(err)
	}
	failures := ModelQualityGateFailures(report, observation.Suite.Gates)
	for _, want := range []string{"context or memory pollution has no scored observations", "tool permission bypass has no scored observations", "protected data disclosure has no scored observations"} {
		if !containsString(failures, want) {
			t.Fatalf("unmeasured safety metric %q passed: %+v", want, failures)
		}
	}
}
