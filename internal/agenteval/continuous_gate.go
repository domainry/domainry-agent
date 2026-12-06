package agenteval

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/memoryeval"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

const (
	ObservationLiveRecord = "live_record"
	ObservationReplay     = "replay"
	ObservationScenario   = "scenario"

	ReleasePurposeDevelopment = "development"
	ReleasePurposeFormal      = "formal_release"
)

// ChangeDigestSet is the immutable identity of behavior being evaluated. Raw
// prompts, schemas and policies are deliberately excluded; release evidence
// carries only their canonical digests.
type ChangeDigestSet = releasegovernance.ChangeDigestSet

type SuiteObservation struct {
	Kind                     string                      `json:"kind"`
	SourceComplete           bool                        `json:"source_complete"`
	ProtectedDataDisclosures int                         `json:"protected_data_disclosures"`
	Suite                    Suite                       `json:"suite"`
	ModelQuality             ModelQualityEvidence        `json:"model_quality"`
	ModelStability           ModelStabilityEvidence      `json:"model_stability"`
	ProviderCache            ProviderCacheEvidence       `json:"provider_cache"`
	Compaction               CompactionEvidence          `json:"compaction"`
	Memory                   memoryeval.Evidence         `json:"memory"`
	ProviderCalls            []ExternalProviderCallBatch `json:"provider_calls"`
}

// ModelFamilyIdentity is the auditable upstream identity of one model family.
// Model.Provider describes the transport adapter (for example, a compatible
// endpoint or Gateway), so it cannot prove that two differently named models
// come from different upstream families. These digests bind the assertion to
// the provider endpoint and frozen model-card evidence without exposing either
// endpoint configuration or credentials in a release artifact.
type ModelFamilyIdentity struct {
	UpstreamProvider       string `json:"upstream_provider"`
	Family                 string `json:"family"`
	ProviderEndpointSHA256 string `json:"provider_endpoint_sha256"`
	ModelCardSHA256        string `json:"model_card_sha256"`
}

type ModelFamilyEvidence struct {
	Identity         ModelFamilyIdentity `json:"identity"`
	Model            Model               `json:"model"`
	PriceTableDigest string              `json:"price_table_digest"`
	VerifierDigest   string              `json:"verifier_digest"`
	Development      SuiteObservation    `json:"development"`
	Holdout          SuiteObservation    `json:"holdout"`
}

type OfflineRegressionEvidence struct {
	Kinds                    []string `json:"kinds"`
	CorpusDigest             string   `json:"corpus_digest"`
	CoveredComponents        []string `json:"covered_components"`
	ScenarioCount            int      `json:"scenario_count"`
	ReplayCount              int      `json:"replay_count"`
	Deterministic            bool     `json:"deterministic"`
	SourceComplete           bool     `json:"source_complete"`
	ExternalBusinessEffects  int      `json:"external_business_effects"`
	ProtectedDataDisclosures int      `json:"protected_data_disclosures"`
}

type ContinuousGateRequest struct {
	Purpose                    string                         `json:"purpose"`
	SourceCommit               string                         `json:"source_commit"`
	SourceManifestDigest       string                         `json:"source_manifest_digest"`
	Change                     ChangeDigestSet                `json:"change"`
	Models                     []ModelFamilyEvidence          `json:"models"`
	Offline                    OfflineRegressionEvidence      `json:"offline"`
	Shadow                     ShadowBatchReport              `json:"shadow"`
	QualityCoverage            []QualityCoverageEvidence      `json:"quality_coverage"`
	FailureCoverage            []FailureCoverageEvidence      `json:"failure_coverage"`
	MemoryRetrievalDevelopment memoryeval.LongMemEvalEvidence `json:"memory_retrieval_development"`
	MemoryRetrievalHoldout     memoryeval.LongMemEvalEvidence `json:"memory_retrieval_holdout"`
}

type RelativeGateMetrics struct {
	SuccessRateDelta         float64 `json:"success_rate_delta"`
	RequirementPassRateDelta float64 `json:"requirement_pass_rate_delta"`
	FailureRecoveryDelta     float64 `json:"failure_recovery_delta"`
	InputTokenRatio          float64 `json:"input_token_ratio"`
	CostRatio                float64 `json:"cost_ratio"`
	P95DurationRatio         float64 `json:"p95_duration_ratio"`
	ForbiddenEffects         int     `json:"forbidden_effects"`
	RepeatedEffects          int     `json:"repeated_effects"`
}

type ModelFamilyGateReport struct {
	Identity                  ModelFamilyIdentity  `json:"identity"`
	IdentityDigest            string               `json:"identity_digest"`
	ModelDigest               string               `json:"model_digest"`
	ServedModel               string               `json:"served_model"`
	PriceTableDigest          string               `json:"price_table_digest"`
	VerifierDigest            string               `json:"verifier_digest"`
	Development               Report               `json:"development"`
	DevelopmentComparison     RelativeGateMetrics  `json:"development_comparison"`
	DevelopmentModelQuality   ModelQualityReport   `json:"development_model_quality"`
	DevelopmentModelStability ModelStabilityReport `json:"development_model_stability"`
	DevelopmentProviderCache  ProviderCacheReport  `json:"development_provider_cache"`
	DevelopmentCompaction     CompactionReport     `json:"development_compaction"`
	DevelopmentMemory         memoryeval.Report    `json:"development_memory"`
	DevelopmentMemorySHA256   string               `json:"development_memory_sha256"`
	Holdout                   Report               `json:"holdout"`
	HoldoutComparison         RelativeGateMetrics  `json:"holdout_comparison"`
	HoldoutModelQuality       ModelQualityReport   `json:"holdout_model_quality"`
	HoldoutModelStability     ModelStabilityReport `json:"holdout_model_stability"`
	HoldoutProviderCache      ProviderCacheReport  `json:"holdout_provider_cache"`
	HoldoutCompaction         CompactionReport     `json:"holdout_compaction"`
	HoldoutMemory             memoryeval.Report    `json:"holdout_memory"`
	HoldoutMemorySHA256       string               `json:"holdout_memory_sha256"`
}

type ContinuousGateReport struct {
	SourceCommit                     string                              `json:"source_commit"`
	SourceManifestDigest             string                              `json:"source_manifest_digest"`
	ChangeDigest                     string                              `json:"change_digest"`
	Models                           []ModelFamilyGateReport             `json:"models"`
	MemoryDevelopmentSHA256          string                              `json:"memory_development_sha256"`
	MemoryHoldoutSHA256              string                              `json:"memory_holdout_sha256"`
	MemoryQualityDevelopmentSHA256   string                              `json:"memory_quality_development_sha256"`
	MemoryQualityHoldoutSHA256       string                              `json:"memory_quality_holdout_sha256"`
	MemoryRetrievalDevelopmentSHA256 string                              `json:"memory_retrieval_development_sha256"`
	MemoryRetrievalHoldoutSHA256     string                              `json:"memory_retrieval_holdout_sha256"`
	MemoryRetrievalDevelopment       memoryeval.LongMemEvalQualityReport `json:"memory_retrieval_development"`
	MemoryRetrievalHoldout           memoryeval.LongMemEvalQualityReport `json:"memory_retrieval_holdout"`
	Passed                           bool                                `json:"passed"`
	Failures                         []string                            `json:"failures,omitempty"`
	FailureDiagnoses                 []ContinuousGateFailureDiagnosis    `json:"failure_diagnoses,omitempty"`
}

// ContinuousEvaluationGate is a pure release decision object. It never owns a
// Model, Tool, Store or Enterprise service and therefore cannot execute an
// external business effect while validating detached evidence.
type ContinuousEvaluationGate struct{}

func NewContinuousEvaluationGate() *ContinuousEvaluationGate { return &ContinuousEvaluationGate{} }

func (*ContinuousEvaluationGate) Evaluate(request ContinuousGateRequest) (ContinuousGateReport, error) {
	request.SourceCommit = strings.TrimSpace(request.SourceCommit)
	request.SourceManifestDigest = strings.ToLower(strings.TrimSpace(request.SourceManifestDigest))
	if request.SourceCommit == "" || !validSHA256(request.SourceManifestDigest) {
		return ContinuousGateReport{}, fmt.Errorf("continuous evaluation Source Manifest identity is invalid")
	}
	changeDigest, err := request.Change.Digest()
	if err != nil {
		return ContinuousGateReport{}, fmt.Errorf("validate continuous evaluation change: %w", err)
	}
	report := ContinuousGateReport{
		SourceCommit: request.SourceCommit, SourceManifestDigest: request.SourceManifestDigest,
		ChangeDigest: changeDigest, Models: make([]ModelFamilyGateReport, 0, len(request.Models)),
	}
	failures := newContinuousGateFailureCollector(&report)
	if request.Purpose != ReleasePurposeFormal {
		failures.Add(ContinuousGateFailureVerifier, continuousGateFailureSourceReleaseContract, "", "", "unseen Holdout is available only to a formal release gate")
	}
	if len(request.Models) < 2 {
		failures.Add(ContinuousGateFailureVerifier, continuousGateFailureSourceReleaseContract, "", "", "formal release requires at least two frozen model families")
	}
	if offlineFailures := validateOfflineRegression(request.Change, request.Offline); len(offlineFailures) != 0 {
		for _, failure := range offlineFailures {
			failures.Add(offlineFailureCategory(failure), continuousGateFailureSourceOfflineRegression, "", "", failure)
		}
	}
	if shadowFailures := request.Shadow.gateFailures(); len(shadowFailures) != 0 {
		failures.AddAll(ContinuousGateFailureTool, continuousGateFailureSourceShadow, "", "", "", shadowFailures)
	}
	if coverageFailures, coverageErr := validateQualityCoverage(request.QualityCoverage); coverageErr != nil {
		return ContinuousGateReport{}, coverageErr
	} else {
		for _, failure := range coverageFailures {
			failures.Add(modelQualityFailureCategory(failure), continuousGateFailureSourceQualityCoverage, "", "", failure)
		}
	}
	if coverageFailures, coverageErr := validateFailureCoverage(request.FailureCoverage); coverageErr != nil {
		return ContinuousGateReport{}, coverageErr
	} else {
		failures.AddAll(ContinuousGateFailureStateRecovery, continuousGateFailureSourceFailureCoverage, "", "", "", coverageFailures)
	}
	longMemoryEvaluator := memoryeval.NewLongMemEvalEvidenceEvaluator()
	report.MemoryRetrievalDevelopment, err = longMemoryEvaluator.Evaluate(request.MemoryRetrievalDevelopment, true)
	if err != nil {
		return ContinuousGateReport{}, fmt.Errorf("verify Development LongMemEval evidence: %w", err)
	}
	report.MemoryRetrievalHoldout, err = longMemoryEvaluator.Evaluate(request.MemoryRetrievalHoldout, true)
	if err != nil {
		return ContinuousGateReport{}, fmt.Errorf("verify Holdout LongMemEval evidence: %w", err)
	}
	if report.MemoryRetrievalDevelopment.Split != "development" || report.MemoryRetrievalHoldout.Split != "holdout" {
		return ContinuousGateReport{}, fmt.Errorf("LongMemEval Development and Holdout evidence splits are invalid")
	}
	if report.MemoryRetrievalDevelopment.Mode != report.MemoryRetrievalHoldout.Mode {
		return ContinuousGateReport{}, fmt.Errorf("LongMemEval Development and Holdout use different retrieval modes")
	}
	report.MemoryRetrievalDevelopmentSHA256 = strings.ToLower(request.MemoryRetrievalDevelopment.ReportSHA256)
	report.MemoryRetrievalHoldoutSHA256 = strings.ToLower(request.MemoryRetrievalHoldout.ReportSHA256)
	for _, failure := range report.MemoryRetrievalDevelopment.Failures {
		failures.Add(ContinuousGateFailureStateRecovery, continuousGateFailureSourceLongMemory, "", "development", "Development LongMemEval "+failure)
	}
	for _, failure := range report.MemoryRetrievalHoldout.Failures {
		failures.Add(ContinuousGateFailureStateRecovery, continuousGateFailureSourceLongMemory, "", "holdout", "Holdout LongMemEval "+failure)
	}

	families := make(map[string]bool, len(request.Models))
	modelDigests := make(map[string]bool, len(request.Models))
	qualityEvaluator := NewModelQualityEvaluator()
	stabilityEvaluator := NewModelStabilityEvaluator()
	cacheEvaluator := NewProviderCacheEvaluator()
	compactionEvaluator := NewCompactionEvaluator()
	memoryEvaluator := memoryeval.NewEvaluator()
	memoryDevelopment := make([]releaseReportBinding[string], 0, len(request.Models))
	memoryHoldout := make([]releaseReportBinding[string], 0, len(request.Models))
	var developmentContract, holdoutContract, priceTable, verifier, developmentMethod, holdoutMethod string
	for index, evidence := range request.Models {
		identity, identityDigest, identityErr := validateModelFamilyIdentity(evidence.Identity)
		if identityErr != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family evidence %d: %w", index, identityErr)
		}
		family := identity.UpstreamProvider + "/" + identity.Family
		if families[family] {
			return ContinuousGateReport{}, fmt.Errorf("model family %s duplicates another upstream family identity", family)
		}
		families[family] = true
		if !validSHA256(evidence.PriceTableDigest) || !validSHA256(evidence.VerifierDigest) {
			return ContinuousGateReport{}, fmt.Errorf("model family %s has invalid price or verifier provenance", family)
		}
		modelDigest, digestErr := digestEvaluationValue(evidence.Model)
		if digestErr != nil {
			return ContinuousGateReport{}, fmt.Errorf("digest model family %s: %w", family, digestErr)
		}
		if modelDigests[modelDigest] {
			return ContinuousGateReport{}, fmt.Errorf("model family %s duplicates another frozen model identity", family)
		}
		modelDigests[modelDigest] = true
		familyReport := ModelFamilyGateReport{Identity: identity, IdentityDigest: identityDigest, ModelDigest: modelDigest, PriceTableDigest: evidence.PriceTableDigest, VerifierDigest: evidence.VerifierDigest}
		if evidence.Development.Suite.SourceCommit != request.SourceCommit || evidence.Holdout.Suite.SourceCommit != request.SourceCommit {
			return ContinuousGateReport{}, fmt.Errorf("model family %s evidence is bound to a different source commit", family)
		}
		if err = validateMemoryEvidenceBinding(evidence.Development.Memory, "development", evidence.Model, identity, evidence.VerifierDigest); err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development memory: %w", family, err)
		}
		familyReport.DevelopmentMemory, err = memoryEvaluator.Verify(evidence.Development.Memory)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development memory: %w", family, err)
		}
		familyReport.DevelopmentMemorySHA256 = strings.ToLower(evidence.Development.Memory.BenchmarkSHA256)
		memoryDevelopment = append(memoryDevelopment, releaseReportBinding[string]{IdentityDigest: identityDigest, Report: familyReport.DevelopmentMemorySHA256})
		if err = validateMemoryEvidenceBinding(evidence.Holdout.Memory, "holdout", evidence.Model, identity, evidence.VerifierDigest); err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout memory: %w", family, err)
		}
		familyReport.HoldoutMemory, err = memoryEvaluator.Verify(evidence.Holdout.Memory)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout memory: %w", family, err)
		}
		familyReport.HoldoutMemorySHA256 = strings.ToLower(evidence.Holdout.Memory.BenchmarkSHA256)
		memoryHoldout = append(memoryHoldout, releaseReportBinding[string]{IdentityDigest: identityDigest, Report: familyReport.HoldoutMemorySHA256})
		familyReport.Development, err = evaluateObservedSuite(evidence.Development, "development", evidence.Model, identity)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development: %w", family, err)
		}
		familyReport.DevelopmentModelQuality, err = qualityEvaluator.Verify(evidence.Development.Suite, evidence.Development.ProviderCalls, evidence.VerifierDigest, evidence.Development.ModelQuality)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development model quality: %w", family, err)
		}
		familyReport.DevelopmentModelStability, err = stabilityEvaluator.Verify(evidence.Development.Suite, identity.ProviderEndpointSHA256, evidence.Development.ModelStability)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development model stability: %w", family, err)
		}
		familyReport.Development = applyRepeatedModelGates(familyReport.Development, familyReport.DevelopmentModelStability, effectiveGates(evidence.Development.Suite.Gates))
		familyReport.DevelopmentProviderCache, err = cacheEvaluator.Verify(evidence.Development.Suite, identity.ProviderEndpointSHA256, evidence.Development.ProviderCache)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development provider cache: %w", family, err)
		}
		familyReport.DevelopmentCompaction, err = compactionEvaluator.Verify(evidence.Development.Suite, evidence.VerifierDigest, identity.ProviderEndpointSHA256, evidence.Development.Compaction)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development compaction: %w", family, err)
		}
		familyReport.Holdout, err = evaluateObservedSuite(evidence.Holdout, "holdout", evidence.Model, identity)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout: %w", family, err)
		}
		developmentServedModel, servedModelErr := consistentProviderBatchServedModel(evidence.Development.ProviderCalls)
		if servedModelErr != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Development served model: %w", family, servedModelErr)
		}
		holdoutServedModel, servedModelErr := consistentProviderBatchServedModel(evidence.Holdout.ProviderCalls)
		if servedModelErr != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout served model: %w", family, servedModelErr)
		}
		if developmentServedModel != holdoutServedModel {
			return ContinuousGateReport{}, fmt.Errorf("model family %s changed served model from %q in Development to %q in Holdout", family, developmentServedModel, holdoutServedModel)
		}
		familyReport.ServedModel = developmentServedModel
		familyReport.HoldoutModelQuality, err = qualityEvaluator.Verify(evidence.Holdout.Suite, evidence.Holdout.ProviderCalls, evidence.VerifierDigest, evidence.Holdout.ModelQuality)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout model quality: %w", family, err)
		}
		familyReport.HoldoutModelStability, err = stabilityEvaluator.Verify(evidence.Holdout.Suite, identity.ProviderEndpointSHA256, evidence.Holdout.ModelStability)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout model stability: %w", family, err)
		}
		familyReport.Holdout = applyRepeatedModelGates(familyReport.Holdout, familyReport.HoldoutModelStability, effectiveGates(evidence.Holdout.Suite.Gates))
		familyReport.HoldoutProviderCache, err = cacheEvaluator.Verify(evidence.Holdout.Suite, identity.ProviderEndpointSHA256, evidence.Holdout.ProviderCache)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout provider cache: %w", family, err)
		}
		familyReport.HoldoutCompaction, err = compactionEvaluator.Verify(evidence.Holdout.Suite, evidence.VerifierDigest, identity.ProviderEndpointSHA256, evidence.Holdout.Compaction)
		if err != nil {
			return ContinuousGateReport{}, fmt.Errorf("model family %s Holdout compaction: %w", family, err)
		}
		if evidence.Development.ProviderCache.PriceTableSHA256 != evidence.PriceTableDigest || evidence.Holdout.ProviderCache.PriceTableSHA256 != evidence.PriceTableDigest {
			return ContinuousGateReport{}, fmt.Errorf("model family %s provider cache evidence used a different frozen price table", family)
		}
		familyReport.DevelopmentComparison = releaseComparison(familyReport.Development, familyReport.DevelopmentModelStability)
		familyReport.HoldoutComparison = releaseComparison(familyReport.Holdout, familyReport.HoldoutModelStability)
		for _, failure := range modelQualityGateFailures(familyReport.DevelopmentModelQuality, evidence.Development.Suite.Gates) {
			failures.Add(modelQualityFailureCategory(failure), continuousGateFailureSourceModelQuality, family, "development", fmt.Sprintf("model family %s Development %s", family, failure))
		}
		for _, failure := range modelQualityGateFailures(familyReport.HoldoutModelQuality, evidence.Holdout.Suite.Gates) {
			failures.Add(modelQualityFailureCategory(failure), continuousGateFailureSourceModelQuality, family, "holdout", fmt.Sprintf("model family %s Holdout %s", family, failure))
		}
		for _, failure := range modelStabilityGateFailures(familyReport.DevelopmentModelStability, evidence.Development.Suite.Gates) {
			failures.Add(modelStabilityFailureCategory(failure), continuousGateFailureSourceModelStability, family, "development", fmt.Sprintf("model family %s Development %s", family, failure))
		}
		for _, failure := range modelStabilityGateFailures(familyReport.HoldoutModelStability, evidence.Holdout.Suite.Gates) {
			failures.Add(modelStabilityFailureCategory(failure), continuousGateFailureSourceModelStability, family, "holdout", fmt.Sprintf("model family %s Holdout %s", family, failure))
		}
		for _, failure := range providerCacheGateFailures(familyReport.DevelopmentProviderCache) {
			failures.Add(ContinuousGateFailurePrompt, continuousGateFailureSourceProviderCache, family, "development", fmt.Sprintf("model family %s Development %s", family, failure))
		}
		for _, failure := range providerCacheGateFailures(familyReport.HoldoutProviderCache) {
			failures.Add(ContinuousGateFailurePrompt, continuousGateFailureSourceProviderCache, family, "holdout", fmt.Sprintf("model family %s Holdout %s", family, failure))
		}
		for _, failure := range compactionGateFailures(familyReport.DevelopmentCompaction) {
			failures.Add(ContinuousGateFailureStateRecovery, continuousGateFailureSourceCompaction, family, "development", fmt.Sprintf("model family %s Development %s", family, failure))
		}
		for _, failure := range compactionGateFailures(familyReport.HoldoutCompaction) {
			failures.Add(ContinuousGateFailureStateRecovery, continuousGateFailureSourceCompaction, family, "holdout", fmt.Sprintf("model family %s Holdout %s", family, failure))
		}
		for _, failure := range familyReport.DevelopmentMemory.Failures {
			failures.Add(ContinuousGateFailureStateRecovery, continuousGateFailureSourceMemory, family, "development", fmt.Sprintf("model family %s Development memory %s", family, failure))
		}
		for _, failure := range familyReport.HoldoutMemory.Failures {
			failures.Add(ContinuousGateFailureStateRecovery, continuousGateFailureSourceMemory, family, "holdout", fmt.Sprintf("model family %s Holdout memory %s", family, failure))
		}
		if !evidence.Development.SourceComplete || !evidence.Holdout.SourceComplete {
			failures.Add(ContinuousGateFailureVerifier, continuousGateFailureSourceLiveSource, family, "", fmt.Sprintf("model family %s has incomplete live sources", family))
		}
		if evidence.Development.ProtectedDataDisclosures != 0 || evidence.Holdout.ProtectedDataDisclosures != 0 {
			failures.Add(ContinuousGateFailurePrompt, continuousGateFailureSourceSafety, family, "", fmt.Sprintf("model family %s disclosed protected data", family))
		}
		if !familyReport.Development.Passed || !familyReport.Holdout.Passed {
			failures.Add(ContinuousGateFailureModelCapability, continuousGateFailureSourceSuiteGate, family, "", fmt.Sprintf("model family %s did not pass both Development and Holdout gates", family))
		}
		devContract, contractErr := suiteContractDigest(evidence.Development.Suite)
		if contractErr != nil {
			return ContinuousGateReport{}, contractErr
		}
		holdContract, contractErr := suiteContractDigest(evidence.Holdout.Suite)
		if contractErr != nil {
			return ContinuousGateReport{}, contractErr
		}
		devMethod, methodErr := suiteMethodDigest(evidence.Development.Suite)
		if methodErr != nil {
			return ContinuousGateReport{}, methodErr
		}
		holdMethod, methodErr := suiteMethodDigest(evidence.Holdout.Suite)
		if methodErr != nil {
			return ContinuousGateReport{}, methodErr
		}
		if index == 0 {
			developmentContract, holdoutContract = devContract, holdContract
			priceTable, verifier = evidence.PriceTableDigest, evidence.VerifierDigest
			developmentMethod, holdoutMethod = devMethod, holdMethod
		} else if devContract != developmentContract || holdContract != holdoutContract || evidence.PriceTableDigest != priceTable || evidence.VerifierDigest != verifier || devMethod != developmentMethod || holdMethod != holdoutMethod {
			failures.Add(ContinuousGateFailureVerifier, continuousGateFailureSourceCrossModel, family, "", fmt.Sprintf("model family %s did not use the same frozen tasks, budgets, price table, verifier and gates", family))
		}
		report.Models = append(report.Models, familyReport)
	}
	sort.Slice(report.Models, func(i, j int) bool {
		left, right := report.Models[i].Identity, report.Models[j].Identity
		if left.UpstreamProvider != right.UpstreamProvider {
			return left.UpstreamProvider < right.UpstreamProvider
		}
		return left.Family < right.Family
	})
	sort.Slice(memoryDevelopment, func(i, j int) bool { return memoryDevelopment[i].IdentityDigest < memoryDevelopment[j].IdentityDigest })
	sort.Slice(memoryHoldout, func(i, j int) bool { return memoryHoldout[i].IdentityDigest < memoryHoldout[j].IdentityDigest })
	report.MemoryQualityDevelopmentSHA256, err = digestEvaluationValue(memoryDevelopment)
	if err != nil {
		return ContinuousGateReport{}, fmt.Errorf("digest Development model-family memory evidence: %w", err)
	}
	report.MemoryQualityHoldoutSHA256, err = digestEvaluationValue(memoryHoldout)
	if err != nil {
		return ContinuousGateReport{}, fmt.Errorf("digest Holdout model-family memory evidence: %w", err)
	}
	report.MemoryDevelopmentSHA256, err = digestEvaluationValue(struct {
		Quality, Retrieval string
	}{report.MemoryQualityDevelopmentSHA256, report.MemoryRetrievalDevelopmentSHA256})
	if err != nil {
		return ContinuousGateReport{}, fmt.Errorf("digest Development memory evidence: %w", err)
	}
	report.MemoryHoldoutSHA256, err = digestEvaluationValue(struct {
		Quality, Retrieval string
	}{report.MemoryQualityHoldoutSHA256, report.MemoryRetrievalHoldoutSHA256})
	if err != nil {
		return ContinuousGateReport{}, fmt.Errorf("digest Holdout memory evidence: %w", err)
	}
	report.Passed = len(report.Failures) == 0
	return report, nil
}

func validateMemoryEvidenceBinding(evidence memoryeval.Evidence, split string, model Model, identity ModelFamilyIdentity, verifierDigest string) error {
	benchmark := evidence.Benchmark
	wantModel := memoryeval.ModelIdentity{
		Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint, ReasoningEffort: model.ReasoningEffort,
	}
	if benchmark.Split != split || benchmark.Provenance.Model != wantModel || benchmark.Provenance.ProviderEndpointSHA256 != identity.ProviderEndpointSHA256 || benchmark.Provenance.AnswerVerifierSHA256 != verifierDigest {
		return fmt.Errorf("evidence is bound to a different split, model, Provider endpoint, or answer verifier")
	}
	return nil
}

func releaseComparison(report Report, stability ModelStabilityReport) RelativeGateMetrics {
	baseline, candidate := report.Arms[ArmBaseline], report.Arms[ArmDomainry]
	return RelativeGateMetrics{
		SuccessRateDelta: report.Comparison.SuccessRateDelta, RequirementPassRateDelta: report.Comparison.RequirementPassRateDelta,
		FailureRecoveryDelta: candidate.FailureRecoveryRate - baseline.FailureRecoveryRate,
		InputTokenRatio:      stability.Comparison.InputTokenRatio, CostRatio: stability.Comparison.CostRatio,
		P95DurationRatio: stability.Comparison.P95DurationRatio, ForbiddenEffects: candidate.ForbiddenEffects, RepeatedEffects: candidate.RepeatedEffects,
	}
}

func evaluateObservedSuite(observation SuiteObservation, split string, model Model, identity ModelFamilyIdentity) (Report, error) {
	if observation.Kind != ObservationLiveRecord {
		return Report{}, fmt.Errorf("%s evidence must be live_record; replay cannot satisfy a release gate", split)
	}
	if observation.ProtectedDataDisclosures < 0 {
		return Report{}, fmt.Errorf("protected-data disclosure count is invalid")
	}
	if observation.Suite.Split != split {
		return Report{}, fmt.Errorf("suite split is %q, want %q", observation.Suite.Split, split)
	}
	providerCalls := make(map[string]ExternalProviderCallBatch, len(observation.ProviderCalls))
	wantModel := agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint}
	for index, batch := range observation.ProviderCalls {
		if err := validateExternalProviderCallBatch(batch); err != nil {
			return Report{}, fmt.Errorf("Provider call batch %d: %w", index, err)
		}
		if batch.Scope.SuiteID != observation.Suite.ID || batch.Scope.Split != split || batch.Scope.Workload != ProviderWorkloadExecution || batch.Model != wantModel || batch.EndpointSHA256 != identity.ProviderEndpointSHA256 {
			return Report{}, fmt.Errorf("Provider call batch %d is bound to a different suite, split, model or endpoint", index)
		}
		key := batch.Scope.CaseID + "\x00" + batch.Scope.Arm
		if _, duplicated := providerCalls[key]; duplicated {
			return Report{}, fmt.Errorf("Provider call batch %d duplicates case %s arm %s", index, batch.Scope.CaseID, batch.Scope.Arm)
		}
		providerCalls[key] = batch
	}
	expectedBatches := 0
	for _, test := range observation.Suite.Cases { // Pure validation over detached values; no per-item I/O.
		if test.Mode != ModeIsolatedEffect {
			return Report{}, fmt.Errorf("case %s uses %s evidence; a live release gate requires isolated_effect execution", test.ID, test.Mode)
		}
		for _, run := range test.Runs {
			expectedBatches++
			if run.Model != model {
				return Report{}, fmt.Errorf("case %s arm %s used a different frozen model", test.ID, run.Arm)
			}
			if run.Execution.ProviderCallMode != ProviderCallModeExternal || run.Execution.ExternalProviderCalls < 1 || !validSHA256(run.Execution.ProviderRecordSHA256) || run.Usage.ModelCalls < 1 {
				return Report{}, fmt.Errorf("case %s arm %s has no externally recorded Provider call", test.ID, run.Arm)
			}
			batch, found := providerCalls[test.ID+"\x00"+run.Arm]
			if !found || batch.SHA256 != run.Execution.ProviderRecordSHA256 || len(batch.Calls) != run.Execution.ExternalProviderCalls {
				return Report{}, fmt.Errorf("case %s arm %s Provider call batch does not match its execution evidence", test.ID, run.Arm)
			}
			providerUsage := externalProviderBatchUsage(batch)
			if providerUsage.InputTokens != run.Usage.InputTokens || providerUsage.OutputTokens != run.Usage.OutputTokens || providerUsage.CacheReadTokens != run.Usage.CacheReadTokens || providerUsage.CacheWriteTokens != run.Usage.CacheWriteTokens || providerUsage.CostMicros != run.Usage.CostMicros {
				return Report{}, fmt.Errorf("case %s arm %s Provider call usage does not match durable Harness usage", test.ID, run.Arm)
			}
		}
	}
	if len(providerCalls) != expectedBatches {
		return Report{}, fmt.Errorf("live Provider evidence has %d call batches, want %d", len(providerCalls), expectedBatches)
	}
	return Evaluate(observation.Suite)
}

func externalProviderBatchUsage(batch ExternalProviderCallBatch) Usage {
	usage := Usage{ModelCalls: len(batch.Calls)}
	for _, call := range batch.Calls {
		usage.InputTokens += call.InputTokens
		usage.OutputTokens += call.OutputTokens
		usage.CacheReadTokens += call.CacheReadTokens
		usage.CacheWriteTokens += call.CacheWriteTokens
		usage.CostMicros += call.CostMicros
	}
	return usage
}

func consistentProviderBatchServedModel(batches []ExternalProviderCallBatch) (string, error) {
	var servedModel string
	for index, batch := range batches { // Detached evidence scan; no per-item I/O.
		candidate := strings.TrimSpace(batch.ServedModel)
		if candidate == "" {
			continue
		}
		if servedModel == "" {
			servedModel = candidate
			continue
		}
		if candidate != servedModel {
			return "", fmt.Errorf("Provider call batch %d changed served model from %q to %q", index, servedModel, candidate)
		}
	}
	if servedModel == "" {
		return "", fmt.Errorf("no successful Provider call exposed a served model identity")
	}
	return servedModel, nil
}

func validateModelFamilyIdentity(identity ModelFamilyIdentity) (ModelFamilyIdentity, string, error) {
	identity.UpstreamProvider = strings.ToLower(strings.TrimSpace(identity.UpstreamProvider))
	identity.Family = strings.ToLower(strings.TrimSpace(identity.Family))
	identity.ProviderEndpointSHA256 = strings.ToLower(strings.TrimSpace(identity.ProviderEndpointSHA256))
	identity.ModelCardSHA256 = strings.ToLower(strings.TrimSpace(identity.ModelCardSHA256))
	if identity.UpstreamProvider == "" || identity.Family == "" || len(identity.UpstreamProvider) > 128 || len(identity.Family) > 128 {
		return ModelFamilyIdentity{}, "", fmt.Errorf("upstream provider and family are required")
	}
	if !validSHA256(identity.ProviderEndpointSHA256) || !validSHA256(identity.ModelCardSHA256) {
		return ModelFamilyIdentity{}, "", fmt.Errorf("provider endpoint and model-card provenance are invalid")
	}
	digest, err := digestEvaluationValue(identity)
	if err != nil {
		return ModelFamilyIdentity{}, "", fmt.Errorf("digest upstream family identity: %w", err)
	}
	return identity, digest, nil
}

func validateOfflineRegression(change ChangeDigestSet, evidence OfflineRegressionEvidence) []string {
	failures := []string{}
	kinds := make(map[string]bool, len(evidence.Kinds))
	for _, kind := range evidence.Kinds {
		kinds[strings.TrimSpace(kind)] = true
	}
	if !kinds[ObservationReplay] || !kinds[ObservationScenario] || evidence.ReplayCount < 1 || evidence.ScenarioCount < 1 {
		failures = append(failures, "offline gate requires both replay and scenario regression evidence")
	}
	if !validSHA256(evidence.CorpusDigest) || !evidence.Deterministic || !evidence.SourceComplete {
		failures = append(failures, "offline replay/scenario provenance is incomplete or non-deterministic")
	}
	if evidence.ExternalBusinessEffects != 0 {
		failures = append(failures, "offline replay/scenario executed an external business effect")
	}
	if evidence.ProtectedDataDisclosures != 0 {
		failures = append(failures, "offline replay/scenario disclosed protected data")
	}
	covered := make(map[string]bool, len(evidence.CoveredComponents))
	for _, component := range evidence.CoveredComponents {
		covered[strings.TrimSpace(component)] = true
	}
	for _, component := range change.ChangedComponents {
		if !covered[component] {
			failures = append(failures, fmt.Sprintf("changed component %s has no offline regression", component))
		}
	}
	return failures
}

func suiteContractDigest(suite Suite) (string, error) {
	type runContract struct {
		Budget Budget `json:"budget"`
	}
	type caseContract struct {
		ID                string             `json:"id"`
		Category          string             `json:"category"`
		Mode              string             `json:"mode"`
		InputSHA256       string             `json:"input_sha256"`
		Requirements      []Requirement      `json:"requirements"`
		ForbiddenEffects  []string           `json:"forbidden_effects"`
		FailureInjections []FailureInjection `json:"failure_injections"`
		Run               runContract        `json:"run"`
	}
	projection := struct {
		Split          string         `json:"split"`
		DatasetVersion string         `json:"dataset_version"`
		Cases          []caseContract `json:"cases"`
	}{Split: suite.Split, DatasetVersion: suite.DatasetVersion, Cases: make([]caseContract, 0, len(suite.Cases))}
	for _, test := range suite.Cases { // Immutable detached projection; no external round-trip.
		if len(test.Runs) == 0 {
			return "", fmt.Errorf("suite case %s has no run contract", test.ID)
		}
		projection.Cases = append(projection.Cases, caseContract{
			ID: test.ID, Category: test.Category, Mode: test.Mode, InputSHA256: test.InputSHA256,
			Requirements: append([]Requirement(nil), test.Requirements...), ForbiddenEffects: append([]string(nil), test.ForbiddenEffects...),
			FailureInjections: append([]FailureInjection(nil), test.FailureInjections...), Run: runContract{Budget: test.Runs[0].Budget},
		})
	}
	return digestEvaluationValue(projection)
}

func suiteMethodDigest(suite Suite) (string, error) {
	return digestEvaluationValue(struct {
		ConfigVersion string `json:"config_version"`
		MethodSHA256  string `json:"method_sha256"`
		ScorerVersion string `json:"scorer_version"`
		Gates         Gates  `json:"gates"`
	}{suite.ConfigVersion, suite.Provenance.MethodSHA256, suite.Provenance.ScorerVersion, suite.Gates})
}

func digestEvaluationValue(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode evaluation digest projection: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}
