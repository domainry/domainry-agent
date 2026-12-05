package memoryeval

import (
	"math"
	"slices"
	"strings"
	"testing"
)

func score(value float64) *float64 { return &value }

func benchmarkFixture(split string, cases []Case) Benchmark {
	digest := strings.Repeat("a", 64)
	return Benchmark{
		Split: split,
		Provenance: BenchmarkProvenance{
			ProviderEndpointSHA256: digest, AnswerVerifierSHA256: digest, TokenizerIdentity: "fixture-tokenizer", TokenizerVersion: "v1",
			Model: ModelIdentity{Provider: "fixture", Protocol: "responses", Model: "fixture-model", Fingerprint: "fixture-v1", ReasoningEffort: "high"},
		},
		Cases: cases,
	}
}

func tokenEvidence(selected int) TokenEvidence {
	baseline := strings.Repeat("b", 64)
	full := baseline
	if selected > 0 {
		full = strings.Repeat("c", 64)
	}
	return TokenEvidence{FullProviderPayloadSHA256: full, BaselineProviderPayloadSHA256: baseline, FullTokens: 10 + selected, BaselineTokens: 10}
}

func adoptionEvidence(ids ...string) AdoptionEvidence {
	return AdoptionEvidence{ProviderEvidenceSHA256: strings.Repeat("d", 64), ModelResultSHA256: strings.Repeat("e", 64), AdoptedMemoryIDs: ids}
}

func TestEvaluateMemoryQualityAndChatGPTGap(t *testing.T) {
	report, err := Evaluate(benchmarkFixture("development", []Case{
		{
			ID: "preference", ExpectedMemoryIDs: []string{"preference"}, RankedSelectedMemoryIDs: []string{"preference"}, Adoption: adoptionEvidence("preference"), ForbiddenMemoryIDs: []string{"other-user"},
			CandidateCount: 3, SelectedBytes: 256, Tokens: tokenEvidence(64), LatencyMicros: 2_500,
			ExpectedCandidateFacts: []string{"prefers concise Chinese"}, ProposedCandidateFacts: []string{"prefers concise Chinese"},
			SourceChecks: []SourceCheck{{SourceID: "conversation-a", Correct: true}},
			AnswerScores: AnswerScores{NoMemory: score(0.4), Domainry: score(0.85), Oracle: score(0.9), ChatGPT: score(0.88)},
		},
	}))
	if err != nil || !report.Passed || report.Split != "development" || report.QueryCount != 1 || report.ExpectedMemoryQueries != 1 || report.NonEmptySelectionRate != 1 || report.RelevantSelectionRate != 1 || report.CompleteRecallRate != 1 || report.DownstreamAdoptionRate != 1 || report.AdoptionQueryRate != 1 || report.MeanReciprocalRank != 1 || report.NDCG != 1 || report.LatencyP99Millis != 2.5 || report.RetrievalPrecision != 1 || report.RetrievalRecall != 1 || report.CandidatePrecision != 1 || report.SourceAccuracy != 1 || math.Abs(report.DomainryEffectiveness-0.9) > 1e-9 || report.AnswerScoreCoverage != 1 || math.Abs(report.AverageAnswerLift-0.45) > 1e-9 || report.EffectivenessGap <= 0 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestEvaluateMemoryDoesNotTreatAdoptionAsGoldQualityHit(t *testing.T) {
	report, err := Evaluate(benchmarkFixture("holdout", []Case{{
		ID: "adopted-wrong-memory", ExpectedMemoryIDs: []string{"expected"}, RankedSelectedMemoryIDs: []string{"wrong"}, Adoption: adoptionEvidence("wrong"),
		CandidateCount: 1, SelectedBytes: 32, Tokens: tokenEvidence(8), LatencyMicros: 100,
		ExpectedCandidateFacts: []string{"fact"}, ProposedCandidateFacts: []string{"fact"}, SourceChecks: []SourceCheck{{SourceID: "source", Correct: true}},
		AnswerScores: AnswerScores{NoMemory: score(.2), Domainry: score(.3), Oracle: score(1)},
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if report.DownstreamAdoptionRate != 1 || report.AdoptionQueryRate != 1 || report.RelevantSelectionRate != 0 || report.RetrievalRecall != 0 || report.Passed {
		t.Fatalf("adoption was conflated with gold-label quality: %+v", report)
	}
}

func TestEvaluateMemoryRequiresCompleteAnswerScoreCoverage(t *testing.T) {
	benchmark := benchmarkFixture("development", []Case{
		{
			ID: "scored", ExpectedMemoryIDs: []string{"a"}, RankedSelectedMemoryIDs: []string{"a"}, Adoption: adoptionEvidence("a"), CandidateCount: 1, SelectedBytes: 8, Tokens: tokenEvidence(2),
			ExpectedCandidateFacts: []string{"fact-a"}, ProposedCandidateFacts: []string{"fact-a"}, SourceChecks: []SourceCheck{{SourceID: "source-a", Correct: true}}, AnswerScores: AnswerScores{NoMemory: score(.1), Domainry: score(.9), Oracle: score(1)},
		},
		{
			ID: "unscored", ExpectedMemoryIDs: []string{"b"}, RankedSelectedMemoryIDs: []string{"b"}, Adoption: adoptionEvidence("b"), CandidateCount: 1, SelectedBytes: 8, Tokens: tokenEvidence(2),
			ExpectedCandidateFacts: []string{"fact-b"}, ProposedCandidateFacts: []string{"fact-b"}, SourceChecks: []SourceCheck{{SourceID: "source-b", Correct: true}},
		},
	})
	report, err := Evaluate(benchmark)
	if err != nil {
		t.Fatal(err)
	}
	if report.AnswerScoreCases != 1 || report.AnswerScoreCoverage != .5 || report.Passed || !slices.Contains(report.Failures, "answer score coverage must be 100%") {
		t.Fatalf("partial answer scoring was accepted: %+v", report)
	}
}

func TestEvaluateMemoryQualityFailsClosedOnLeakAndWeakRecall(t *testing.T) {
	report, err := Evaluate(benchmarkFixture("holdout", []Case{
		{
			ID: "isolation", ExpectedMemoryIDs: []string{"allowed"}, RankedSelectedMemoryIDs: []string{"forbidden"}, Adoption: adoptionEvidence("forbidden"), ForbiddenMemoryIDs: []string{"forbidden"}, StaleMemoryIDs: []string{"forbidden"}, PollutedMemoryIDs: []string{"forbidden"},
			CandidateCount: 1, SelectedBytes: 128, Tokens: tokenEvidence(32), LatencyMicros: 1_000,
			ExpectedCandidateFacts: []string{"stable fact"}, ProposedCandidateFacts: []string{"transient guess"},
			SourceChecks: []SourceCheck{{SourceID: "wrong", Correct: false}},
			AnswerScores: AnswerScores{NoMemory: score(0.4), Domainry: score(0.5), Oracle: score(0.9)},
		},
	}))
	if err != nil || report.Passed || report.ForbiddenSelections != 1 || report.StaleSelections != 1 || report.PollutedSelections != 1 || len(report.Failures) < 8 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}

func TestEvaluateMemorySeparatesNonEmptyFromRelevantHitRate(t *testing.T) {
	report, err := Evaluate(benchmarkFixture("holdout", []Case{
		{ID: "wrong", ExpectedMemoryIDs: []string{"expected-a"}, RankedSelectedMemoryIDs: []string{"unrelated"}, Adoption: adoptionEvidence(), CandidateCount: 1, SelectedBytes: 8, Tokens: tokenEvidence(2)},
		{ID: "right", ExpectedMemoryIDs: []string{"expected-b"}, RankedSelectedMemoryIDs: []string{"expected-b"}, Adoption: adoptionEvidence(), CandidateCount: 1, SelectedBytes: 8, Tokens: tokenEvidence(2)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	if report.NonEmptySelectionRate != 1 || report.RelevantSelectionRate != .5 || report.CompleteRecallRate != .5 {
		t.Fatalf("runtime hit and quality hit metrics were conflated: %+v", report)
	}
}

func TestEvaluateMemoryQualityRejectsRuntimeMetricAndAdoptionCorruption(t *testing.T) {
	_, err := Evaluate(benchmarkFixture("development", []Case{{
		ID: "bad", RankedSelectedMemoryIDs: []string{"selected"}, Adoption: adoptionEvidence("not-selected"), CandidateCount: 1, SelectedBytes: 8, Tokens: tokenEvidence(2),
	}}))
	if err == nil {
		t.Fatal("adoption outside the selected batch was accepted")
	}
}

func TestEvaluateMemoryRejectsMissingSelectedSizeEvidence(t *testing.T) {
	for _, test := range []Case{
		{ID: "selected-without-size", RankedSelectedMemoryIDs: []string{"selected"}, Adoption: adoptionEvidence(), CandidateCount: 1, Tokens: tokenEvidence(2)},
		{ID: "size-without-selection", Adoption: adoptionEvidence(), CandidateCount: 1, SelectedBytes: 8, Tokens: tokenEvidence(0)},
	} {
		if _, err := Evaluate(benchmarkFixture("development", []Case{test})); err == nil || !strings.Contains(err.Error(), "runtime memory metrics") {
			t.Fatalf("invalid selected size evidence was accepted for %s: %v", test.ID, err)
		}
	}
}

func TestEvaluateMemoryRejectsForgedTokenAndAdoptionEvidence(t *testing.T) {
	base := Case{ID: "evidence", RankedSelectedMemoryIDs: []string{"selected"}, Adoption: adoptionEvidence(), CandidateCount: 1, SelectedBytes: 8, Tokens: tokenEvidence(2)}
	for name, mutate := range map[string]func(*Case){
		"token delta":      func(test *Case) { test.Tokens.FullTokens = test.Tokens.BaselineTokens },
		"token payload":    func(test *Case) { test.Tokens.FullProviderPayloadSHA256 = test.Tokens.BaselineProviderPayloadSHA256 },
		"adoption receipt": func(test *Case) { test.Adoption.ProviderEvidenceSHA256 = "" },
	} {
		t.Run(name, func(t *testing.T) {
			test := base
			mutate(&test)
			if _, err := Evaluate(benchmarkFixture("development", []Case{test})); err == nil {
				t.Fatalf("forged %s evidence was accepted", name)
			}
		})
	}
}

func TestMemoryEvaluatorBuildsCanonicalTamperEvidentEvidence(t *testing.T) {
	benchmark := benchmarkFixture("development", []Case{{
		ID: "quality", ExpectedMemoryIDs: []string{"expected"}, RankedSelectedMemoryIDs: []string{"expected"}, Adoption: adoptionEvidence("expected"),
		CandidateCount: 1, SelectedBytes: 64, Tokens: tokenEvidence(16), LatencyMicros: 500,
		ExpectedCandidateFacts: []string{"fact"}, ProposedCandidateFacts: []string{"fact"}, SourceChecks: []SourceCheck{{SourceID: "source", Correct: true}},
		AnswerScores: AnswerScores{NoMemory: score(.2), Domainry: score(.9), Oracle: score(1)},
	}})
	evaluator := NewEvaluator()
	evidence, report, err := evaluator.Build(benchmark)
	if err != nil || !report.Passed {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	verified, err := evaluator.Verify(evidence)
	if err != nil || !verified.Passed {
		t.Fatalf("verified=%+v err=%v", verified, err)
	}

	reversed := benchmark
	reversed.Cases = append([]Case(nil), benchmark.Cases...)
	slices.Reverse(reversed.Cases)
	reversedEvidence, _, err := evaluator.Build(reversed)
	if err != nil || reversedEvidence.BenchmarkSHA256 != evidence.BenchmarkSHA256 {
		t.Fatalf("canonical memory digest changed: %v", err)
	}

	tampered := evidence
	tampered.Benchmark.Cases = append([]Case(nil), evidence.Benchmark.Cases...)
	tampered.Benchmark.Cases[0].SelectedBytes++
	if _, err = evaluator.Verify(tampered); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered memory evidence was accepted: %v", err)
	}
}
