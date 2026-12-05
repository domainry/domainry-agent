package memoryeval

import (
	"strings"
	"testing"
	"time"
)

func TestLongMemEvalEvidenceBindsFormalReport(t *testing.T) {
	evaluator := NewLongMemEvalEvidenceEvaluator()
	evidence, err := evaluator.Build(validFormalLongMemEvalReport(), true)
	if err != nil {
		t.Fatal(err)
	}
	if !validLongMemEvalSHA256(evidence.ReportSHA256) {
		t.Fatalf("report digest=%q", evidence.ReportSHA256)
	}
	if err = evaluator.Verify(evidence, true); err != nil {
		t.Fatal(err)
	}
	quality, err := evaluator.Evaluate(evidence, true)
	if err != nil || !quality.Passed || quality.Mode != LongMemEvalModePrecisionCoverage {
		t.Fatalf("quality=%+v err=%v", quality, err)
	}
	evidence.Report.Cases[0].Modes[LongMemEvalModePrecisionCoverage] = LongMemEvalCaseModeResult{
		CandidateSessionCount: 1, SelectedSessionIDs: []string{"answer"}, SelectedItemCount: 1, SelectedBytes: 2, LatencyMicros: 1,
	}
	if err = evaluator.Verify(evidence, true); err == nil || !strings.Contains(err.Error(), "digest") {
		t.Fatalf("tampered report error=%v", err)
	}
}

func TestLongMemEvalFormalEvidenceRequiresFrozenModelInputs(t *testing.T) {
	evaluator := NewLongMemEvalEvidenceEvaluator()
	report := validFormalLongMemEvalReport()
	report.Integrity.QueryRewriteCacheSHA256 = ""
	if _, err := evaluator.Build(report, true); err == nil || !strings.Contains(err.Error(), "query-rewrite") {
		t.Fatalf("missing query-rewrite error=%v", err)
	}
	report = validFormalLongMemEvalReport()
	report.Cases = nil
	if _, err := evaluator.Build(report, true); err == nil || !strings.Contains(err.Error(), "every case") {
		t.Fatalf("missing case evidence error=%v", err)
	}
	report = validFormalLongMemEvalReport()
	report.Split = "all"
	if _, err := evaluator.Build(report, true); err == nil || !strings.Contains(err.Error(), "development or holdout") {
		t.Fatalf("all-split error=%v", err)
	}
}

func TestLongMemEvalQualitySeparatesRuntimeHitFromQualityRecall(t *testing.T) {
	report := validFormalLongMemEvalReport()
	mode := report.Modes[0]
	mode.NonEmptySelectionRate = 1
	mode.Metrics["@10"] = LongMemEvalRetrievalScore{RecallAny: .2, RecallAll: .1, EvidenceRecall: .1, Precision: 1, MRR: .2, NDCG: .2}
	report.Modes[0] = mode
	evaluator := NewLongMemEvalEvidenceEvaluator()
	evidence, err := evaluator.Build(report, true)
	if err != nil {
		t.Fatal(err)
	}
	quality, err := evaluator.Evaluate(evidence, true)
	if err != nil {
		t.Fatal(err)
	}
	if quality.Passed || len(quality.Failures) == 0 || quality.Metrics.NonEmptySelectionRate != 1 {
		t.Fatalf("a non-empty but irrelevant selection was accepted: %+v", quality)
	}
}

func validFormalLongMemEvalReport() LongMemEvalReport {
	hash := strings.Repeat("a", 64)
	score := LongMemEvalRetrievalScore{RecallAny: 1, RecallAll: 1, EvidenceRecall: 1, Precision: 1, MRR: 1, NDCG: 1}
	mode := LongMemEvalModeReport{
		Mode: LongMemEvalModePrecisionCoverage, Description: "pinned production retrieval", Cases: 1,
		NonEmptySelectionRate: 1, CandidateRecallAny: 1, CandidateRecallAll: 1,
		AverageCandidates: 1, AverageSelectedItems: 1, AverageSelectedBytes: 64,
		LatencyP50Millis: 1, LatencyP95Millis: 2,
		Metrics: map[string]LongMemEvalRetrievalScore{"@1": score, "@10": score}, ByQuestionType: map[string]LongMemEvalRetrievalScore{"single-session-user": score},
	}
	return LongMemEvalReport{
		Benchmark: "LongMemEval-S retrieval", DatasetSource: "official", DatasetSHA256: LongMemEvalOfficialSHA256,
		DatasetBytes: 1, DatasetCases: 1, EvaluatedCases: 1, Split: "development", TopK: 10,
		Modes: []LongMemEvalModeReport{mode}, StartedAt: time.Unix(1, 0).UTC(), DurationMillis: 1,
		ReproducibilityNote: "test",
		Integrity: LongMemEvalIntegrity{
			DatasetHashVerified: true, GoldInputIsolation: "typed retrieval input", ModelAPIsUsed: true,
			RetrievalInputs: []string{"question", "pinned_query_rerank_cache"}, SemanticCacheSHA256: hash,
			EmbeddingModel: "embedding+reranker", EmbeddingRevision: "revision", SourceCacheSHA256: []string{hash},
			QueryRewriteCacheSHA256: hash, QueryRewriteModel: "rewrite-model", QueryRewriteRevision: "revision", QueryRewriteMode: "frozen",
			GoldFieldsDropped: []string{"answer", "answer_session_ids", "has_answer", "question_id", "question_type"},
			AlgorithmVersion:  longMemEvalAlgorithmVersion, ExecutableSHA256: hash, EnvironmentClean: true,
		},
		Cases: []LongMemEvalCaseResult{{
			QuestionID: "question", QuestionType: "single-session-user", AnswerSessionIDs: []string{"answer"},
			Modes: map[string]LongMemEvalCaseModeResult{LongMemEvalModePrecisionCoverage: {
				CandidateSessionCount: 1, SelectedSessionIDs: []string{"answer"}, SelectedItemCount: 1, SelectedBytes: 1, LatencyMicros: 1,
			}},
		}},
	}
}
