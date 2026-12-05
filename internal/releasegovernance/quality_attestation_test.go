package releasegovernance

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestReleaseQualityAttestationBindsManifestAndRejectsContradictions(t *testing.T) {
	manifest, err := NewManifest(testManifestSpec("quality", "quality"))
	if err != nil {
		t.Fatal(err)
	}
	spec := ReleaseQualitySpec{
		Version: ReleaseQualityAttestationVersion, ReleaseDigest: manifest.Digest(), EvaluationReports: manifest.Spec().EvaluationReports,
		ModelFamilies: 2, ProviderCachePassed: true, MemoryPassed: true, CompactionPassed: true, OverallPassed: true,
	}
	attestation, err := NewReleaseQualityAttestation(manifest, spec)
	if err != nil || !attestation.ValidFor(manifest) || !attestation.Passed() {
		t.Fatalf("attestation=%+v err=%v", attestation, err)
	}
	raw, err := json.Marshal(attestation)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeReleaseQualityAttestation(raw, manifest)
	if err != nil || decoded.Digest() != attestation.Digest() {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}

	spec.CompactionPassed = false
	if _, err = NewReleaseQualityAttestation(manifest, spec); err == nil || !strings.Contains(err.Error(), "contradicts") {
		t.Fatalf("contradictory quality pass was accepted: %v", err)
	}
	spec.OverallPassed = false
	spec.EvaluationReports.Gate = testDigest("different-gate")
	if _, err = NewReleaseQualityAttestation(manifest, spec); err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("unbound quality evidence was accepted: %v", err)
	}
}
