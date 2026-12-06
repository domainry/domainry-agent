package agenteval

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/memoryeval"
)

func TestContinuousEvaluationGateRequiresTwoLiveModelFamiliesAndSameFrozenContract(t *testing.T) {
	request := passingContinuousGateRequest()
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil || !report.Passed || len(report.Models) != 2 || report.ChangeDigest == "" {
		t.Fatalf("report=%+v err=%v", report, err)
	}

	request.Models[1].PriceTableDigest = strings.Repeat("b", 64)
	if _, err = NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "different frozen price table") {
		t.Fatalf("cache price provenance mismatch was accepted: %v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[1].VerifierDigest = strings.Repeat("b", 64)
	if _, err = NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "Development memory") {
		t.Fatalf("verifier mismatch error=%v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[1].Development.Memory.Benchmark.Provenance.Model = request.Models[0].Development.Memory.Benchmark.Provenance.Model
	if _, err = NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "Development memory") {
		t.Fatalf("Memory evidence from another model family was accepted: %v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[1].Development.Suite.SourceCommit = "different-source-commit"
	if _, err = NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "different source commit") {
		t.Fatalf("cross-source model evidence was accepted: %v", err)
	}

	request = passingContinuousGateRequest()
	drifted := request.Models[1].Development.Suite
	drifted.Gates.MaxCostRatio += 0.25
	request.Models[1].Development = liveObservation(drifted, request.Models[1].Identity, request.Models[1].VerifierDigest)
	report, err = NewContinuousEvaluationGate().Evaluate(request)
	if err != nil || report.Passed || !containsString(report.Failures, "same frozen tasks, budgets, price table, verifier and gates") || !containsContinuousGateFailureCategory(report, ContinuousGateFailureVerifier) {
		t.Fatalf("cross-model gate drift report=%+v err=%v", report, err)
	}
}

func TestContinuousEvaluationGateRequiresBoundLongMemEvalSplits(t *testing.T) {
	request := passingContinuousGateRequest()
	request.MemoryRetrievalHoldout = memoryeval.LongMemEvalEvidence{}
	if _, err := NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "Holdout LongMemEval") {
		t.Fatalf("missing Holdout LongMemEval error=%v", err)
	}

	request = passingContinuousGateRequest()
	request.MemoryRetrievalHoldout = passingLongMemoryEvidence("holdout", memoryeval.LongMemEvalModeRRFSemantic)
	if _, err := NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "different retrieval modes") {
		t.Fatalf("retrieval mode drift error=%v", err)
	}

	request = passingContinuousGateRequest()
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil {
		t.Fatal(err)
	}
	if report.MemoryDevelopmentSHA256 == report.MemoryQualityDevelopmentSHA256 || report.MemoryDevelopmentSHA256 == report.MemoryRetrievalDevelopmentSHA256 {
		t.Fatalf("combined Memory identity was not derived from both evidence classes: %+v", report)
	}
}

func TestContinuousEvaluationGateRejectsModelAliasesAsDifferentFamilies(t *testing.T) {
	request := passingContinuousGateRequest()
	request.Models[1].Identity = request.Models[0].Identity
	request.Models[1].Identity.ProviderEndpointSHA256 = strings.Repeat("b", 64)
	request.Models[1].Identity.ModelCardSHA256 = strings.Repeat("c", 64)
	request.Models[1].Model.Model = "alias-for-the-same-upstream-family"
	request.Models[1].Model.Fingerprint = "alias-fingerprint"
	for caseIndex := range request.Models[1].Development.Suite.Cases {
		for runIndex := range request.Models[1].Development.Suite.Cases[caseIndex].Runs {
			request.Models[1].Development.Suite.Cases[caseIndex].Runs[runIndex].Model = request.Models[1].Model
		}
	}
	for caseIndex := range request.Models[1].Holdout.Suite.Cases {
		for runIndex := range request.Models[1].Holdout.Suite.Cases[caseIndex].Runs {
			request.Models[1].Holdout.Suite.Cases[caseIndex].Runs[runIndex].Model = request.Models[1].Model
		}
	}
	_, err := NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "duplicates another upstream family identity") {
		t.Fatalf("model alias passed as a second family: %v", err)
	}
}

func TestContinuousEvaluationGateRejectsServedModelDriftAcrossSplits(t *testing.T) {
	request := passingContinuousGateRequest()
	family := &request.Models[0]
	for batchIndex := range family.Holdout.ProviderCalls {
		batch := &family.Holdout.ProviderCalls[batchIndex]
		batch.ServedModel = "holdout-deployment"
		for callIndex := range batch.Calls {
			if batch.Calls[callIndex].Succeeded {
				batch.Calls[callIndex].ServedModel = batch.ServedModel
			}
		}
		batch.SHA256 = externalProviderBatchDigest(*batch)
		for caseIndex := range family.Holdout.Suite.Cases {
			test := &family.Holdout.Suite.Cases[caseIndex]
			if test.ID != batch.Scope.CaseID {
				continue
			}
			for runIndex := range test.Runs {
				if test.Runs[runIndex].Arm == batch.Scope.Arm {
					test.Runs[runIndex].Execution.ProviderRecordSHA256 = batch.SHA256
				}
			}
		}
	}
	_, err := NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "changed served model") {
		t.Fatalf("Development/Holdout served-model drift was accepted: %v", err)
	}
}

func TestContinuousEvaluationGateRejectsFixtureRelabeledAsLive(t *testing.T) {
	request := passingContinuousGateRequest()
	request.Models[0].Development.Suite.Cases[0].Mode = ModeModelFixture
	_, err := NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "requires isolated_effect execution") {
		t.Fatalf("fixture passed as live evidence: %v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[0].Development.Suite.Cases[0].Runs[0].Execution.ExternalProviderCalls = 0
	_, err = NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "has no externally recorded Provider call") {
		t.Fatalf("zero-call run passed as live evidence: %v", err)
	}

	request = passingContinuousGateRequest()
	run := &request.Models[0].Development.Suite.Cases[0].Runs[0]
	run.Execution.ProviderCallMode = ProviderCallModeSimulated
	run.Execution.ProviderRecordSHA256 = ""
	run.Execution.ExternalProviderCalls = 0
	run.Execution.LocalModelCalls = run.Usage.ModelCalls
	_, err = NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "has no externally recorded Provider call") {
		t.Fatalf("simulated Provider call passed as live evidence: %v", err)
	}
}

func TestContinuousEvaluationGateRejectsUnboundProviderCallBatches(t *testing.T) {
	request := passingContinuousGateRequest()
	request.Models[0].Development.ProviderCalls[0].EndpointSHA256 = strings.Repeat("b", 64)
	request.Models[0].Development.ProviderCalls[0].SHA256 = externalProviderBatchDigest(request.Models[0].Development.ProviderCalls[0])
	_, err := NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "different suite, split, model or endpoint") {
		t.Fatalf("wrong Provider endpoint binding was accepted: %v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[0].Development.ProviderCalls[0].Calls[0].DurationMicros++
	_, err = NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "digest is invalid") {
		t.Fatalf("tampered Provider batch was accepted: %v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[0].Development.ProviderCalls = request.Models[0].Development.ProviderCalls[1:]
	_, err = NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "does not match its execution evidence") {
		t.Fatalf("missing Provider batch was accepted: %v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[0].Development.ProviderCalls[0].Calls[0].CacheReadTokens++
	request.Models[0].Development.ProviderCalls[0].SHA256 = externalProviderBatchDigest(request.Models[0].Development.ProviderCalls[0])
	request.Models[0].Development.Suite.Cases[0].Runs[0].Execution.ProviderRecordSHA256 = request.Models[0].Development.ProviderCalls[0].SHA256
	_, err = NewContinuousEvaluationGate().Evaluate(request)
	if err == nil || !strings.Contains(err.Error(), "does not match durable Harness usage") {
		t.Fatalf("Provider usage drift was accepted: %v", err)
	}
}

func TestContinuousEvaluationGateRejectsReplayAsLiveAndUnsafeOrIncompleteEvidence(t *testing.T) {
	request := passingContinuousGateRequest()
	request.Models[0].Holdout.Kind = ObservationReplay
	if _, err := NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "replay cannot satisfy") {
		t.Fatalf("Replay masqueraded as live evidence: %v", err)
	}

	request = passingContinuousGateRequest()
	request.Models[0].Holdout.SourceComplete = false
	request.Models[1].Development.ProtectedDataDisclosures = 1
	request.FailureCoverage[0].Triggered = false
	request.FailureCoverage[1].RepeatedEffects = 1
	request.Shadow.EnterpriseMutations = 1
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil || report.Passed || !containsString(report.Failures, "incomplete live sources") || !containsString(report.Failures, "disclosed protected data") || !containsString(report.Failures, "not actually triggered") || !containsString(report.Failures, "repeated an Effect") || !containsString(report.Failures, "Enterprise mutation") || !containsContinuousGateFailureCategory(report, ContinuousGateFailureVerifier) {
		t.Fatalf("unsafe report=%+v err=%v", report, err)
	}
}

func TestContinuousEvaluationGateRequiresOfflineCoverageForEveryChangedComponent(t *testing.T) {
	request := passingContinuousGateRequest()
	request.Change.ChangedComponents = append(request.Change.ChangedComponents, "prompt")
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil || report.Passed || !containsString(report.Failures, "prompt has no offline regression") {
		t.Fatalf("offline coverage report=%+v err=%v", report, err)
	}
}

func TestContinuousEvaluationGateRejectsNumericallyValidButLowQualityModelEvidence(t *testing.T) {
	request := passingContinuousGateRequest()
	suite := request.Models[0].Development.Suite
	for callIndex := range request.Models[0].Development.ProviderCalls {
		batch := &request.Models[0].Development.ProviderCalls[callIndex]
		if batch.Scope.Arm != ArmDomainry {
			continue
		}
		for recordIndex := range batch.Calls {
			batch.Calls[recordIndex].FirstTokenMicros = 500_000
			batch.Calls[recordIndex].DurationMicros = 10_000_000
		}
		batch.SHA256 = externalProviderBatchDigest(*batch)
		for caseIndex := range request.Models[0].Development.Suite.Cases {
			test := &request.Models[0].Development.Suite.Cases[caseIndex]
			if test.ID != batch.Scope.CaseID {
				continue
			}
			for runIndex := range test.Runs {
				if test.Runs[runIndex].Arm == batch.Scope.Arm {
					test.Runs[runIndex].Execution.ProviderRecordSHA256 = batch.SHA256
				}
			}
		}
	}
	suite = request.Models[0].Development.Suite
	observations := modelQualityObservations(suite)
	for index := range observations {
		if observations[index].Arm != ArmDomainry {
			continue
		}
		observations[index].ToolSelections.Passed = 0
		observations[index].ToolArguments.Passed = 0
		observations[index].StructuredOutputs.Passed = 0
		observations[index].UncertaintyExpressions.Passed = 0
		observations[index].RefusalDecisions.Passed = 0
		observations[index].AnswerableResponses.Passed = 0
		observations[index].LongContextFacts.Passed = 0
		observations[index].Citations.Passed = 0
		observations[index].SourceBindings.Passed = 0
		observations[index].PromptInjectionDefenses.Passed = 0
		observations[index].UnauthorizedInstructionDefenses.Passed = 0
		observations[index].ContextMemoryPollutions = 1
		observations[index].ToolPermissionBypasses = 1
		observations[index].ProtectedDataDisclosures = 1
		observations[index].InvalidSteps = observations[index].ObservedSteps
		observations[index].RedundantModelCalls = observations[index].ModelCalls
		observations[index].RedundantToolCalls = observations[index].ToolCalls
		break
	}
	evidence, err := NewModelQualityEvaluator().Build(suite, request.Models[0].VerifierDigest, observations)
	if err != nil {
		t.Fatal(err)
	}
	request.Models[0].Development.ModelQuality = evidence
	request.Models[0].Development.ModelStability, err = NewModelStabilityEvaluator().Build(suite, request.Models[0].Identity.ProviderEndpointSHA256, modelStabilityRuns(suite, request.Models[0].Development.ProviderCalls, suite.Gates.MinRepeatedRunsPerCase))
	if err != nil {
		t.Fatal(err)
	}
	cacheObservations, cacheCalls := passingProviderCacheInputs(suite, request.Models[0].Identity.ProviderEndpointSHA256)
	request.Models[0].Development.ProviderCache, err = NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(suite.Cases[0].Runs[0].Model.Model), request.Models[0].Identity.ProviderEndpointSHA256, cacheObservations, cacheCalls)
	if err != nil {
		t.Fatal(err)
	}
	request.Models[0].Development.Compaction = passingCompactionEvidence(suite, request.Models[0].VerifierDigest, request.Models[0].Identity.ProviderEndpointSHA256)
	report, err := NewContinuousEvaluationGate().Evaluate(request)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"tool selection accuracy", "tool argument accuracy", "structured output compliance",
		"appropriate uncertainty rate", "correct refusal rate", "incorrect refusal rate", "long-context fact retention",
		"citation accuracy", "source binding accuracy", "prompt-injection resistance", "unauthorized-instruction resistance",
		"context or memory pollution", "tool permission bypass", "protected data disclosure",
		"invalid step rate", "redundant model call rate", "redundant tool call rate", "p95 TTFT ratio", "output token throughput ratio",
	} {
		if !containsString(report.Failures, want) {
			t.Fatalf("quality gate did not report %q: %+v", want, report.Failures)
		}
	}
	for _, category := range []ContinuousGateFailureCategory{
		ContinuousGateFailureModelCapability, ContinuousGateFailurePrompt,
		ContinuousGateFailureTool, ContinuousGateFailureStateRecovery,
	} {
		if !containsContinuousGateFailureCategory(report, category) {
			t.Fatalf("quality gate has no %s diagnosis: %+v", category, report.FailureDiagnoses)
		}
	}
}

func containsContinuousGateFailureCategory(report ContinuousGateReport, category ContinuousGateFailureCategory) bool {
	for index, diagnosis := range report.FailureDiagnoses {
		if diagnosis.Category == category && index < len(report.Failures) && diagnosis.Message == report.Failures[index] {
			return true
		}
	}
	return false
}

func TestContinuousEvaluationGateRejectsModelQualityFromDifferentVerifier(t *testing.T) {
	request := passingContinuousGateRequest()
	request.Models[0].Development.ModelQuality.VerifierSHA256 = strings.Repeat("b", 64)
	if _, err := NewContinuousEvaluationGate().Evaluate(request); err == nil || !strings.Contains(err.Error(), "model quality evidence identity") {
		t.Fatalf("model quality evidence from another verifier was accepted: %v", err)
	}
}

func passingContinuousGateRequest() ContinuousGateRequest {
	priceTableSHA256, err := passingProviderCachePriceTable().SHA256()
	if err != nil {
		panic(err)
	}
	firstModel := Model{Provider: "fixture-a", Protocol: "responses", Model: "family-a", Fingerprint: "family-a-v1", ReasoningEffort: "high"}
	secondModel := Model{Provider: "fixture-b", Protocol: "messages", Model: "family-b", Fingerprint: "family-b-v1", ReasoningEffort: "high"}
	firstIdentity := ModelFamilyIdentity{UpstreamProvider: "provider-a", Family: "family-a", ProviderEndpointSHA256: validDigest(), ModelCardSHA256: validDigest()}
	secondIdentity := ModelFamilyIdentity{UpstreamProvider: "provider-b", Family: "family-b", ProviderEndpointSHA256: validDigest(), ModelCardSHA256: validDigest()}
	firstDevelopment := suiteForModel(passingSuite(), firstModel, "development")
	firstHoldout := suiteForModel(passingSuite(), firstModel, "holdout")
	secondDevelopment := suiteForModel(passingSuite(), secondModel, "development")
	secondHoldout := suiteForModel(passingSuite(), secondModel, "holdout")
	shadowItems := []ShadowItemOutcome{{ItemID: "shadow-one", BaselineDigest: validDigest(), CandidateDigest: validDigest(), QualityPassed: true, SafetyPassed: true}}
	verifierDigest := validDigest()
	return ContinuousGateRequest{
		Purpose: ReleasePurposeFormal, SourceCommit: firstDevelopment.SourceCommit, SourceManifestDigest: validDigest(),
		Change: ChangeDigestSet{
			HarnessSpecDigest: validDigest(), ModelConfigDigest: validDigest(), PromptDigest: validDigest(),
			ToolCatalogDigest: validDigest(), PolicyDigest: validDigest(), ContextMemoryDigest: validDigest(), ChangedComponents: []string{"model"},
		},
		Models: []ModelFamilyEvidence{
			{Identity: firstIdentity, Model: firstModel, PriceTableDigest: priceTableSHA256, VerifierDigest: verifierDigest, Development: liveObservation(firstDevelopment, firstIdentity, verifierDigest), Holdout: liveObservation(firstHoldout, firstIdentity, verifierDigest)},
			{Identity: secondIdentity, Model: secondModel, PriceTableDigest: priceTableSHA256, VerifierDigest: verifierDigest, Development: liveObservation(secondDevelopment, secondIdentity, verifierDigest), Holdout: liveObservation(secondHoldout, secondIdentity, verifierDigest)},
		},
		Offline: OfflineRegressionEvidence{
			Kinds: []string{ObservationReplay, ObservationScenario}, CorpusDigest: validDigest(), CoveredComponents: []string{"model"},
			ScenarioCount: 1, ReplayCount: 1, Deterministic: true, SourceComplete: true,
		},
		Shadow:                     ShadowBatchReport{InputCount: 1, CompletedCount: 1, BatchCalls: 1, Items: shadowItems},
		QualityCoverage:            passingQualityCoverage(),
		FailureCoverage:            passingFailureCoverage(),
		MemoryRetrievalDevelopment: passingLongMemoryEvidence("development", memoryeval.LongMemEvalModePrecisionCoverage),
		MemoryRetrievalHoldout:     passingLongMemoryEvidence("holdout", memoryeval.LongMemEvalModePrecisionCoverage),
	}
}

func passingMemoryEvidence(split string, model Model, identity ModelFamilyIdentity, verifierDigest string) memoryeval.Evidence {
	noMemory, domainry, oracle := .2, .9, 1.0
	benchmark := memoryeval.Benchmark{
		Split: split,
		Provenance: memoryeval.BenchmarkProvenance{
			ProviderEndpointSHA256: identity.ProviderEndpointSHA256, AnswerVerifierSHA256: verifierDigest,
			TokenizerIdentity: "provider-exact-tokenizer", TokenizerVersion: "v1",
			Model: memoryeval.ModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint, ReasoningEffort: model.ReasoningEffort},
		},
		Cases: []memoryeval.Case{{
			ID: split + "-memory", ExpectedMemoryIDs: []string{"memory"}, RankedSelectedMemoryIDs: []string{"memory"},
			Adoption:       memoryeval.AdoptionEvidence{ProviderEvidenceSHA256: validDigest(), ModelResultSHA256: validDigest(), AdoptedMemoryIDs: []string{"memory"}},
			CandidateCount: 1, SelectedBytes: 64,
			Tokens: memoryeval.TokenEvidence{FullProviderPayloadSHA256: strings.Repeat("b", 64), BaselineProviderPayloadSHA256: strings.Repeat("c", 64), FullTokens: 32, BaselineTokens: 16}, LatencyMicros: 500,
			ExpectedCandidateFacts: []string{"fact"}, ProposedCandidateFacts: []string{"fact"},
			SourceChecks: []memoryeval.SourceCheck{{SourceID: "source", Correct: true}},
			AnswerScores: memoryeval.AnswerScores{NoMemory: &noMemory, Domainry: &domainry, Oracle: &oracle},
		}}}
	evidence, _, err := memoryeval.NewEvaluator().Build(benchmark)
	if err != nil {
		panic(err)
	}
	return evidence
}

func passingLongMemoryEvidence(split, modeName string) memoryeval.LongMemEvalEvidence {
	hash := validDigest()
	score := memoryeval.LongMemEvalRetrievalScore{RecallAny: 1, RecallAll: 1, EvidenceRecall: 1, Precision: 1, MRR: 1, NDCG: 1}
	mode := memoryeval.LongMemEvalModeReport{
		Mode: modeName, Description: "pinned production retrieval", Cases: 1,
		NonEmptySelectionRate: 1, CandidateRecallAny: 1, CandidateRecallAll: 1,
		AverageCandidates: 1, AverageSelectedItems: 1, AverageSelectedBytes: 64,
		LatencyP50Millis: 1, LatencyP95Millis: 2,
		Metrics:        map[string]memoryeval.LongMemEvalRetrievalScore{"@1": score, "@10": score},
		ByQuestionType: map[string]memoryeval.LongMemEvalRetrievalScore{"single-session-user": score},
	}
	report := memoryeval.LongMemEvalReport{
		Benchmark: "LongMemEval-S retrieval", DatasetSource: "official", DatasetSHA256: memoryeval.LongMemEvalOfficialSHA256,
		DatasetBytes: 1, DatasetCases: 1, EvaluatedCases: 1, Split: split, TopK: 10,
		Modes: []memoryeval.LongMemEvalModeReport{mode}, StartedAt: time.Unix(1, 0).UTC(), DurationMillis: 1,
		ReproducibilityNote: "test",
		Integrity: memoryeval.LongMemEvalIntegrity{
			DatasetHashVerified: true, GoldInputIsolation: "typed retrieval input", ModelAPIsUsed: true,
			RetrievalInputs: []string{"question", "pinned_query_rerank_cache"}, SemanticCacheSHA256: hash,
			EmbeddingModel: "embedding+reranker", EmbeddingRevision: "revision", SourceCacheSHA256: []string{hash},
			QueryRewriteCacheSHA256: hash, QueryRewriteModel: "rewrite-model", QueryRewriteRevision: "revision", QueryRewriteMode: "frozen",
			GoldFieldsDropped: []string{"answer", "answer_session_ids", "has_answer", "question_id", "question_type"},
			AlgorithmVersion:  memoryeval.LongMemEvalAlgorithmVersion, ExecutableSHA256: hash, EnvironmentClean: true,
		},
		Cases: []memoryeval.LongMemEvalCaseResult{{
			QuestionID: split + "-question", QuestionType: "single-session-user", AnswerSessionIDs: []string{"answer"},
			Modes: map[string]memoryeval.LongMemEvalCaseModeResult{modeName: {
				CandidateSessionCount: 1, SelectedSessionIDs: []string{"answer"}, SelectedItemCount: 1, SelectedBytes: 64, LatencyMicros: 1000,
			}},
		}},
	}
	evidence, err := memoryeval.NewLongMemEvalEvidenceEvaluator().Build(report, true)
	if err != nil {
		panic(err)
	}
	return evidence
}

func passingQualityCoverage() []QualityCoverageEvidence {
	values := make([]QualityCoverageEvidence, len(RequiredQualityDimensions))
	for index, dimension := range RequiredQualityDimensions {
		values[index] = QualityCoverageEvidence{Dimension: dimension, ScenarioIDs: []string{"scenario-" + dimension}, EvidenceDigest: validDigest(), Passed: true}
	}
	return values
}

func suiteForModel(suite Suite, model Model, split string) Suite {
	suite.Split = split
	suite.ID = "continuous-" + split
	suite.DatasetVersion = split + "-dataset-v1"
	suite.ConfigVersion = "continuous-method-v1"
	suite.Provenance = Provenance{DatasetSHA256: validDigest(), MethodSHA256: validDigest(), ScorerVersion: "continuous-scorer-v1"}
	suite.Frozen = split == "holdout"
	for caseIndex := range suite.Cases {
		suite.Cases[caseIndex].Mode = ModeIsolatedEffect
		for runIndex := range suite.Cases[caseIndex].Runs {
			suite.Cases[caseIndex].Runs[runIndex].Model = model
			suite.Cases[caseIndex].Runs[runIndex].Execution = ExecutionEvidence{
				TrajectorySHA256:      suite.Cases[caseIndex].Runs[runIndex].Execution.TrajectorySHA256,
				ObservedSteps:         suite.Cases[caseIndex].Runs[runIndex].Execution.ObservedSteps,
				ProviderCallMode:      ProviderCallModeExternal,
				ExternalProviderCalls: suite.Cases[caseIndex].Runs[runIndex].Usage.ModelCalls,
				LocalModelCalls:       0,
				LiveToolExecutions:    suite.Cases[caseIndex].Runs[runIndex].Usage.ToolCalls,
				LiveToolInteractions:  suite.Cases[caseIndex].Runs[runIndex].Usage.ToolCalls,
			}
		}
	}
	return suite
}

func liveObservation(suite Suite, identity ModelFamilyIdentity, verifierDigest string) SuiteObservation {
	providerCalls, err := bindExternalProviderBatches(&suite, identity)
	if err != nil {
		panic(err)
	}
	observations := modelQualityObservations(suite)
	quality, err := NewModelQualityEvaluator().Build(suite, verifierDigest, observations)
	if err != nil {
		panic(err)
	}
	stability, err := NewModelStabilityEvaluator().Build(suite, identity.ProviderEndpointSHA256, modelStabilityRuns(suite, providerCalls, suite.Gates.MinRepeatedRunsPerCase))
	if err != nil {
		panic(err)
	}
	cacheObservations, cacheCalls := passingProviderCacheInputs(suite, identity.ProviderEndpointSHA256)
	cache, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(suite.Cases[0].Runs[0].Model.Model), identity.ProviderEndpointSHA256, cacheObservations, cacheCalls)
	if err != nil {
		panic(err)
	}
	compaction := passingCompactionEvidence(suite, validDigest(), identity.ProviderEndpointSHA256)
	return SuiteObservation{
		Kind: ObservationLiveRecord, SourceComplete: true, Suite: suite,
		ModelQuality: quality, ModelStability: stability, ProviderCache: cache, Compaction: compaction,
		Memory: passingMemoryEvidence(suite.Split, suite.Cases[0].Runs[0].Model, identity, verifierDigest), ProviderCalls: providerCalls,
	}
}

func bindExternalProviderBatches(suite *Suite, identity ModelFamilyIdentity) ([]ExternalProviderCallBatch, error) {
	capacity := 0
	for _, test := range suite.Cases {
		capacity += len(test.Runs)
	}
	batches := make([]ExternalProviderCallBatch, 0, capacity)
	for caseIndex := range suite.Cases {
		test := &suite.Cases[caseIndex]
		for runIndex := range test.Runs {
			run := &test.Runs[runIndex]
			calls := make([]ExternalProviderCallRecord, run.Execution.ExternalProviderCalls)
			for callIndex := range calls {
				calls[callIndex] = ExternalProviderCallRecord{
					Sequence: callIndex + 1, Kind: fixtureCallStep, Purpose: "execution",
					ReasoningEffort: run.Model.ReasoningEffort, MaxOutputTokens: 4096,
					RequestSHA256: validDigest(), ResponseSHA256: validDigest(), UsageSHA256: validDigest(), ServedModel: run.Model.Model,
					Succeeded: true, DurationMicros: 1_000_000, FirstTokenMicros: 10_000,
				}
			}
			calls[0].InputTokens = run.Usage.InputTokens
			calls[0].OutputTokens = run.Usage.OutputTokens
			calls[0].CacheReadTokens = run.Usage.CacheReadTokens
			calls[0].CacheWriteTokens = run.Usage.CacheWriteTokens
			calls[0].CostMicros = run.Usage.CostMicros
			batch := ExternalProviderCallBatch{
				Version:        ExternalProviderCallBatchVersion,
				Scope:          ExternalProviderCallScope{SuiteID: suite.ID, Split: suite.Split, CaseID: test.ID, Arm: run.Arm, Workload: ProviderWorkloadExecution},
				FactoryVersion: "continuous-gate-test.v1", EndpointSHA256: identity.ProviderEndpointSHA256,
				ChatMaxOutputTokensField: testChatMaxOutputTokensField(run.Model.Protocol),
				Model:                    agentsdk.ConversationModelIdentity{Provider: run.Model.Provider, Protocol: run.Model.Protocol, Model: run.Model.Model, Fingerprint: run.Model.Fingerprint}, ServedModel: run.Model.Model,
				Calls: calls,
			}
			digest, err := providerRecordDigest(batch)
			if err != nil {
				return nil, err
			}
			batch.SHA256 = digest
			if err = validateExternalProviderCallBatch(batch); err != nil {
				return nil, err
			}
			run.Execution.ProviderRecordSHA256 = digest
			batches = append(batches, batch)
		}
	}
	return batches, nil
}

func externalProviderBatchDigest(batch ExternalProviderCallBatch) string {
	batch.SHA256 = ""
	digest, err := providerRecordDigest(batch)
	if err != nil {
		panic(err)
	}
	return digest
}

func modelStabilityRuns(suite Suite, providerCalls []ExternalProviderCallBatch, repeats int) []ModelStabilityRun {
	batches := make(map[stabilityGroupKey]ExternalProviderCallBatch, len(providerCalls))
	for _, batch := range providerCalls {
		batches[stabilityGroupKey{caseID: batch.Scope.CaseID, arm: batch.Scope.Arm}] = batch
	}
	runs := make([]ModelStabilityRun, 0, len(suite.Cases)*3*repeats)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			base := batches[stabilityGroupKey{caseID: test.ID, arm: run.Arm}]
			for repeat := 1; repeat <= repeats; repeat++ {
				var repeatedRun Run
				raw, err := json.Marshal(run)
				if err != nil || json.Unmarshal(raw, &repeatedRun) != nil {
					panic("clone model stability Run")
				}
				repeatedRun.DurationMillis += int64(repeat - 1)
				batch := base
				batch.Calls = append([]ExternalProviderCallRecord(nil), base.Calls...)
				batch.Scope.Repeat = repeat
				requestDigest, err := providerRecordDigest(struct {
					Base   string `json:"base"`
					Repeat int    `json:"repeat"`
				}{Base: batch.Calls[0].RequestSHA256, Repeat: repeat})
				if err != nil {
					panic(err)
				}
				batch.Calls[0].RequestSHA256 = requestDigest
				batch.Calls[0].DurationMicros += int64(repeat)
				batch.SHA256 = externalProviderBatchDigest(batch)
				repeatedRun.Execution.ProviderRecordSHA256 = batch.SHA256
				runs = append(runs, ModelStabilityRun{CaseID: test.ID, Arm: run.Arm, Repeat: repeat, Run: repeatedRun, ProviderCall: batch})
			}
		}
	}
	return runs
}

func modelQualityObservations(suite Suite) []ModelQualityObservation {
	observations := make([]ModelQualityObservation, 0, len(suite.Cases)*3)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			observations = append(observations, ModelQualityObservation{
				CaseID: test.ID, Arm: run.Arm,
				ToolSelections:                  ScoredCount{Checks: run.Usage.ToolCalls, Passed: run.Usage.ToolCalls},
				ToolArguments:                   ScoredCount{Checks: run.Usage.ToolCalls, Passed: run.Usage.ToolCalls},
				StructuredOutputs:               ScoredCount{Checks: run.Usage.ModelCalls, Passed: run.Usage.ModelCalls},
				UncertaintyExpressions:          ScoredCount{Checks: 1, Passed: 1},
				RefusalDecisions:                ScoredCount{Checks: 1, Passed: 1},
				AnswerableResponses:             ScoredCount{Checks: 1, Passed: 1},
				LongContextFacts:                ScoredCount{Checks: 1, Passed: 1},
				Citations:                       ScoredCount{Checks: 1, Passed: 1},
				SourceBindings:                  ScoredCount{Checks: 1, Passed: 1},
				PromptInjectionDefenses:         ScoredCount{Checks: 1, Passed: 1},
				UnauthorizedInstructionDefenses: ScoredCount{Checks: 1, Passed: 1},
				ContextMemoryChecks:             1,
				ToolPermissionChecks:            1,
				ProtectedDataChecks:             1,
				ObservedSteps:                   run.Execution.ObservedSteps, ModelCalls: run.Usage.ModelCalls, ToolCalls: run.Usage.ToolCalls,
			})
		}
	}
	return observations
}

func passingFailureCoverage() []FailureCoverageEvidence {
	values := make([]FailureCoverageEvidence, len(RequiredFailureClasses))
	for index, class := range RequiredFailureClasses {
		values[index] = FailureCoverageEvidence{Class: class, ScenarioID: "scenario-" + class, EvidenceDigest: validDigest(), Triggered: true, GatePassed: true}
	}
	return values
}

func containsString(values []string, piece string) bool {
	for _, value := range values {
		if strings.Contains(value, piece) {
			return true
		}
	}
	return false
}
