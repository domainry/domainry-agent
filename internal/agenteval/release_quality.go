package agenteval

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

type releaseReportBinding[T any] struct {
	IdentityDigest string `json:"identity_digest"`
	Report         T      `json:"report"`
}

// DecodeContinuousGateReport strictly decodes a deployable report artifact.
// Unknown fields and trailing JSON are rejected before release activation.
func DecodeContinuousGateReport(raw []byte) (ContinuousGateReport, error) {
	var report ContinuousGateReport
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&report); err != nil {
		return ContinuousGateReport{}, fmt.Errorf("decode Continuous Gate report: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("report contains multiple JSON values")
		}
		return ContinuousGateReport{}, fmt.Errorf("decode Continuous Gate report: %w", err)
	}
	if err := validateContinuousGateReportIdentity(report); err != nil {
		return ContinuousGateReport{}, err
	}
	return report, nil
}

// SHA256 returns the canonical digest of the complete Continuous Gate report.
// The release Manifest binds this digest as its gate report identity.
func (report ContinuousGateReport) SHA256() (string, error) {
	if err := validateContinuousGateReportIdentity(report); err != nil {
		return "", err
	}
	return digestEvaluationValue(report)
}

// EvaluationReportDigests derives every report identity stored by a Release
// Manifest from the same gate report. Callers cannot independently label a
// Cache, Memory, or Compaction result as passed.
func (report ContinuousGateReport) EvaluationReportDigests() (releasegovernance.EvaluationReports, error) {
	if err := validateContinuousGateReportIdentity(report); err != nil {
		return releasegovernance.EvaluationReports{}, err
	}
	development := make([]releaseReportBinding[Report], len(report.Models))
	holdout := make([]releaseReportBinding[Report], len(report.Models))
	providerCacheDevelopment := make([]releaseReportBinding[ProviderCacheReport], len(report.Models))
	providerCacheHoldout := make([]releaseReportBinding[ProviderCacheReport], len(report.Models))
	compactionDevelopment := make([]releaseReportBinding[CompactionReport], len(report.Models))
	compactionHoldout := make([]releaseReportBinding[CompactionReport], len(report.Models))
	for index, model := range report.Models {
		development[index] = releaseReportBinding[Report]{IdentityDigest: model.IdentityDigest, Report: model.Development}
		holdout[index] = releaseReportBinding[Report]{IdentityDigest: model.IdentityDigest, Report: model.Holdout}
		providerCacheDevelopment[index] = releaseReportBinding[ProviderCacheReport]{IdentityDigest: model.IdentityDigest, Report: model.DevelopmentProviderCache}
		providerCacheHoldout[index] = releaseReportBinding[ProviderCacheReport]{IdentityDigest: model.IdentityDigest, Report: model.HoldoutProviderCache}
		compactionDevelopment[index] = releaseReportBinding[CompactionReport]{IdentityDigest: model.IdentityDigest, Report: model.DevelopmentCompaction}
		compactionHoldout[index] = releaseReportBinding[CompactionReport]{IdentityDigest: model.IdentityDigest, Report: model.HoldoutCompaction}
	}
	digests := releasegovernance.EvaluationReports{
		MemoryDevelopment: report.MemoryDevelopmentSHA256,
		MemoryHoldout:     report.MemoryHoldoutSHA256,
	}
	var err error
	for _, item := range []struct {
		name   string
		value  any
		target *string
	}{
		{"Development", development, &digests.Development},
		{"Holdout", holdout, &digests.Holdout},
		{"Provider Cache Development", providerCacheDevelopment, &digests.ProviderCacheDevelopment},
		{"Provider Cache Holdout", providerCacheHoldout, &digests.ProviderCacheHoldout},
		{"Compaction Development", compactionDevelopment, &digests.CompactionDevelopment},
		{"Compaction Holdout", compactionHoldout, &digests.CompactionHoldout},
	} {
		*item.target, err = digestEvaluationValue(item.value)
		if err != nil {
			return releasegovernance.EvaluationReports{}, fmt.Errorf("digest %s release report: %w", item.name, err)
		}
	}
	digests.Gate, err = report.SHA256()
	if err != nil {
		return releasegovernance.EvaluationReports{}, err
	}
	return digests, nil
}

// NewReleaseQualityAttestation converts a verified Continuous Gate report into
// the narrow immutable object consumed by production activation and
// monitoring. All category decisions are recomputed from report facts.
func NewReleaseQualityAttestation(manifest releasegovernance.Manifest, report ContinuousGateReport) (releasegovernance.ReleaseQualityAttestation, error) {
	digests, err := report.EvaluationReportDigests()
	if err != nil {
		return releasegovernance.ReleaseQualityAttestation{}, fmt.Errorf("derive Release quality report identities: %w", err)
	}
	manifestChangeDigest, err := manifest.ChangeDigest()
	if err != nil {
		return releasegovernance.ReleaseQualityAttestation{}, fmt.Errorf("derive Release Manifest change identity: %w", err)
	}
	if manifestChangeDigest != report.ChangeDigest {
		return releasegovernance.ReleaseQualityAttestation{}, fmt.Errorf("Continuous Gate change identity does not match the Release Manifest")
	}
	manifestSpec := manifest.Spec()
	if manifestSpec.AgentBinaryCommit != report.SourceCommit || manifestSpec.AgentSourceDigest != report.SourceManifestDigest {
		return releasegovernance.ReleaseQualityAttestation{}, fmt.Errorf("Continuous Gate source identity does not match the Release Manifest")
	}
	if manifestSpec.EvaluationReports != digests {
		return releasegovernance.ReleaseQualityAttestation{}, fmt.Errorf("Continuous Gate report identities do not match the Release Manifest")
	}
	providerCachePassed, memoryPassed, compactionPassed := continuousGateCategoryPasses(report)
	spec := releasegovernance.ReleaseQualitySpec{
		Version: releasegovernance.ReleaseQualityAttestationVersion, ReleaseDigest: manifest.Digest(), EvaluationReports: digests,
		ModelFamilies: len(report.Models), ProviderCachePassed: providerCachePassed, MemoryPassed: memoryPassed,
		CompactionPassed: compactionPassed, OverallPassed: report.Passed && len(report.Failures) == 0,
	}
	attestation, err := releasegovernance.NewReleaseQualityAttestation(manifest, spec)
	if err != nil {
		return releasegovernance.ReleaseQualityAttestation{}, fmt.Errorf("construct Release quality attestation: %w", err)
	}
	return attestation, nil
}

func validateContinuousGateReportIdentity(report ContinuousGateReport) error {
	if strings.TrimSpace(report.SourceCommit) == "" || report.SourceCommit != strings.TrimSpace(report.SourceCommit) ||
		!validSHA256(report.SourceManifestDigest) || !validSHA256(report.ChangeDigest) || len(report.Models) == 0 || report.Passed != (len(report.Failures) == 0) {
		return fmt.Errorf("Continuous Gate report identity or pass decision is invalid")
	}
	if len(report.FailureDiagnoses) != len(report.Failures) {
		return fmt.Errorf("Continuous Gate failure diagnoses do not cover every failure")
	}
	for index, diagnosis := range report.FailureDiagnoses {
		if err := diagnosis.Validate(); err != nil {
			return fmt.Errorf("Continuous Gate failure diagnosis %d: %w", index, err)
		}
		if diagnosis.Message != report.Failures[index] {
			return fmt.Errorf("Continuous Gate failure diagnosis %d does not match its failure", index)
		}
	}
	seen := make(map[string]struct{}, len(report.Models))
	memoryDevelopment := make([]releaseReportBinding[string], 0, len(report.Models))
	memoryHoldout := make([]releaseReportBinding[string], 0, len(report.Models))
	for index, model := range report.Models {
		if !validSHA256(model.IdentityDigest) || !validSHA256(model.ModelDigest) || !validSHA256(model.PriceTableDigest) || !validSHA256(model.VerifierDigest) ||
			!validSHA256(model.DevelopmentMemorySHA256) || !validSHA256(model.HoldoutMemorySHA256) {
			return fmt.Errorf("Continuous Gate model report %d identity is invalid", index)
		}
		if _, duplicate := seen[model.IdentityDigest]; duplicate {
			return fmt.Errorf("Continuous Gate model identity %s is duplicated", model.IdentityDigest)
		}
		seen[model.IdentityDigest] = struct{}{}
		memoryDevelopment = append(memoryDevelopment, releaseReportBinding[string]{IdentityDigest: model.IdentityDigest, Report: model.DevelopmentMemorySHA256})
		memoryHoldout = append(memoryHoldout, releaseReportBinding[string]{IdentityDigest: model.IdentityDigest, Report: model.HoldoutMemorySHA256})
	}
	sort.Slice(memoryDevelopment, func(i, j int) bool { return memoryDevelopment[i].IdentityDigest < memoryDevelopment[j].IdentityDigest })
	sort.Slice(memoryHoldout, func(i, j int) bool { return memoryHoldout[i].IdentityDigest < memoryHoldout[j].IdentityDigest })
	wantQualityDevelopment, err := digestEvaluationValue(memoryDevelopment)
	if err != nil {
		return fmt.Errorf("digest Development model-family Memory identities: %w", err)
	}
	wantQualityHoldout, err := digestEvaluationValue(memoryHoldout)
	if err != nil {
		return fmt.Errorf("digest Holdout model-family Memory identities: %w", err)
	}
	wantDevelopment, err := digestEvaluationValue(struct{ Quality, Retrieval string }{report.MemoryQualityDevelopmentSHA256, report.MemoryRetrievalDevelopmentSHA256})
	if err != nil {
		return fmt.Errorf("digest Development Memory report identity: %w", err)
	}
	wantHoldout, err := digestEvaluationValue(struct{ Quality, Retrieval string }{report.MemoryQualityHoldoutSHA256, report.MemoryRetrievalHoldoutSHA256})
	if err != nil {
		return fmt.Errorf("digest Holdout Memory report identity: %w", err)
	}
	if !validSHA256(report.MemoryQualityDevelopmentSHA256) || !validSHA256(report.MemoryQualityHoldoutSHA256) ||
		!validSHA256(report.MemoryRetrievalDevelopmentSHA256) || !validSHA256(report.MemoryRetrievalHoldoutSHA256) ||
		report.MemoryQualityDevelopmentSHA256 != wantQualityDevelopment || report.MemoryQualityHoldoutSHA256 != wantQualityHoldout ||
		report.MemoryDevelopmentSHA256 != wantDevelopment || report.MemoryHoldoutSHA256 != wantHoldout {
		return fmt.Errorf("Continuous Gate Memory report identities are invalid")
	}
	return nil
}

func continuousGateCategoryPasses(report ContinuousGateReport) (providerCache, memory, compaction bool) {
	providerCache, memory, compaction = true, report.MemoryRetrievalDevelopment.Passed && report.MemoryRetrievalHoldout.Passed, true
	for _, model := range report.Models {
		providerCache = providerCache && len(providerCacheGateFailures(model.DevelopmentProviderCache)) == 0 && len(providerCacheGateFailures(model.HoldoutProviderCache)) == 0
		memory = memory && model.DevelopmentMemory.Passed && model.HoldoutMemory.Passed
		compaction = compaction && len(compactionGateFailures(model.DevelopmentCompaction)) == 0 && len(compactionGateFailures(model.HoldoutCompaction)) == 0
	}
	return providerCache, memory, compaction
}
