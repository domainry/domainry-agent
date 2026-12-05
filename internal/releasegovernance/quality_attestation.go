package releasegovernance

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const ReleaseQualityAttestationVersion = 1

// ReleaseQualitySpec is the physically queryable quality decision bound to an
// immutable Release Manifest. It contains no benchmark payloads: detailed
// evidence remains content-addressed by EvaluationReports.
type ReleaseQualitySpec struct {
	Version             int               `json:"version"`
	ReleaseDigest       string            `json:"release_digest"`
	EvaluationReports   EvaluationReports `json:"evaluation_reports"`
	ModelFamilies       int               `json:"model_families"`
	ProviderCachePassed bool              `json:"provider_cache_passed"`
	MemoryPassed        bool              `json:"memory_passed"`
	CompactionPassed    bool              `json:"compaction_passed"`
	OverallPassed       bool              `json:"overall_passed"`
}

type releaseQualityWire struct {
	Digest string             `json:"digest"`
	Spec   ReleaseQualitySpec `json:"spec"`
}

// ReleaseQualityAttestation is immutable and content-addressed. The
// agenteval package derives it from a ContinuousGateReport; production
// persistence and activation consume only this narrow release-governance
// value object.
type ReleaseQualityAttestation struct {
	digest string
	spec   ReleaseQualitySpec
}

func NewReleaseQualityAttestation(manifest Manifest, spec ReleaseQualitySpec) (ReleaseQualityAttestation, error) {
	if !manifest.Valid() {
		return ReleaseQualityAttestation{}, fmt.Errorf("Release quality Manifest is invalid")
	}
	if err := validateReleaseQualitySpec(spec); err != nil {
		return ReleaseQualityAttestation{}, err
	}
	if spec.ReleaseDigest != manifest.Digest() || spec.EvaluationReports != manifest.Spec().EvaluationReports {
		return ReleaseQualityAttestation{}, fmt.Errorf("Release quality reports do not match the immutable Manifest")
	}
	digest, err := digestValue(spec)
	if err != nil {
		return ReleaseQualityAttestation{}, fmt.Errorf("digest Release quality attestation: %w", err)
	}
	return ReleaseQualityAttestation{digest: digest, spec: spec}, nil
}

// ValidateReleaseQualityProjection verifies a physical attestation without
// loading benchmark payloads. Monitoring uses it to detect a changed digest,
// report binding, model-family count, or pass flag in one bounded read.
func ValidateReleaseQualityProjection(attestationDigest string, spec ReleaseQualitySpec) error {
	if err := validateReleaseQualitySpec(spec); err != nil {
		return fmt.Errorf("Release quality physical projection is invalid: %w", err)
	}
	digest, err := digestValue(spec)
	if err != nil {
		return fmt.Errorf("digest Release quality projection: %w", err)
	}
	if digest != strings.ToLower(strings.TrimSpace(attestationDigest)) {
		return fmt.Errorf("Release quality physical projection does not match its attestation digest")
	}
	return nil
}

func validateReleaseQualitySpec(spec ReleaseQualitySpec) error {
	if spec.Version != ReleaseQualityAttestationVersion || !validDigest(spec.ReleaseDigest) || spec.ReleaseDigest != strings.ToLower(strings.TrimSpace(spec.ReleaseDigest)) || spec.ModelFamilies < 1 {
		return fmt.Errorf("Release quality identity is invalid")
	}
	for _, reference := range spec.EvaluationReports.References() {
		if !validDigest(reference.Digest) {
			return fmt.Errorf("Release quality %s report digest is invalid", reference.Stage)
		}
	}
	if spec.OverallPassed && (!spec.ProviderCachePassed || !spec.MemoryPassed || !spec.CompactionPassed) {
		return fmt.Errorf("Release quality overall pass contradicts a failed required quality category")
	}
	return nil
}

func (attestation ReleaseQualityAttestation) Digest() string           { return attestation.digest }
func (attestation ReleaseQualityAttestation) Spec() ReleaseQualitySpec { return attestation.spec }
func (attestation ReleaseQualityAttestation) Passed() bool             { return attestation.spec.OverallPassed }

func (attestation ReleaseQualityAttestation) ValidFor(manifest Manifest) bool {
	if !validDigest(attestation.digest) {
		return false
	}
	value, err := NewReleaseQualityAttestation(manifest, attestation.spec)
	return err == nil && value.digest == attestation.digest
}

func (attestation ReleaseQualityAttestation) MarshalJSON() ([]byte, error) {
	if err := ValidateReleaseQualityProjection(attestation.digest, attestation.spec); err != nil {
		return nil, fmt.Errorf("Release quality attestation is invalid: %w", err)
	}
	return json.Marshal(releaseQualityWire{Digest: attestation.digest, Spec: attestation.spec})
}

// DecodeReleaseQualityAttestation validates a serialized attestation against
// its Manifest. UnmarshalJSON cannot do that because the Manifest is the trust
// boundary and is intentionally not duplicated inside the attestation.
func DecodeReleaseQualityAttestation(raw []byte, manifest Manifest) (ReleaseQualityAttestation, error) {
	var wire releaseQualityWire
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return ReleaseQualityAttestation{}, fmt.Errorf("decode Release quality attestation: %w", err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("attestation contains multiple JSON values")
		}
		return ReleaseQualityAttestation{}, fmt.Errorf("decode Release quality attestation: %w", err)
	}
	value, err := NewReleaseQualityAttestation(manifest, wire.Spec)
	if err != nil {
		return ReleaseQualityAttestation{}, fmt.Errorf("Release quality spec is invalid: %w", err)
	}
	if value.digest != strings.ToLower(strings.TrimSpace(wire.Digest)) {
		return ReleaseQualityAttestation{}, fmt.Errorf("Release quality digest does not match its immutable spec")
	}
	return value, nil
}
