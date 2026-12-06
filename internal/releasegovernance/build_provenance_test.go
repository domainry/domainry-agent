package releasegovernance

import "testing"

func TestBuildProvenanceBindsCompleteSourceInventory(t *testing.T) {
	source, err := NewSourceManifest(SourceManifestSpec{
		Version: SourceManifestVersion, SourceCommit: "commit", MainPackage: "./cmd/agent", GoVersion: "go1.25.0",
		Files: []SourceFile{{Path: "go.mod", Category: "module", SHA256: SourceFileDigest([]byte("module")), Bytes: 6}},
	})
	if err != nil {
		t.Fatal(err)
	}
	provenance, err := NewBuildProvenance(BuildProvenanceSpec{
		Version: BuildProvenanceVersion, SourceManifestDigest: source.Digest(), SourceCommit: source.SourceCommit(), MainPackage: source.MainPackage(), GoVersion: source.Spec().GoVersion,
		GOOS: "linux", GOARCH: "amd64", BuildFlags: []string{"-trimpath"}, BuildCommandDigest: SourceFileDigest([]byte("command")),
		DependencyGraphDigest: SourceFileDigest([]byte("dependencies")), DependencyCount: 1,
		SourceFileCount: 1, SourceBytes: 6, BinarySHA256: SourceFileDigest([]byte("binary")), BinaryBytes: 6,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateBuildProvenanceBinding(source, provenance); err != nil {
		t.Fatal(err)
	}
	spec := provenance.Spec()
	spec.SourceBytes++
	tampered, err := NewBuildProvenance(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateBuildProvenanceBinding(source, tampered); err == nil {
		t.Fatal("Build Provenance with a different source inventory was accepted")
	}
	spec = provenance.Spec()
	spec.DependencyGraphDigest = ""
	if _, err = NewBuildProvenance(spec); err == nil {
		t.Fatal("Build Provenance without a dependency graph was accepted")
	}
}
