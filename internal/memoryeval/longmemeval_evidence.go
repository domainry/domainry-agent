package memoryeval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
)

const LongMemEvalEvidenceVersion = 1

// LongMemEvalEvidence content-addresses the complete report used by a release
// gate. The report intentionally contains per-case results: aggregate metrics
// alone cannot prove that a frozen Development or Holdout split was evaluated.
type LongMemEvalEvidence struct {
	Version      int               `json:"version"`
	ReportSHA256 string            `json:"report_sha256"`
	Report       LongMemEvalReport `json:"report"`
}

type LongMemEvalQualityReport struct {
	Split        string                `json:"split"`
	Mode         string                `json:"mode"`
	ReportSHA256 string                `json:"report_sha256"`
	Metrics      LongMemEvalModeReport `json:"metrics"`
	Passed       bool                  `json:"passed"`
	Failures     []string              `json:"failures,omitempty"`
}

// LongMemEvalEvidenceEvaluator owns the invariants for building and verifying
// immutable LongMemEval release evidence.
type LongMemEvalEvidenceEvaluator struct{}

func NewLongMemEvalEvidenceEvaluator() *LongMemEvalEvidenceEvaluator {
	return &LongMemEvalEvidenceEvaluator{}
}

func (*LongMemEvalEvidenceEvaluator) Build(report LongMemEvalReport, formal bool) (LongMemEvalEvidence, error) {
	if err := validateLongMemEvalEvidenceReport(report, formal); err != nil {
		return LongMemEvalEvidence{}, err
	}
	digest, err := longMemEvalReportDigest(report)
	if err != nil {
		return LongMemEvalEvidence{}, err
	}
	return LongMemEvalEvidence{Version: LongMemEvalEvidenceVersion, ReportSHA256: digest, Report: report}, nil
}

func (*LongMemEvalEvidenceEvaluator) Verify(evidence LongMemEvalEvidence, formal bool) error {
	if evidence.Version != LongMemEvalEvidenceVersion || !validLongMemEvalSHA256(evidence.ReportSHA256) {
		return fmt.Errorf("LongMemEval evidence identity is invalid")
	}
	if err := validateLongMemEvalEvidenceReport(evidence.Report, formal); err != nil {
		return err
	}
	digest, err := longMemEvalReportDigest(evidence.Report)
	if err != nil {
		return err
	}
	if digest != strings.ToLower(evidence.ReportSHA256) {
		return fmt.Errorf("LongMemEval evidence digest does not match its report")
	}
	return nil
}

func (evaluator *LongMemEvalEvidenceEvaluator) Evaluate(evidence LongMemEvalEvidence, formal bool) (LongMemEvalQualityReport, error) {
	if err := evaluator.Verify(evidence, formal); err != nil {
		return LongMemEvalQualityReport{}, err
	}
	if len(evidence.Report.Modes) != 1 {
		return LongMemEvalQualityReport{}, fmt.Errorf("LongMemEval quality evaluation requires exactly one selected retrieval mode")
	}
	mode := evidence.Report.Modes[0]
	report := LongMemEvalQualityReport{Split: evidence.Report.Split, Mode: mode.Mode, ReportSHA256: strings.ToLower(evidence.ReportSHA256), Metrics: mode}
	report.Failures = longMemEvalQualityFailures(mode)
	report.Passed = len(report.Failures) == 0
	return report, nil
}

func validateLongMemEvalEvidenceReport(report LongMemEvalReport, formal bool) error {
	if report.Benchmark != "LongMemEval-S retrieval" || !validLongMemEvalSHA256(report.DatasetSHA256) || report.DatasetBytes <= 0 || report.DatasetCases <= 0 || report.EvaluatedCases <= 0 || report.DurationMillis < 0 || report.StartedAt.IsZero() || report.TopK < 1 || report.TopK > 100 || len(report.Modes) == 0 {
		return fmt.Errorf("LongMemEval report metadata is invalid")
	}
	if report.Split != "all" && report.Split != "development" && report.Split != "holdout" {
		return fmt.Errorf("LongMemEval report split is invalid")
	}
	if report.SkippedAbstention < 0 || report.SkippedSplit < 0 || report.DatasetCases < report.SkippedAbstention+report.SkippedSplit+report.EvaluatedCases {
		return fmt.Errorf("LongMemEval report case counts are invalid")
	}
	seenModes := make(map[string]bool, len(report.Modes))
	for index := range report.Modes {
		mode := report.Modes[index]
		if strings.TrimSpace(mode.Mode) == "" || seenModes[mode.Mode] || mode.Cases != report.EvaluatedCases || strings.TrimSpace(mode.Description) == "" {
			return fmt.Errorf("LongMemEval mode %d identity or case count is invalid", index)
		}
		seenModes[mode.Mode] = true
		if err := validateLongMemEvalModeMetrics(mode); err != nil {
			return fmt.Errorf("LongMemEval mode %s: %w", mode.Mode, err)
		}
	}
	if formal {
		return validateFormalLongMemEvalReport(report, seenModes)
	}
	return nil
}

func validateLongMemEvalModeMetrics(mode LongMemEvalModeReport) error {
	values := []float64{
		mode.NonEmptySelectionRate, mode.CandidateRecallAny, mode.CandidateRecallAll,
		mode.AverageCandidates, mode.AverageSelectedItems, mode.AverageSelectedBytes,
		mode.LatencyP50Millis, mode.LatencyP95Millis,
	}
	for _, value := range values {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
			return fmt.Errorf("metrics contain a negative or non-finite value")
		}
	}
	if mode.NonEmptySelectionRate > 1 || mode.CandidateRecallAny > 1 || mode.CandidateRecallAll > 1 || mode.LatencyP95Millis < mode.LatencyP50Millis {
		return fmt.Errorf("rates or latency percentiles are invalid")
	}
	if len(mode.Metrics) == 0 || len(mode.ByQuestionType) == 0 {
		return fmt.Errorf("retrieval metrics are empty")
	}
	for name, score := range mode.Metrics {
		if strings.TrimSpace(name) == "" || !validLongMemEvalRetrievalScore(score) {
			return fmt.Errorf("retrieval score %q is invalid", name)
		}
	}
	for name, score := range mode.ByQuestionType {
		if strings.TrimSpace(name) == "" || !validLongMemEvalRetrievalScore(score) {
			return fmt.Errorf("question-type score %q is invalid", name)
		}
	}
	return nil
}

func validLongMemEvalRetrievalScore(score LongMemEvalRetrievalScore) bool {
	for _, value := range []float64{score.RecallAny, score.RecallAll, score.EvidenceRecall, score.Precision, score.MRR, score.NDCG} {
		if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
			return false
		}
	}
	return true
}

func validateFormalLongMemEvalReport(report LongMemEvalReport, modes map[string]bool) error {
	if report.Split != "development" && report.Split != "holdout" {
		return fmt.Errorf("formal LongMemEval evidence must use a development or holdout split")
	}
	if !strings.EqualFold(report.DatasetSHA256, LongMemEvalOfficialSHA256) || !report.Integrity.DatasetHashVerified {
		return fmt.Errorf("formal LongMemEval evidence must bind the verified official dataset")
	}
	// With no evaluation limit, every non-abstention case in the requested
	// split is either evaluated or accounted for by the opposite split.
	if report.DatasetCases != report.SkippedAbstention+report.SkippedSplit+report.EvaluatedCases || len(report.Cases) != report.EvaluatedCases {
		return fmt.Errorf("formal LongMemEval evidence must contain the full split and every case result")
	}
	if report.Integrity.AlgorithmVersion != longMemEvalAlgorithmVersion || !report.Integrity.EnvironmentClean || !validLongMemEvalSHA256(report.Integrity.ExecutableSHA256) {
		return fmt.Errorf("formal LongMemEval executable or algorithm identity is invalid")
	}
	if !report.Integrity.ModelAPIsUsed || !validLongMemEvalSHA256(report.Integrity.SemanticCacheSHA256) || strings.TrimSpace(report.Integrity.EmbeddingModel) == "" || strings.TrimSpace(report.Integrity.EmbeddingRevision) == "" {
		return fmt.Errorf("formal LongMemEval embedding or reranker identity is incomplete")
	}
	if !validLongMemEvalSHA256(report.Integrity.QueryRewriteCacheSHA256) || strings.TrimSpace(report.Integrity.QueryRewriteModel) == "" || strings.TrimSpace(report.Integrity.QueryRewriteRevision) == "" || strings.TrimSpace(report.Integrity.QueryRewriteMode) == "" {
		return fmt.Errorf("formal LongMemEval query-rewrite identity is incomplete")
	}
	for _, digest := range report.Integrity.SourceCacheSHA256 {
		if !validLongMemEvalSHA256(digest) {
			return fmt.Errorf("formal LongMemEval source cache digest is invalid")
		}
	}
	if len(report.Integrity.SourceCacheSHA256) == 0 || !slices.Contains(report.Integrity.RetrievalInputs, "pinned_query_rerank_cache") {
		return fmt.Errorf("formal LongMemEval reranker source evidence is incomplete")
	}
	expectedDropped := []string{"answer", "answer_session_ids", "has_answer", "question_id", "question_type"}
	if !slices.Equal(report.Integrity.GoldFieldsDropped, expectedDropped) {
		return fmt.Errorf("formal LongMemEval gold isolation is invalid")
	}
	if len(modes) != 1 || !modes[LongMemEvalModeHybridSemantic] && !modes[LongMemEvalModeRRFSemantic] && !modes[LongMemEvalModePrecisionCoverage] {
		return fmt.Errorf("formal LongMemEval evidence has no model-backed retrieval mode")
	}
	seenCases := make(map[string]bool, len(report.Cases))
	for index := range report.Cases {
		result := report.Cases[index]
		if strings.TrimSpace(result.QuestionID) == "" || strings.TrimSpace(result.QuestionType) == "" || seenCases[result.QuestionID] || len(result.AnswerSessionIDs) == 0 || len(result.Modes) != len(report.Modes) {
			return fmt.Errorf("formal LongMemEval case %d is incomplete or duplicated", index)
		}
		seenCases[result.QuestionID] = true
		for mode := range modes {
			outcome, ok := result.Modes[mode]
			if !ok || outcome.CandidateSessionCount < len(outcome.SelectedSessionIDs) || outcome.SelectedItemCount < len(outcome.SelectedSessionIDs) || outcome.SelectedBytes < 0 || outcome.LatencyMicros < 0 {
				return fmt.Errorf("formal LongMemEval case %s mode %s is invalid", result.QuestionID, mode)
			}
		}
	}
	return nil
}

func longMemEvalQualityFailures(mode LongMemEvalModeReport) []string {
	failures := []string{}
	if mode.NonEmptySelectionRate < 0.95 {
		failures = append(failures, "Memory non-empty selection rate must be at least 0.95")
	}
	if mode.CandidateRecallAny < 0.85 || mode.CandidateRecallAll < 0.85 {
		failures = append(failures, "Memory candidate recall must be at least 0.85")
	}
	top, ok := mode.Metrics["@10"]
	if !ok {
		failures = append(failures, "Memory retrieval report is missing @10 metrics")
	} else {
		if top.RecallAny < 0.85 || top.RecallAll < 0.85 || top.EvidenceRecall < 0.85 {
			failures = append(failures, "Memory retrieval recall at 10 must be at least 0.85")
		}
		if top.MRR < 0.80 {
			failures = append(failures, "Memory mean reciprocal rank at 10 must be at least 0.80")
		}
		if top.NDCG < 0.85 {
			failures = append(failures, "Memory NDCG at 10 must be at least 0.85")
		}
	}
	first, ok := mode.Metrics["@1"]
	if !ok || first.Precision < 0.75 {
		failures = append(failures, "Memory precision at 1 must be at least 0.75")
	}
	return failures
}

func longMemEvalReportDigest(report LongMemEvalReport) (string, error) {
	raw, err := json.Marshal(report)
	if err != nil {
		return "", fmt.Errorf("encode LongMemEval report: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
