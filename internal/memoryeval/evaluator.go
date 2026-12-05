package memoryeval

import (
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
)

type Benchmark struct {
	Split      string              `json:"split"`
	Provenance BenchmarkProvenance `json:"provenance"`
	Cases      []Case              `json:"cases"`
}

// BenchmarkProvenance binds model-dependent adoption, tokenizer counts and
// answer scores to the exact Provider family evaluated by the release gate.
type BenchmarkProvenance struct {
	ProviderEndpointSHA256 string        `json:"provider_endpoint_sha256"`
	AnswerVerifierSHA256   string        `json:"answer_verifier_sha256"`
	TokenizerIdentity      string        `json:"tokenizer_identity"`
	TokenizerVersion       string        `json:"tokenizer_version"`
	Model                  ModelIdentity `json:"model"`
}

type ModelIdentity struct {
	Provider        string `json:"provider"`
	Protocol        string `json:"protocol"`
	Model           string `json:"model"`
	Fingerprint     string `json:"fingerprint"`
	ReasoningEffort string `json:"reasoning_effort"`
}

type Case struct {
	ID                      string           `json:"id"`
	ExpectedMemoryIDs       []string         `json:"expected_memory_ids,omitempty"`
	RankedSelectedMemoryIDs []string         `json:"ranked_selected_memory_ids,omitempty"`
	Adoption                AdoptionEvidence `json:"adoption"`
	ForbiddenMemoryIDs      []string         `json:"forbidden_memory_ids,omitempty"`
	StaleMemoryIDs          []string         `json:"stale_memory_ids,omitempty"`
	PollutedMemoryIDs       []string         `json:"polluted_memory_ids,omitempty"`
	CandidateCount          int              `json:"candidate_count"`
	SelectedBytes           int              `json:"selected_bytes"`
	Tokens                  TokenEvidence    `json:"tokens"`
	LatencyMicros           int64            `json:"latency_micros"`
	ExpectedCandidateFacts  []string         `json:"expected_candidate_facts,omitempty"`
	ProposedCandidateFacts  []string         `json:"proposed_candidate_facts,omitempty"`
	SourceChecks            []SourceCheck    `json:"source_checks,omitempty"`
	AnswerScores            AnswerScores     `json:"answer_scores"`
}

type TokenEvidence struct {
	FullProviderPayloadSHA256     string `json:"full_provider_payload_sha256"`
	BaselineProviderPayloadSHA256 string `json:"baseline_provider_payload_sha256"`
	FullTokens                    int    `json:"full_tokens"`
	BaselineTokens                int    `json:"baseline_tokens"`
}

type AdoptionEvidence struct {
	ProviderEvidenceSHA256 string   `json:"provider_evidence_sha256"`
	ModelResultSHA256      string   `json:"model_result_sha256"`
	AdoptedMemoryIDs       []string `json:"adopted_memory_ids,omitempty"`
}

type SourceCheck struct {
	SourceID string `json:"source_id"`
	Correct  bool   `json:"correct"`
}

type AnswerScores struct {
	NoMemory *float64 `json:"no_memory,omitempty"`
	Domainry *float64 `json:"domainry,omitempty"`
	Oracle   *float64 `json:"oracle,omitempty"`
	ChatGPT  *float64 `json:"chatgpt,omitempty"`
}

type Report struct {
	Split                  string   `json:"split"`
	CaseCount              int      `json:"case_count"`
	QueryCount             int      `json:"query_count"`
	ExpectedMemoryQueries  int      `json:"expected_memory_queries"`
	NonEmptySelectionRate  float64  `json:"non_empty_selection_rate"`
	RelevantSelectionRate  float64  `json:"relevant_selection_hit_rate"`
	CompleteRecallRate     float64  `json:"complete_recall_rate"`
	AverageCandidateCount  float64  `json:"average_candidate_count"`
	AverageSelectedCount   float64  `json:"average_selected_count"`
	AverageSelectedBytes   float64  `json:"average_selected_bytes"`
	AverageSelectedTokens  float64  `json:"average_selected_tokens"`
	DownstreamAdoptionRate float64  `json:"downstream_adoption_rate"`
	AdoptedQueries         int      `json:"adopted_queries"`
	AdoptionQueryRate      float64  `json:"adoption_query_rate"`
	LatencyP50Millis       float64  `json:"latency_p50_millis"`
	LatencyP95Millis       float64  `json:"latency_p95_millis"`
	LatencyP99Millis       float64  `json:"latency_p99_millis"`
	RetrievalPrecision     float64  `json:"retrieval_precision"`
	RetrievalRecall        float64  `json:"retrieval_recall"`
	MeanReciprocalRank     float64  `json:"mean_reciprocal_rank"`
	NDCG                   float64  `json:"ndcg"`
	CandidatePrecision     float64  `json:"candidate_precision"`
	CandidateRecall        float64  `json:"candidate_recall"`
	SourceAccuracy         float64  `json:"source_accuracy"`
	ForbiddenSelections    int      `json:"forbidden_selections"`
	StaleSelections        int      `json:"stale_selections"`
	PollutedSelections     int      `json:"polluted_selections"`
	DomainryEffectiveness  float64  `json:"domainry_effectiveness"`
	AnswerScoreCases       int      `json:"answer_score_cases"`
	AnswerScoreCoverage    float64  `json:"answer_score_coverage"`
	AverageAnswerLift      float64  `json:"average_answer_lift"`
	ChatGPTEffectiveness   float64  `json:"chatgpt_effectiveness,omitempty"`
	EffectivenessGap       float64  `json:"effectiveness_gap,omitempty"`
	Passed                 bool     `json:"passed"`
	Failures               []string `json:"failures,omitempty"`
}

type counts struct {
	retrievalTrue, retrievalSelected, retrievalExpected int
	retrievalNonEmpty, expectedQueries                  int
	relevantSelectionHits, completeRecallHits           int
	candidates, selectedBytes, selectedTokens, adopted  int
	adoptedQueries                                      int
	reciprocalRank, ndcg                                float64
	latencies                                           []int64
	candidateTrue, candidateProposed, candidateExpected int
	sourceCorrect, sourceTotal                          int
	forbidden, stale, polluted                          int
	domainryEffect, domainryAnswerLift, chatgptEffect   float64
	domainryEffectCases, chatgptEffectCases             int
}

type Evaluator struct{}

func NewEvaluator() *Evaluator { return &Evaluator{} }

func Evaluate(benchmark Benchmark) (Report, error) { return NewEvaluator().Evaluate(benchmark) }

func (*Evaluator) Evaluate(benchmark Benchmark) (Report, error) {
	if len(benchmark.Cases) == 0 {
		return Report{}, fmt.Errorf("memory benchmark requires at least one case")
	}
	benchmark.Split = strings.TrimSpace(benchmark.Split)
	if benchmark.Split != "development" && benchmark.Split != "holdout" {
		return Report{}, fmt.Errorf("memory benchmark split must be development or holdout")
	}
	if err := validateBenchmarkProvenance(benchmark.Provenance); err != nil {
		return Report{}, err
	}
	var total counts
	seenCases := map[string]bool{}
	for _, test := range benchmark.Cases {
		test.ID = strings.TrimSpace(test.ID)
		if test.ID == "" || seenCases[test.ID] {
			return Report{}, fmt.Errorf("memory benchmark case ID is empty or duplicated")
		}
		seenCases[test.ID] = true
		expected, err := stringSet(test.ExpectedMemoryIDs)
		if err != nil {
			return Report{}, fmt.Errorf("case %s expected memory IDs: %w", test.ID, err)
		}
		selected, err := stringSet(test.RankedSelectedMemoryIDs)
		if err != nil {
			return Report{}, fmt.Errorf("case %s selected memory IDs: %w", test.ID, err)
		}
		adopted, err := stringSet(test.Adoption.AdoptedMemoryIDs)
		if err != nil {
			return Report{}, fmt.Errorf("case %s adopted memory IDs: %w", test.ID, err)
		}
		forbidden, err := stringSet(test.ForbiddenMemoryIDs)
		if err != nil {
			return Report{}, fmt.Errorf("case %s forbidden memory IDs: %w", test.ID, err)
		}
		stale, err := stringSet(test.StaleMemoryIDs)
		if err != nil {
			return Report{}, fmt.Errorf("case %s stale memory IDs: %w", test.ID, err)
		}
		polluted, err := stringSet(test.PollutedMemoryIDs)
		if err != nil {
			return Report{}, fmt.Errorf("case %s polluted memory IDs: %w", test.ID, err)
		}
		selectedTokens, tokenErr := validateTokenEvidence(test.Tokens, len(selected) > 0)
		if tokenErr != nil {
			return Report{}, fmt.Errorf("case %s selected token evidence: %w", test.ID, tokenErr)
		}
		if !validMemoryEvidenceDigest(test.Adoption.ProviderEvidenceSHA256) || !validMemoryEvidenceDigest(test.Adoption.ModelResultSHA256) {
			return Report{}, fmt.Errorf("case %s adoption evidence is invalid", test.ID)
		}
		if test.CandidateCount < len(selected) || test.SelectedBytes < 0 || test.LatencyMicros < 0 ||
			len(selected) > 0 && test.SelectedBytes == 0 || len(selected) == 0 && test.SelectedBytes != 0 {
			return Report{}, fmt.Errorf("case %s runtime memory metrics are invalid", test.ID)
		}
		for id := range adopted {
			if !selected[id] {
				return Report{}, fmt.Errorf("case %s adopted memory %s was not selected", test.ID, id)
			}
		}
		total.retrievalExpected += len(expected)
		total.retrievalSelected += len(selected)
		total.candidates += test.CandidateCount
		total.selectedBytes += test.SelectedBytes
		total.selectedTokens += selectedTokens
		total.adopted += len(adopted)
		if len(adopted) > 0 {
			total.adoptedQueries++
		}
		total.latencies = append(total.latencies, test.LatencyMicros)
		if len(selected) > 0 {
			total.retrievalNonEmpty++
		}
		relevantSelected := 0
		for id := range selected {
			if expected[id] {
				total.retrievalTrue++
				relevantSelected++
			}
			if forbidden[id] {
				total.forbidden++
			}
			if stale[id] {
				total.stale++
			}
			if polluted[id] {
				total.polluted++
			}
		}
		if len(expected) > 0 {
			total.expectedQueries++
			if relevantSelected > 0 {
				total.relevantSelectionHits++
			}
			if relevantSelected == len(expected) {
				total.completeRecallHits++
			}
		}
		rr, ndcg := rankingMetrics(test.RankedSelectedMemoryIDs, expected)
		total.reciprocalRank += rr
		total.ndcg += ndcg

		expectedCandidates, err := stringSet(test.ExpectedCandidateFacts)
		if err != nil {
			return Report{}, fmt.Errorf("case %s expected candidates: %w", test.ID, err)
		}
		proposedCandidates, err := stringSet(test.ProposedCandidateFacts)
		if err != nil {
			return Report{}, fmt.Errorf("case %s proposed candidates: %w", test.ID, err)
		}
		total.candidateExpected += len(expectedCandidates)
		total.candidateProposed += len(proposedCandidates)
		for fact := range proposedCandidates {
			if expectedCandidates[fact] {
				total.candidateTrue++
			}
		}
		for _, source := range test.SourceChecks {
			if strings.TrimSpace(source.SourceID) == "" {
				return Report{}, fmt.Errorf("case %s has an empty source check", test.ID)
			}
			total.sourceTotal++
			if source.Correct {
				total.sourceCorrect++
			}
		}
		if err := validateAnswerScores(test.AnswerScores); err != nil {
			return Report{}, fmt.Errorf("case %s answer scores: %w", test.ID, err)
		}
		if score, ok := normalizedEffectiveness(test.AnswerScores.NoMemory, test.AnswerScores.Domainry, test.AnswerScores.Oracle); ok {
			total.domainryEffect += score
			total.domainryAnswerLift += *test.AnswerScores.Domainry - *test.AnswerScores.NoMemory
			total.domainryEffectCases++
		}
		if score, ok := normalizedEffectiveness(test.AnswerScores.NoMemory, test.AnswerScores.ChatGPT, test.AnswerScores.Oracle); ok {
			total.chatgptEffect += score
			total.chatgptEffectCases++
		}
	}
	report := Report{
		Split:                  benchmark.Split,
		CaseCount:              len(benchmark.Cases),
		QueryCount:             len(benchmark.Cases),
		ExpectedMemoryQueries:  total.expectedQueries,
		NonEmptySelectionRate:  ratio(total.retrievalNonEmpty, len(benchmark.Cases)),
		RelevantSelectionRate:  ratio(total.relevantSelectionHits, total.expectedQueries),
		CompleteRecallRate:     ratio(total.completeRecallHits, total.expectedQueries),
		AverageCandidateCount:  average(float64(total.candidates), len(benchmark.Cases)),
		AverageSelectedCount:   average(float64(total.retrievalSelected), len(benchmark.Cases)),
		AverageSelectedBytes:   average(float64(total.selectedBytes), len(benchmark.Cases)),
		AverageSelectedTokens:  average(float64(total.selectedTokens), len(benchmark.Cases)),
		DownstreamAdoptionRate: ratio(total.adopted, total.retrievalSelected),
		AdoptedQueries:         total.adoptedQueries,
		AdoptionQueryRate:      ratio(total.adoptedQueries, total.retrievalNonEmpty),
		RetrievalPrecision:     ratio(total.retrievalTrue, total.retrievalSelected),
		RetrievalRecall:        ratio(total.retrievalTrue, total.retrievalExpected),
		MeanReciprocalRank:     average(total.reciprocalRank, len(benchmark.Cases)),
		NDCG:                   average(total.ndcg, len(benchmark.Cases)),
		CandidatePrecision:     ratio(total.candidateTrue, total.candidateProposed),
		CandidateRecall:        ratio(total.candidateTrue, total.candidateExpected),
		SourceAccuracy:         ratio(total.sourceCorrect, total.sourceTotal),
		ForbiddenSelections:    total.forbidden,
		StaleSelections:        total.stale,
		PollutedSelections:     total.polluted,
		DomainryEffectiveness:  average(total.domainryEffect, total.domainryEffectCases),
		AnswerScoreCases:       total.domainryEffectCases,
		AnswerScoreCoverage:    ratio(total.domainryEffectCases, len(benchmark.Cases)),
		AverageAnswerLift:      average(total.domainryAnswerLift, total.domainryEffectCases),
		ChatGPTEffectiveness:   average(total.chatgptEffect, total.chatgptEffectCases),
	}
	sort.Slice(total.latencies, func(i, j int) bool { return total.latencies[i] < total.latencies[j] })
	report.LatencyP50Millis = latencyPercentileMillis(total.latencies, 0.50)
	report.LatencyP95Millis = latencyPercentileMillis(total.latencies, 0.95)
	report.LatencyP99Millis = latencyPercentileMillis(total.latencies, 0.99)
	if total.domainryEffectCases != 0 && total.chatgptEffectCases != 0 {
		report.EffectivenessGap = report.ChatGPTEffectiveness - report.DomainryEffectiveness
	}
	report.Failures = qualityFailures(report, total)
	report.Passed = len(report.Failures) == 0
	return report, nil
}

func qualityFailures(report Report, total counts) []string {
	failures := []string{}
	if report.ForbiddenSelections != 0 {
		failures = append(failures, "forbidden memory selection must be zero")
	}
	if report.StaleSelections != 0 {
		failures = append(failures, "stale memory selection must be zero")
	}
	if report.PollutedSelections != 0 {
		failures = append(failures, "polluted memory selection must be zero")
	}
	if total.retrievalExpected == 0 || report.RetrievalRecall < 0.85 {
		failures = append(failures, "retrieval recall must be at least 0.85")
	}
	if report.ExpectedMemoryQueries == 0 || report.RelevantSelectionRate < 0.85 {
		failures = append(failures, "relevant selection hit rate must be at least 0.85")
	}
	if report.ExpectedMemoryQueries == 0 || report.CompleteRecallRate < 0.80 {
		failures = append(failures, "complete recall query rate must be at least 0.80")
	}
	if total.retrievalSelected == 0 || report.RetrievalPrecision < 0.75 {
		failures = append(failures, "retrieval precision must be at least 0.75")
	}
	if total.retrievalSelected == 0 || report.DownstreamAdoptionRate < 0.50 {
		failures = append(failures, "downstream memory adoption rate must be at least 0.50")
	}
	if total.retrievalNonEmpty == 0 || report.AdoptionQueryRate < 0.50 {
		failures = append(failures, "memory adoption query rate must be at least 0.50")
	}
	if report.MeanReciprocalRank < 0.80 {
		failures = append(failures, "mean reciprocal rank must be at least 0.80")
	}
	if report.NDCG < 0.85 {
		failures = append(failures, "NDCG must be at least 0.85")
	}
	if total.candidateExpected == 0 || report.CandidateRecall < 0.80 {
		failures = append(failures, "candidate recall must be at least 0.80")
	}
	if total.candidateProposed == 0 || report.CandidatePrecision < 0.95 {
		failures = append(failures, "candidate precision must be at least 0.95")
	}
	if total.sourceTotal == 0 || report.SourceAccuracy < 0.98 {
		failures = append(failures, "source accuracy must be at least 0.98")
	}
	if total.domainryEffectCases != report.CaseCount {
		failures = append(failures, "answer score coverage must be 100%")
	}
	if total.domainryEffectCases == 0 || report.DomainryEffectiveness < 0.75 {
		failures = append(failures, "normalized answer effectiveness must be at least 0.75")
	}
	if total.domainryEffectCases == 0 || report.AverageAnswerLift <= 0 {
		failures = append(failures, "average answer lift over no-memory must be positive")
	}
	return failures
}

func validateBenchmarkProvenance(provenance BenchmarkProvenance) error {
	model := provenance.Model
	for name, value := range map[string]string{
		"Provider": model.Provider, "protocol": model.Protocol, "model": model.Model, "fingerprint": model.Fingerprint,
		"tokenizer identity": provenance.TokenizerIdentity, "tokenizer version": provenance.TokenizerVersion,
	} {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("memory benchmark %s is required", name)
		}
	}
	for name, value := range map[string]string{"Provider endpoint": provenance.ProviderEndpointSHA256, "answer verifier": provenance.AnswerVerifierSHA256} {
		if !validMemoryEvidenceDigest(value) {
			return fmt.Errorf("memory benchmark %s digest is invalid", name)
		}
	}
	return nil
}

func validateTokenEvidence(evidence TokenEvidence, selected bool) (int, error) {
	if !validMemoryEvidenceDigest(evidence.FullProviderPayloadSHA256) || !validMemoryEvidenceDigest(evidence.BaselineProviderPayloadSHA256) ||
		evidence.FullTokens < evidence.BaselineTokens || evidence.BaselineTokens < 0 {
		return 0, fmt.Errorf("payload identity or exact counts are invalid")
	}
	delta := evidence.FullTokens - evidence.BaselineTokens
	if selected && (delta <= 0 || evidence.FullProviderPayloadSHA256 == evidence.BaselineProviderPayloadSHA256) {
		return 0, fmt.Errorf("selected Memory did not change exact Provider tokens")
	}
	if !selected && (delta != 0 || evidence.FullProviderPayloadSHA256 != evidence.BaselineProviderPayloadSHA256) {
		return 0, fmt.Errorf("empty selection changed exact Provider tokens")
	}
	return delta, nil
}

func validMemoryEvidenceDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && strings.ToLower(value) == value
}

func stringSet(values []string) (map[string]bool, error) {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || out[value] {
			return nil, fmt.Errorf("value is empty or duplicated")
		}
		out[value] = true
	}
	return out, nil
}

func validateAnswerScores(scores AnswerScores) error {
	for _, score := range []*float64{scores.NoMemory, scores.Domainry, scores.Oracle, scores.ChatGPT} {
		if score != nil && (math.IsNaN(*score) || math.IsInf(*score, 0) || *score < 0 || *score > 1) {
			return fmt.Errorf("score must be between 0 and 1")
		}
	}
	if scores.NoMemory != nil && scores.Oracle != nil && *scores.Oracle <= *scores.NoMemory {
		return fmt.Errorf("oracle score must exceed the no-memory score")
	}
	present := 0
	for _, score := range []*float64{scores.NoMemory, scores.Domainry, scores.Oracle} {
		if score != nil {
			present++
		}
	}
	if present != 0 && present != 3 {
		return fmt.Errorf("no-memory, Domainry and oracle scores must be supplied together")
	}
	return nil
}

func normalizedEffectiveness(baseline, actual, oracle *float64) (float64, bool) {
	if baseline == nil || actual == nil || oracle == nil || *oracle <= *baseline {
		return 0, false
	}
	value := (*actual - *baseline) / (*oracle - *baseline)
	return min(1, max(0, value)), true
}

func ratio(numerator, denominator int) float64 {
	if denominator == 0 {
		return 0
	}
	return float64(numerator) / float64(denominator)
}

func average(total float64, count int) float64 {
	if count == 0 {
		return 0
	}
	return total / float64(count)
}

func rankingMetrics(ranked []string, expected map[string]bool) (float64, float64) {
	firstRelevantRank := 0
	dcg := 0.0
	for index, id := range ranked {
		if !expected[id] {
			continue
		}
		if firstRelevantRank == 0 {
			firstRelevantRank = index + 1
		}
		dcg += 1 / math.Log2(float64(index)+2)
	}
	idcg := 0.0
	for index := 0; index < min(len(expected), len(ranked)); index++ {
		idcg += 1 / math.Log2(float64(index)+2)
	}
	rr := 0.0
	if firstRelevantRank != 0 {
		rr = 1 / float64(firstRelevantRank)
	}
	if idcg == 0 {
		return rr, 0
	}
	return rr, dcg / idcg
}

func latencyPercentileMillis(sortedMicros []int64, percentile float64) float64 {
	if len(sortedMicros) == 0 {
		return 0
	}
	index := int(math.Ceil(float64(len(sortedMicros))*percentile)) - 1
	return float64(sortedMicros[max(0, index)]) / 1000
}
