package releaseartifact

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

func TestReleaseManifestVerifierBindsActualBinaryAndSourceManifest(t *testing.T) {
	root := t.TempDir()
	binary := filepath.Join(root, "domainry-agent")
	if err := os.WriteFile(binary, []byte("binary"), 0o700); err != nil {
		t.Fatal(err)
	}
	source, err := releasegovernance.NewSourceManifest(releasegovernance.SourceManifestSpec{
		Version: releasegovernance.SourceManifestVersion, SourceCommit: "commit-1", MainPackage: "./cmd/domainry-agent", GoVersion: "go1.26.0",
		Files: []releasegovernance.SourceFile{{Path: "go.mod", Category: "module", SHA256: releasegovernance.SourceFileDigest([]byte("module")), Bytes: 6}},
	})
	if err != nil {
		t.Fatal(err)
	}
	policy := ProductionBuildPolicy{}
	commandDigest, err := policy.CommandDigest(source.MainPackage())
	if err != nil {
		t.Fatal(err)
	}
	provenance, err := releasegovernance.NewBuildProvenance(releasegovernance.BuildProvenanceSpec{
		Version: releasegovernance.BuildProvenanceVersion, SourceManifestDigest: source.Digest(), SourceCommit: source.SourceCommit(), MainPackage: source.MainPackage(), GoVersion: source.Spec().GoVersion,
		GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, BuildFlags: policy.Flags(), BuildCommandDigest: commandDigest,
		SourceFileCount: 1, SourceBytes: 6, BinarySHA256: releasegovernance.SourceFileDigest([]byte("binary")), BinaryBytes: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	digest := func(value string) string { return string(harness.NewDigest([]byte(value))) }
	evidenceIndex, err := NewEvidenceIndex(EvidenceIndexVersion, []EvidenceArtifact{{
		Path: "docs/benchmarks/gate.json", Kind: "evaluation_report", SHA256: digest("gate-artifact"), Bytes: 1,
		Command: "domainry-agent-eval -release-input gate-input.json", SourceCommit: source.SourceCommit(), SourceManifestDigest: source.Digest(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	spec := releasegovernance.ManifestSpec{
		Version: "release-1", AgentBinaryCommit: source.SourceCommit(), AgentBinaryDigest: releasegovernance.SourceFileDigest([]byte("binary")), AgentSourceDigest: source.Digest(), BuildProvenanceDigest: provenance.Digest(), HarnessVersion: "harness-v1", SDKVersion: "sdk-v1",
		SchemaDigest: digest("schema"), HarnessSpecDigest: digest("spec"), ModelConfigDigest: digest("model"), PromptDigest: digest("prompt"), ToolCatalogDigest: digest("tools"), PolicyDigest: digest("policy"), ContextMemoryDigest: digest("context-memory"), ChangedComponents: []string{"model"}, TaskSetDigest: digest("tasks"), PriceTableDigest: digest("prices"), ModelTapeDigest: digest("tape"), EvidenceIndexDigest: evidenceIndex.Digest,
		EvaluationReports: releasegovernance.EvaluationReports{Development: digest("development"), Holdout: digest("holdout"), Gate: digest("gate"), ProviderCacheDevelopment: digest("cache-development"), ProviderCacheHoldout: digest("cache-holdout"), MemoryDevelopment: digest("memory-development"), MemoryHoldout: digest("memory-holdout"), CompactionDevelopment: digest("compaction-development"), CompactionHoldout: digest("compaction-holdout")},
	}
	manifest, err := releasegovernance.NewManifest(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err = (ReleaseManifestVerifier{}).Verify(manifest, source, provenance, evidenceIndex, binary); err != nil {
		t.Fatal(err)
	}
	wrongEvidenceIndex, err := NewEvidenceIndex(EvidenceIndexVersion, []EvidenceArtifact{{
		Path: "docs/benchmarks/gate.json", Kind: "evaluation_report", SHA256: digest("gate-artifact"), Bytes: 1,
		Command: "domainry-agent-eval -release-input gate-input.json", SourceCommit: "commit-2", SourceManifestDigest: source.Digest(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = (ReleaseManifestVerifier{}).Verify(manifest, source, provenance, wrongEvidenceIndex, binary); err == nil {
		t.Fatal("Release Manifest accepted Evidence Index from another source commit")
	}
	wrongEvidenceDigestSpec := manifest.Spec()
	wrongEvidenceDigestSpec.EvidenceIndexDigest = digest("different-evidence-index")
	wrongEvidenceDigest, err := releasegovernance.NewManifest(wrongEvidenceDigestSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err = (ReleaseManifestVerifier{}).Verify(wrongEvidenceDigest, source, provenance, evidenceIndex, binary); err == nil {
		t.Fatal("Release Manifest accepted another Evidence Index digest")
	}
	provenanceSpec := provenance.Spec()
	provenanceSpec.BuildFlags = append(provenanceSpec.BuildFlags, "-race")
	wrongPolicy, err := releasegovernance.NewBuildProvenance(provenanceSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err = (ReleaseManifestVerifier{}).Verify(manifest, source, wrongPolicy, evidenceIndex, binary); err == nil {
		t.Fatal("Release Manifest accepted Build Provenance from another build policy")
	}
	if err = os.WriteFile(binary, []byte("different"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err = (ReleaseManifestVerifier{}).Verify(manifest, source, provenance, evidenceIndex, binary); err == nil {
		t.Fatal("Release Manifest accepted a different binary")
	}
}

func TestDecodeSourceManifestFileIsStrict(t *testing.T) {
	source, err := releasegovernance.NewSourceManifest(releasegovernance.SourceManifestSpec{
		Version: releasegovernance.SourceManifestVersion, SourceCommit: "commit-1", MainPackage: "./cmd/domainry-agent", GoVersion: "go1.26.0",
		Files: []releasegovernance.SourceFile{{Path: "go.mod", Category: "module", SHA256: releasegovernance.SourceFileDigest([]byte("module")), Bytes: 6}},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "source.json")
	if err = os.WriteFile(path, append(raw, []byte("\n{}")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = DecodeSourceManifestFile(path); err == nil {
		t.Fatal("Source Manifest decoder accepted multiple values")
	}
}
