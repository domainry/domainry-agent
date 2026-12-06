package releaseartifact

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

func TestEvidenceIndexHashesArtifactsAndInputsAsOneCollection(t *testing.T) {
	root := t.TempDir()
	writeSourceBuilderFile(t, root, "docs/benchmarks/suite.json", `{"suite":"v1"}`)
	writeSourceBuilderFile(t, root, "docs/benchmarks/report.json", `{"passed":true}`)
	builder, err := NewEvidenceIndexBuilder(4)
	if err != nil {
		t.Fatal(err)
	}
	index, err := builder.Build(t.Context(), root, EvidenceIndexSpec{Version: EvidenceIndexVersion, Entries: []EvidenceArtifactSpec{{
		Path: "docs/benchmarks/report.json", Kind: "evaluation_report", Command: "domainry-agent-eval -input suite.json", Inputs: []string{"docs/benchmarks/suite.json"},
		SourceCommit: "commit-1", SourceManifestDigest: validEvidenceTestDigest("source"),
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if !index.Valid() || !index.ReleaseReady() || len(index.Entries) != 1 || len(index.Entries[0].Inputs) != 1 || !index.Entries[0].SourceIdentityKnown {
		t.Fatalf("index=%+v", index)
	}
	if index.Entries[0].SHA256 == index.Entries[0].Inputs[0].SHA256 {
		t.Fatal("artifact and input identities unexpectedly match")
	}
	copyEntries := append([]EvidenceArtifact(nil), index.Entries...)
	copyEntries[0].Command = "changed"
	if changed, err := NewEvidenceIndex(EvidenceIndexVersion, copyEntries); err != nil || changed.Digest == index.Digest {
		t.Fatalf("changed=%+v err=%v", changed, err)
	}
}

func TestEvidenceIndexExposesUnknownSourceIdentity(t *testing.T) {
	root := t.TempDir()
	writeSourceBuilderFile(t, root, "docs/benchmarks/evidence.json", `{}`)
	builder, err := NewEvidenceIndexBuilder(1)
	if err != nil {
		t.Fatal(err)
	}
	index, err := builder.Build(t.Context(), root, EvidenceIndexSpec{Version: EvidenceIndexVersion, Entries: []EvidenceArtifactSpec{{
		Path: "docs/benchmarks/evidence.json", Kind: "benchmark", Command: "go test -bench BenchmarkAgent",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if index.ReleaseReady() || index.Entries[0].SourceIdentityKnown {
		t.Fatalf("index=%+v", index)
	}
}

func TestEvidenceIndexPreservesMissingInputCause(t *testing.T) {
	root := t.TempDir()
	writeSourceBuilderFile(t, root, "docs/benchmarks/evidence.json", `{}`)
	builder, err := NewEvidenceIndexBuilder(1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = builder.Build(t.Context(), root, EvidenceIndexSpec{Version: EvidenceIndexVersion, Entries: []EvidenceArtifactSpec{{
		Path: "docs/benchmarks/evidence.json", Kind: "benchmark", Command: "command", Inputs: []string{"docs/benchmarks/missing.json"},
	}}})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Build() = %v, want missing input cause", err)
	}
}

func TestEvidenceIndexValidatesExactReleaseSource(t *testing.T) {
	sourceDigest := validEvidenceTestDigest("source")
	index, err := NewEvidenceIndex(EvidenceIndexVersion, []EvidenceArtifact{{
		Path: "docs/benchmarks/report.json", Kind: "evaluation_report", SHA256: validEvidenceTestDigest("report"), Bytes: 1,
		Command: "domainry-agent-eval -input suite.json", SourceCommit: "commit-1", SourceManifestDigest: sourceDigest,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err = index.ValidateReleaseSource("commit-1", sourceDigest); err != nil {
		t.Fatalf("matching release source was rejected: %v", err)
	}
	if err = index.ValidateReleaseSource("commit-2", sourceDigest); err == nil {
		t.Fatal("Evidence Index accepted another source commit")
	}
	if err = index.ValidateReleaseSource("commit-1", validEvidenceTestDigest("different-source")); err == nil {
		t.Fatal("Evidence Index accepted another Source Manifest")
	}
}

func TestDecodeEvidenceIndexFileIsStrict(t *testing.T) {
	index, err := NewEvidenceIndex(EvidenceIndexVersion, []EvidenceArtifact{{
		Path: "docs/benchmarks/report.json", Kind: "evaluation_report", SHA256: validEvidenceTestDigest("report"), Bytes: 1,
		Command: "domainry-agent-eval -input suite.json", SourceCommit: "commit-1", SourceManifestDigest: validEvidenceTestDigest("source"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(index)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "evidence-index.json")
	if err = os.WriteFile(path, append(raw, []byte("\n{}")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err = DecodeEvidenceIndexFile(path); err == nil {
		t.Fatal("Evidence Index decoder accepted multiple values")
	}
}

func validEvidenceTestDigest(value string) string {
	return releasegovernance.SourceFileDigest([]byte(value))
}
