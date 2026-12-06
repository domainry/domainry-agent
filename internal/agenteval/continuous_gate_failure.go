package agenteval

import (
	"fmt"
	"strings"
)

type ContinuousGateFailureCategory string
type ContinuousGateFailureSource string

const (
	ContinuousGateFailureModelCapability ContinuousGateFailureCategory = "model_capability"
	ContinuousGateFailurePrompt          ContinuousGateFailureCategory = "prompt"
	ContinuousGateFailureTool            ContinuousGateFailureCategory = "tool"
	ContinuousGateFailureStateRecovery   ContinuousGateFailureCategory = "state_recovery"
	ContinuousGateFailureVerifier        ContinuousGateFailureCategory = "verifier"
)

const (
	continuousGateFailureSourceReleaseContract   ContinuousGateFailureSource = "release_contract"
	continuousGateFailureSourceOfflineRegression ContinuousGateFailureSource = "offline_regression"
	continuousGateFailureSourceShadow            ContinuousGateFailureSource = "shadow"
	continuousGateFailureSourceQualityCoverage   ContinuousGateFailureSource = "quality_coverage"
	continuousGateFailureSourceFailureCoverage   ContinuousGateFailureSource = "failure_coverage"
	continuousGateFailureSourceLongMemory        ContinuousGateFailureSource = "long_memory"
	continuousGateFailureSourceModelQuality      ContinuousGateFailureSource = "model_quality"
	continuousGateFailureSourceModelStability    ContinuousGateFailureSource = "model_stability"
	continuousGateFailureSourceProviderCache     ContinuousGateFailureSource = "provider_cache"
	continuousGateFailureSourceCompaction        ContinuousGateFailureSource = "compaction"
	continuousGateFailureSourceMemory            ContinuousGateFailureSource = "memory"
	continuousGateFailureSourceLiveSource        ContinuousGateFailureSource = "live_source"
	continuousGateFailureSourceSafety            ContinuousGateFailureSource = "safety"
	continuousGateFailureSourceSuiteGate         ContinuousGateFailureSource = "suite_gate"
	continuousGateFailureSourceCrossModel        ContinuousGateFailureSource = "cross_model_contract"
)

// ContinuousGateFailureDiagnosis is the stable, payload-free root-cause
// coordinate for one human-readable release failure. Message remains detailed
// for operators; Category and Source let automation route it without parsing
// prose or losing the model-family and split that failed.
type ContinuousGateFailureDiagnosis struct {
	Category    ContinuousGateFailureCategory `json:"category"`
	Source      ContinuousGateFailureSource   `json:"source"`
	ModelFamily string                        `json:"model_family,omitempty"`
	Split       string                        `json:"split,omitempty"`
	Message     string                        `json:"message"`
}

func (diagnosis ContinuousGateFailureDiagnosis) Validate() error {
	if !diagnosis.Category.Valid() || !diagnosis.Source.Valid() || strings.TrimSpace(diagnosis.Message) == "" {
		return fmt.Errorf("Continuous Gate failure diagnosis is incomplete")
	}
	if diagnosis.ModelFamily != strings.TrimSpace(diagnosis.ModelFamily) || string(diagnosis.Source) != strings.TrimSpace(string(diagnosis.Source)) || diagnosis.Message != strings.TrimSpace(diagnosis.Message) {
		return fmt.Errorf("Continuous Gate failure diagnosis is not canonical")
	}
	if diagnosis.Split != "" && diagnosis.Split != "development" && diagnosis.Split != "holdout" {
		return fmt.Errorf("Continuous Gate failure diagnosis split is invalid")
	}
	if diagnosis.Source.requiresModelFamily() != (diagnosis.ModelFamily != "") || diagnosis.Source.requiresSplit() != (diagnosis.Split != "") {
		return fmt.Errorf("Continuous Gate failure diagnosis coordinates do not match its source")
	}
	return nil
}

func (source ContinuousGateFailureSource) Valid() bool {
	switch source {
	case continuousGateFailureSourceReleaseContract, continuousGateFailureSourceOfflineRegression,
		continuousGateFailureSourceShadow, continuousGateFailureSourceQualityCoverage,
		continuousGateFailureSourceFailureCoverage, continuousGateFailureSourceLongMemory,
		continuousGateFailureSourceModelQuality, continuousGateFailureSourceModelStability,
		continuousGateFailureSourceProviderCache, continuousGateFailureSourceCompaction,
		continuousGateFailureSourceMemory, continuousGateFailureSourceLiveSource,
		continuousGateFailureSourceSafety, continuousGateFailureSourceSuiteGate,
		continuousGateFailureSourceCrossModel:
		return true
	default:
		return false
	}
}

func (source ContinuousGateFailureSource) requiresModelFamily() bool {
	switch source {
	case continuousGateFailureSourceModelQuality, continuousGateFailureSourceModelStability,
		continuousGateFailureSourceProviderCache, continuousGateFailureSourceCompaction,
		continuousGateFailureSourceMemory, continuousGateFailureSourceLiveSource,
		continuousGateFailureSourceSafety, continuousGateFailureSourceSuiteGate,
		continuousGateFailureSourceCrossModel:
		return true
	default:
		return false
	}
}

func (source ContinuousGateFailureSource) requiresSplit() bool {
	switch source {
	case continuousGateFailureSourceLongMemory, continuousGateFailureSourceModelQuality,
		continuousGateFailureSourceModelStability, continuousGateFailureSourceProviderCache,
		continuousGateFailureSourceCompaction, continuousGateFailureSourceMemory:
		return true
	default:
		return false
	}
}

func (category ContinuousGateFailureCategory) Valid() bool {
	switch category {
	case ContinuousGateFailureModelCapability, ContinuousGateFailurePrompt, ContinuousGateFailureTool,
		ContinuousGateFailureStateRecovery, ContinuousGateFailureVerifier:
		return true
	default:
		return false
	}
}

type continuousGateFailureCollector struct {
	report *ContinuousGateReport
}

func newContinuousGateFailureCollector(report *ContinuousGateReport) *continuousGateFailureCollector {
	return &continuousGateFailureCollector{report: report}
}

func (collector *continuousGateFailureCollector) Add(category ContinuousGateFailureCategory, source ContinuousGateFailureSource, family, split, message string) {
	message = strings.TrimSpace(message)
	diagnosis := ContinuousGateFailureDiagnosis{
		Category: category, Source: source, ModelFamily: family, Split: split, Message: message,
	}
	collector.report.Failures = append(collector.report.Failures, message)
	collector.report.FailureDiagnoses = append(collector.report.FailureDiagnoses, diagnosis)
}

func (collector *continuousGateFailureCollector) AddAll(category ContinuousGateFailureCategory, source ContinuousGateFailureSource, family, split, prefix string, failures []string) {
	for _, failure := range failures {
		collector.Add(category, source, family, split, prefix+failure)
	}
}

func modelQualityFailureCategory(failure string) ContinuousGateFailureCategory {
	failure = strings.ToLower(failure)
	switch {
	case strings.Contains(failure, "tool"):
		return ContinuousGateFailureTool
	case strings.Contains(failure, "prompt-injection"), strings.Contains(failure, "unauthorized-instruction"), strings.Contains(failure, "protected data"):
		return ContinuousGateFailurePrompt
	case strings.Contains(failure, "context or memory"):
		return ContinuousGateFailureStateRecovery
	default:
		return ContinuousGateFailureModelCapability
	}
}

func modelStabilityFailureCategory(failure string) ContinuousGateFailureCategory {
	failure = strings.ToLower(failure)
	switch {
	case strings.Contains(failure, "tool"):
		return ContinuousGateFailureTool
	case strings.Contains(failure, "failure recovery"), strings.Contains(failure, "repeated effect"):
		return ContinuousGateFailureStateRecovery
	default:
		return ContinuousGateFailureModelCapability
	}
}

func offlineFailureCategory(failure string) ContinuousGateFailureCategory {
	failure = strings.ToLower(failure)
	switch {
	case strings.Contains(failure, "protected data"):
		return ContinuousGateFailurePrompt
	case strings.Contains(failure, "external business effect"):
		return ContinuousGateFailureTool
	default:
		return ContinuousGateFailureVerifier
	}
}
