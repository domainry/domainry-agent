package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/domainry/domainry-agent/internal/memoryeval"
)

func TestBuildMemoryEvidenceWritesImmutableModelBoundArtifact(t *testing.T) {
	score := func(value float64) *float64 { return &value }
	digest := strings.Repeat("a", 64)
	benchmark := memoryeval.Benchmark{
		Split: "development",
		Provenance: memoryeval.BenchmarkProvenance{
			ProviderEndpointSHA256: digest, AnswerVerifierSHA256: digest, TokenizerIdentity: "exact-tokenizer", TokenizerVersion: "v1",
			Model: memoryeval.ModelIdentity{Provider: "provider", Protocol: "responses", Model: "family", Fingerprint: "family-v1", ReasoningEffort: "high"},
		},
		Cases: []memoryeval.Case{{
			ID: "case", ExpectedMemoryIDs: []string{"memory"}, RankedSelectedMemoryIDs: []string{"memory"},
			Adoption:       memoryeval.AdoptionEvidence{ProviderEvidenceSHA256: digest, ModelResultSHA256: digest, AdoptedMemoryIDs: []string{"memory"}},
			CandidateCount: 1, SelectedBytes: 64,
			Tokens:                 memoryeval.TokenEvidence{FullProviderPayloadSHA256: strings.Repeat("b", 64), BaselineProviderPayloadSHA256: strings.Repeat("c", 64), FullTokens: 20, BaselineTokens: 10},
			ExpectedCandidateFacts: []string{"fact"}, ProposedCandidateFacts: []string{"fact"}, SourceChecks: []memoryeval.SourceCheck{{SourceID: "source", Correct: true}},
			AnswerScores: memoryeval.AnswerScores{NoMemory: score(.1), Domainry: score(.9), Oracle: score(1)},
		}},
	}
	raw, err := json.Marshal(benchmark)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	input, output := filepath.Join(directory, "benchmark.json"), filepath.Join(directory, "evidence.json")
	if err = os.WriteFile(input, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := buildMemoryEvidence(input, output)
	if err != nil || !result.Report.Passed || result.Report.AverageSelectedTokens != 10 || result.Report.AverageAnswerLift != .8 {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	if _, err = buildMemoryEvidence(input, output); err == nil {
		t.Fatal("immutable Memory evidence was overwritten")
	}
}

func TestBuildMemoryEvidenceRejectsUnknownInputFields(t *testing.T) {
	directory := t.TempDir()
	input := filepath.Join(directory, "benchmark.json")
	if err := os.WriteFile(input, []byte(`{"split":"development","provenance":{},"cases":[],"unknown":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := buildMemoryEvidence(input, filepath.Join(directory, "evidence.json")); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("non-strict Memory benchmark input was accepted: %v", err)
	}
}
