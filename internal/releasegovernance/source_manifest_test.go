package releasegovernance

import (
	"encoding/json"
	"testing"
)

func sourceManifestFixture(t *testing.T) SourceManifest {
	t.Helper()
	manifest, err := NewSourceManifest(SourceManifestSpec{
		Version: SourceManifestVersion, SourceCommit: "commit-1", MainPackage: "./cmd/domainry-agent", GoVersion: "go1.26.0",
		Files: []SourceFile{
			{Path: "internal/example/prompt.txt", Category: "embedded", SHA256: SourceFileDigest([]byte("prompt")), Bytes: 6},
			{Path: "go.mod", Category: "module", SHA256: SourceFileDigest([]byte("module")), Bytes: 6},
			{Path: "cmd/domainry-agent/main.go", Category: "source", SHA256: SourceFileDigest([]byte("main")), Bytes: 4},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return manifest
}

func TestSourceManifestIsCanonicalImmutableAndStrict(t *testing.T) {
	manifest := sourceManifestFixture(t)
	files := manifest.Spec().Files
	if files[0].Path != "cmd/domainry-agent/main.go" || files[1].Path != "go.mod" || files[2].Path != "internal/example/prompt.txt" {
		t.Fatalf("source files are not canonical: %+v", files)
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	var decoded SourceManifest
	if err = json.Unmarshal(raw, &decoded); err != nil || decoded.Digest() != manifest.Digest() {
		t.Fatalf("decoded=%+v err=%v", decoded, err)
	}
	var wire map[string]any
	if err = json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	wire["unknown"] = true
	tampered, err := json.Marshal(wire)
	if err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(tampered, &decoded); err == nil {
		t.Fatal("Source Manifest accepted an unknown field")
	}
	copySpec := manifest.Spec()
	copySpec.Files[0].SHA256 = SourceFileDigest([]byte("tampered"))
	if manifest.Spec().Files[0].SHA256 == copySpec.Files[0].SHA256 {
		t.Fatal("Source Manifest Spec leaked its mutable file slice")
	}
}

func TestSourceManifestBindingRequiresDigestAndCommit(t *testing.T) {
	source := sourceManifestFixture(t)
	spec := testManifestSpec("binding", "binding")
	spec.AgentSourceDigest = source.Digest()
	spec.AgentBinaryCommit = source.SourceCommit()
	manifest, err := NewManifest(spec)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateSourceManifestBinding(manifest, source); err != nil {
		t.Fatal(err)
	}
	other := sourceManifestFixture(t)
	otherSpec := other.Spec()
	otherSpec.SourceCommit = "commit-2"
	other, err = NewSourceManifest(otherSpec)
	if err != nil {
		t.Fatal(err)
	}
	if err = ValidateSourceManifestBinding(manifest, other); err == nil {
		t.Fatal("Release Manifest accepted another Source Manifest")
	}
}
