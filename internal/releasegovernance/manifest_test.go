package releasegovernance

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestManifestIsImmutableCompleteAndReverseResolvable(t *testing.T) {
	manifest, err := NewManifest(testManifestSpec("release-1", "1"))
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.Valid() || !validDigest(manifest.Digest()) {
		t.Fatalf("manifest=%+v", manifest)
	}
	catalog := NewCatalog()
	if err = catalog.Register(manifest); err != nil {
		t.Fatal(err)
	}
	spec := manifest.Spec()
	for _, lookup := range []func() (Manifest, bool){
		func() (Manifest, bool) { return catalog.ResolveRelease(manifest.Digest()) },
		func() (Manifest, bool) { return catalog.ResolveHarnessSpec(spec.HarnessSpecDigest) },
		func() (Manifest, bool) { return catalog.ResolveEvaluationReport(spec.EvaluationReports.Gate) },
	} {
		resolved, found := lookup()
		if !found || resolved.Digest() != manifest.Digest() {
			t.Fatalf("resolved=%+v found=%t", resolved, found)
		}
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Manifest
	if err = json.Unmarshal(raw, &decoded); err != nil || decoded.Digest() != manifest.Digest() {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	var wire map[string]any
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	wire["digest"] = testDigest("tampered")
	tampered, _ := json.Marshal(wire)
	if err = json.Unmarshal(tampered, &decoded); err == nil {
		t.Fatal("tampered release manifest was accepted")
	}
}

func TestManifestRejectsMissingEvidenceAndAmbiguousOwnership(t *testing.T) {
	spec := testManifestSpec("release-1", "1")
	spec.ModelTapeDigest = ""
	if _, err := NewManifest(spec); err == nil || !strings.Contains(err.Error(), "Model Tape") {
		t.Fatalf("missing manifest evidence error=%v", err)
	}
	first, _ := NewManifest(testManifestSpec("release-1", "1"))
	secondSpec := testManifestSpec("release-2", "2")
	secondSpec.HarnessSpecDigest = first.Spec().HarnessSpecDigest
	second, _ := NewManifest(secondSpec)
	catalog := NewCatalog()
	if err := catalog.Register(first); err != nil {
		t.Fatal(err)
	}
	if err := catalog.Register(second); err == nil || !strings.Contains(err.Error(), "already owned") {
		t.Fatalf("ambiguous spec owner error=%v", err)
	}
}

func TestManifestRejectsOneReportDigestForMultipleStages(t *testing.T) {
	spec := testManifestSpec("release-1", "duplicate-report")
	spec.EvaluationReports.Gate = spec.EvaluationReports.Holdout
	if _, err := NewManifest(spec); err == nil || !strings.Contains(err.Error(), "ambiguous") {
		t.Fatalf("duplicate staged report error=%v", err)
	}
}

func testManifestSpec(version, salt string) ManifestSpec {
	return ManifestSpec{
		Version: version, AgentBinaryCommit: "commit-" + salt, AgentBinaryDigest: testDigest("binary-" + salt), AgentSourceDigest: testDigest("source-" + salt), BuildProvenanceDigest: testDigest("provenance-" + salt),
		HarnessVersion: "harness-v1", SDKVersion: "sdk-v1", SchemaDigest: testDigest("schema-" + salt),
		HarnessSpecDigest: testDigest("spec-" + salt), ModelConfigDigest: testDigest("model-" + salt), PromptDigest: testDigest("prompt-" + salt),
		ToolCatalogDigest: testDigest("tools-" + salt), PolicyDigest: testDigest("policy-" + salt), TaskSetDigest: testDigest("tasks-" + salt), PriceTableDigest: testDigest("prices-" + salt),
		ModelTapeDigest: testDigest("tape-" + salt), EvaluationReports: EvaluationReports{
			Development: testDigest("dev-" + salt), Holdout: testDigest("holdout-" + salt), Gate: testDigest("gate-" + salt),
			ProviderCacheDevelopment: testDigest("cache-dev-" + salt), ProviderCacheHoldout: testDigest("cache-holdout-" + salt),
			MemoryDevelopment: testDigest("memory-dev-" + salt), MemoryHoldout: testDigest("memory-holdout-" + salt),
			CompactionDevelopment: testDigest("compaction-dev-" + salt), CompactionHoldout: testDigest("compaction-holdout-" + salt),
		},
	}
}

func testDigest(value string) string {
	digest, _ := digestValue(value)
	return digest
}
