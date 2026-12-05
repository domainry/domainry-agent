package releaseartifact

import (
	"errors"
	"io/fs"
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

func validEvidenceTestDigest(value string) string {
	return releasegovernance.SourceFileDigest([]byte(value))
}
