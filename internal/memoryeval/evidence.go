package memoryeval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

type Evidence struct {
	BenchmarkSHA256 string    `json:"benchmark_sha256"`
	Benchmark       Benchmark `json:"benchmark"`
}

func (evaluator *Evaluator) Build(benchmark Benchmark) (Evidence, Report, error) {
	canonical := canonicalBenchmark(benchmark)
	report, err := evaluator.Evaluate(canonical)
	if err != nil {
		return Evidence{}, Report{}, err
	}
	digest, err := benchmarkDigest(canonical)
	if err != nil {
		return Evidence{}, Report{}, err
	}
	return Evidence{BenchmarkSHA256: digest, Benchmark: canonical}, report, nil
}

func (evaluator *Evaluator) Verify(evidence Evidence) (Report, error) {
	if len(evidence.BenchmarkSHA256) != 64 {
		return Report{}, fmt.Errorf("memory benchmark evidence digest is invalid")
	}
	canonical := canonicalBenchmark(evidence.Benchmark)
	digest, err := benchmarkDigest(canonical)
	if err != nil {
		return Report{}, err
	}
	if digest != strings.ToLower(evidence.BenchmarkSHA256) {
		return Report{}, fmt.Errorf("memory benchmark evidence digest does not match its canonical benchmark")
	}
	return evaluator.Evaluate(canonical)
}

func canonicalBenchmark(benchmark Benchmark) Benchmark {
	canonical := Benchmark{Split: strings.TrimSpace(benchmark.Split), Provenance: benchmark.Provenance, Cases: append([]Case(nil), benchmark.Cases...)}
	canonical.Provenance.ProviderEndpointSHA256 = strings.ToLower(strings.TrimSpace(canonical.Provenance.ProviderEndpointSHA256))
	canonical.Provenance.AnswerVerifierSHA256 = strings.ToLower(strings.TrimSpace(canonical.Provenance.AnswerVerifierSHA256))
	canonical.Provenance.TokenizerIdentity = strings.TrimSpace(canonical.Provenance.TokenizerIdentity)
	canonical.Provenance.TokenizerVersion = strings.TrimSpace(canonical.Provenance.TokenizerVersion)
	canonical.Provenance.Model.Provider = strings.TrimSpace(canonical.Provenance.Model.Provider)
	canonical.Provenance.Model.Protocol = strings.TrimSpace(canonical.Provenance.Model.Protocol)
	canonical.Provenance.Model.Model = strings.TrimSpace(canonical.Provenance.Model.Model)
	canonical.Provenance.Model.Fingerprint = strings.TrimSpace(canonical.Provenance.Model.Fingerprint)
	canonical.Provenance.Model.ReasoningEffort = strings.TrimSpace(canonical.Provenance.Model.ReasoningEffort)
	for index := range canonical.Cases {
		test := &canonical.Cases[index]
		test.ID = strings.TrimSpace(test.ID)
		test.ExpectedMemoryIDs = canonicalStrings(test.ExpectedMemoryIDs, true)
		test.RankedSelectedMemoryIDs = canonicalStrings(test.RankedSelectedMemoryIDs, false)
		test.Adoption.ProviderEvidenceSHA256 = strings.ToLower(strings.TrimSpace(test.Adoption.ProviderEvidenceSHA256))
		test.Adoption.ModelResultSHA256 = strings.ToLower(strings.TrimSpace(test.Adoption.ModelResultSHA256))
		test.Adoption.AdoptedMemoryIDs = canonicalStrings(test.Adoption.AdoptedMemoryIDs, true)
		test.Tokens.FullProviderPayloadSHA256 = strings.ToLower(strings.TrimSpace(test.Tokens.FullProviderPayloadSHA256))
		test.Tokens.BaselineProviderPayloadSHA256 = strings.ToLower(strings.TrimSpace(test.Tokens.BaselineProviderPayloadSHA256))
		test.ForbiddenMemoryIDs = canonicalStrings(test.ForbiddenMemoryIDs, true)
		test.StaleMemoryIDs = canonicalStrings(test.StaleMemoryIDs, true)
		test.PollutedMemoryIDs = canonicalStrings(test.PollutedMemoryIDs, true)
		test.ExpectedCandidateFacts = canonicalStrings(test.ExpectedCandidateFacts, true)
		test.ProposedCandidateFacts = canonicalStrings(test.ProposedCandidateFacts, true)
		test.SourceChecks = append([]SourceCheck(nil), test.SourceChecks...)
		for sourceIndex := range test.SourceChecks {
			test.SourceChecks[sourceIndex].SourceID = strings.TrimSpace(test.SourceChecks[sourceIndex].SourceID)
		}
		sort.Slice(test.SourceChecks, func(i, j int) bool {
			if test.SourceChecks[i].SourceID != test.SourceChecks[j].SourceID {
				return test.SourceChecks[i].SourceID < test.SourceChecks[j].SourceID
			}
			return !test.SourceChecks[i].Correct && test.SourceChecks[j].Correct
		})
	}
	sort.Slice(canonical.Cases, func(i, j int) bool { return canonical.Cases[i].ID < canonical.Cases[j].ID })
	return canonical
}

func canonicalStrings(values []string, sorted bool) []string {
	canonical := append([]string(nil), values...)
	for index := range canonical {
		canonical[index] = strings.TrimSpace(canonical[index])
	}
	if sorted {
		sort.Strings(canonical)
	}
	return canonical
}

func benchmarkDigest(benchmark Benchmark) (string, error) {
	raw, err := json.Marshal(benchmark)
	if err != nil {
		return "", fmt.Errorf("encode canonical memory benchmark: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
