package releasegovernance

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

var ErrActiveSnapshotIncompatible = errors.New("active snapshot is incompatible with target release")

type ActiveSnapshotGate interface {
	ValidateTargetRelease(context.Context, Manifest) error
}

type RollbackCoordinator struct {
	gate       ActiveSnapshotGate
	drain      DeployDrainPort
	activation ReleaseActivationPort
}

func NewRollbackCoordinator(gate ActiveSnapshotGate, drain DeployDrainPort, activation ReleaseActivationPort) (*RollbackCoordinator, error) {
	if gate == nil || drain == nil || activation == nil {
		return nil, fmt.Errorf("rollback coordinator dependencies are incomplete")
	}
	return &RollbackCoordinator{gate: gate, drain: drain, activation: activation}, nil
}

type RollbackReport struct {
	TargetReleaseDigest string `json:"target_release_digest"`
	Drained             bool   `json:"drained"`
	Activated           bool   `json:"activated"`
}

// Rollback does not install a compatibility shim. A compatible target may be
// activated directly; an incompatible active snapshot set must first reach the
// Deploy Drain zero-active boundary and pass the same gate again.
func (coordinator *RollbackCoordinator) Rollback(ctx context.Context, target Manifest) (RollbackReport, error) {
	if coordinator == nil || ctx == nil || !target.Valid() {
		return RollbackReport{}, fmt.Errorf("rollback request is invalid")
	}
	report := RollbackReport{TargetReleaseDigest: target.Digest()}
	err := coordinator.gate.ValidateTargetRelease(ctx, target)
	if err != nil && !errors.Is(err, ErrActiveSnapshotIncompatible) {
		return report, fmt.Errorf("validate rollback target: %w", err)
	}
	if errors.Is(err, ErrActiveSnapshotIncompatible) {
		stopErr := coordinator.drain.StopNewAdmissions(ctx)
		drainErr := coordinator.drain.Drain(ctx)
		if stopErr != nil || drainErr != nil {
			return report, errors.Join(wrapReleaseError("stop rollback admission", stopErr), wrapReleaseError("drain rollback source release", drainErr))
		}
		report.Drained = true
		if err = coordinator.gate.ValidateTargetRelease(ctx, target); err != nil {
			return report, fmt.Errorf("validate rollback target after drain: %w", err)
		}
	}
	if err = coordinator.activation.ActivateRelease(ctx, target.Digest()); err != nil {
		return report, fmt.Errorf("activate rollback target: %w", err)
	}
	report.Activated = true
	return report, nil
}

type IncidentAdmissionPort interface {
	StopIncidentAdmissions(context.Context, string) error
}

type IncidentEffectPort interface {
	FreezeEffectBatch(context.Context, []string) error
}

type IncidentEvidencePort interface {
	PreserveSanitizedEvidence(context.Context, IncidentEvidence) (string, error)
}

type IncidentCachePort interface {
	InvalidateSnapshotBatch(context.Context, []string) error
}

type IncidentLineagePort interface {
	LocateLineageBatch(context.Context, []string) (string, error)
}

type IncidentCorpusPort interface {
	PromoteReviewedIncident(context.Context, IncidentPromotion) (IncidentRegressionResult, error)
}

type IncidentEvidence struct {
	IncidentID        string   `json:"incident_id"`
	ReleaseDigest     string   `json:"release_digest"`
	EffectDigests     []string `json:"effect_digests"`
	SnapshotDigests   []string `json:"snapshot_digests"`
	ObservationDigest string   `json:"observation_digest"`
}

type IncidentPromotion struct {
	IncidentID     string `json:"incident_id"`
	ReleaseDigest  string `json:"release_digest"`
	EvidenceDigest string `json:"evidence_digest"`
	LineageDigest  string `json:"lineage_digest"`
	ReviewDigest   string `json:"review_digest"`
}

type IncidentRegressionResult struct {
	CorpusDigest     string `json:"corpus_digest"`
	GateReportDigest string `json:"gate_report_digest"`
}

func (result IncidentRegressionResult) Valid() bool {
	return validDigest(result.CorpusDigest) && validDigest(result.GateReportDigest)
}

type IncidentRequest struct {
	IncidentID        string   `json:"incident_id"`
	ReleaseDigest     string   `json:"release_digest"`
	EffectDigests     []string `json:"effect_digests"`
	SnapshotDigests   []string `json:"snapshot_digests"`
	ObservationDigest string   `json:"observation_digest"`
	ReviewDigest      string   `json:"review_digest"`
}

type IncidentReport struct {
	EvidenceDigest   string `json:"evidence_digest"`
	LineageDigest    string `json:"lineage_digest"`
	CorpusDigest     string `json:"corpus_digest"`
	GateReportDigest string `json:"gate_report_digest"`
	Contained        bool   `json:"contained"`
}

type SecurityIncidentCoordinator struct {
	admission IncidentAdmissionPort
	effects   IncidentEffectPort
	evidence  IncidentEvidencePort
	cache     IncidentCachePort
	lineage   IncidentLineagePort
	corpus    IncidentCorpusPort
}

func NewSecurityIncidentCoordinator(admission IncidentAdmissionPort, effects IncidentEffectPort, evidence IncidentEvidencePort, cache IncidentCachePort, lineage IncidentLineagePort, corpus IncidentCorpusPort) (*SecurityIncidentCoordinator, error) {
	if admission == nil || effects == nil || evidence == nil || cache == nil || lineage == nil || corpus == nil {
		return nil, fmt.Errorf("security incident coordinator dependencies are incomplete")
	}
	return &SecurityIncidentCoordinator{admission: admission, effects: effects, evidence: evidence, cache: cache, lineage: lineage, corpus: corpus}, nil
}

// Contain uses one batch call per collection boundary. It continues the
// independent containment actions after an error and joins every cause so a
// failed cache invalidation cannot hide a failed Effect freeze (or vice versa).
func (coordinator *SecurityIncidentCoordinator) Contain(ctx context.Context, request IncidentRequest) (IncidentReport, error) {
	if coordinator == nil || ctx == nil {
		return IncidentReport{}, fmt.Errorf("security incident coordinator is unavailable")
	}
	request.IncidentID = strings.TrimSpace(request.IncidentID)
	effects, effectErr := canonicalDigests(request.EffectDigests)
	snapshots, snapshotErr := canonicalDigests(request.SnapshotDigests)
	if request.IncidentID == "" || !validDigest(request.ReleaseDigest) || !validDigest(request.ObservationDigest) || !validDigest(request.ReviewDigest) || effectErr != nil || snapshotErr != nil || len(effects) == 0 || len(snapshots) == 0 {
		return IncidentReport{}, errors.Join(fmt.Errorf("security incident request is invalid"), effectErr, snapshotErr)
	}
	stopErr := coordinator.admission.StopIncidentAdmissions(ctx, request.ReleaseDigest)
	freezeErr := coordinator.effects.FreezeEffectBatch(ctx, effects)
	cacheErr := coordinator.cache.InvalidateSnapshotBatch(ctx, snapshots)
	evidenceDigest, evidenceErr := coordinator.evidence.PreserveSanitizedEvidence(ctx, IncidentEvidence{
		IncidentID: request.IncidentID, ReleaseDigest: request.ReleaseDigest, EffectDigests: effects, SnapshotDigests: snapshots, ObservationDigest: request.ObservationDigest,
	})
	lineageDigest, lineageErr := coordinator.lineage.LocateLineageBatch(ctx, snapshots)
	var regression IncidentRegressionResult
	var corpusErr error
	if evidenceErr == nil && lineageErr == nil && validDigest(evidenceDigest) && validDigest(lineageDigest) {
		regression, corpusErr = coordinator.corpus.PromoteReviewedIncident(ctx, IncidentPromotion{
			IncidentID: request.IncidentID, ReleaseDigest: request.ReleaseDigest, EvidenceDigest: evidenceDigest, LineageDigest: lineageDigest, ReviewDigest: request.ReviewDigest,
		})
	} else if evidenceErr == nil && !validDigest(evidenceDigest) {
		evidenceErr = fmt.Errorf("incident evidence port returned an invalid digest")
	} else if lineageErr == nil && !validDigest(lineageDigest) {
		lineageErr = fmt.Errorf("incident lineage port returned an invalid digest")
	}
	if corpusErr == nil && !regression.Valid() {
		corpusErr = fmt.Errorf("incident corpus port returned invalid corpus/gate evidence")
	}
	joined := errors.Join(
		wrapReleaseError("stop incident admission", stopErr), wrapReleaseError("freeze incident Effects", freezeErr),
		wrapReleaseError("invalidate incident snapshots", cacheErr), wrapReleaseError("preserve incident evidence", evidenceErr),
		wrapReleaseError("locate incident lineage", lineageErr), wrapReleaseError("promote incident regression", corpusErr),
	)
	report := IncidentReport{
		EvidenceDigest: evidenceDigest, LineageDigest: lineageDigest, CorpusDigest: regression.CorpusDigest,
		GateReportDigest: regression.GateReportDigest, Contained: joined == nil && regression.Valid(),
	}
	return report, joined
}

type ReleaseConclusion struct {
	DevelopmentPassed bool `json:"development_passed"`
	HoldoutPassed     bool `json:"holdout_passed"`
	CanaryPassed      bool `json:"canary_passed"`
	ProductionSLOMet  bool `json:"production_slo_met"`
}

func (conclusion ReleaseConclusion) Validate() error {
	if conclusion.HoldoutPassed && !conclusion.DevelopmentPassed || conclusion.CanaryPassed && !conclusion.HoldoutPassed || conclusion.ProductionSLOMet && !conclusion.CanaryPassed {
		return fmt.Errorf("release conclusion skips a required stage")
	}
	return nil
}

func (conclusion ReleaseConclusion) Stage() (string, error) {
	if err := conclusion.Validate(); err != nil {
		return "", err
	}
	switch {
	case conclusion.ProductionSLOMet:
		return "production_slo_met", nil
	case conclusion.CanaryPassed:
		return "canary_passed", nil
	case conclusion.HoldoutPassed:
		return "holdout_passed", nil
	case conclusion.DevelopmentPassed:
		return "development_passed", nil
	default:
		return "not_qualified", nil
	}
}
