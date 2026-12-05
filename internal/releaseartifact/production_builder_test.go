package releaseartifact

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestProductionBuilderBuildsOnlyFromVerifiedSnapshot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "source")
	if err := os.MkdirAll(filepath.Join(root, "cmd", "agent"), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		"go.mod":                                 "module example.test/agent\n\ngo 1.25.0\n",
		"go.sum":                                 "",
		filepath.Join("cmd", "agent", "main.go"): "package main\nimport \"fmt\"\nfunc main(){fmt.Print(\"snapshot-build\")}\n",
	} {
		if err := os.WriteFile(filepath.Join(root, path), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTestCommand(t, root, "git", "init", "-q")
	runTestCommand(t, root, "git", "config", "user.email", "release@example.test")
	runTestCommand(t, root, "git", "config", "user.name", "Release Test")
	runTestCommand(t, root, "git", "add", "go.mod", "go.sum", "cmd/agent/main.go")
	runTestCommand(t, root, "git", "commit", "-qm", "fixture")

	builder, err := NewProductionBuilder(HermeticBuildCommandRunner{}, 4)
	if err != nil {
		t.Fatal(err)
	}
	candidateDirectory := filepath.Join(t.TempDir(), "candidate")
	candidate, err := builder.Build(t.Context(), root, "./cmd/agent", candidateDirectory)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Directory != candidateDirectory || candidate.Source.Digest() != candidate.Provenance.Spec().SourceManifestDigest {
		t.Fatalf("candidate binding=%+v", candidate)
	}
	output, err := exec.CommandContext(t.Context(), candidate.BinaryPath).Output()
	if err != nil || string(output) != "snapshot-build" {
		t.Fatalf("built binary output=%q err=%v", output, err)
	}
	if err = (ProductionCandidateVerifier{}).Verify(candidateDirectory); err != nil {
		t.Fatal(err)
	}
	extraPath := filepath.Join(candidateDirectory, "unbound.txt")
	if err = os.WriteFile(extraPath, []byte("unbound"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = (ProductionCandidateVerifier{}).Verify(candidateDirectory); err == nil || !strings.Contains(err.Error(), "unexpected artifact") {
		t.Fatalf("unbound candidate artifact was accepted: %v", err)
	}
	if err = os.Remove(extraPath); err != nil {
		t.Fatal(err)
	}
	if _, err = builder.Build(t.Context(), root, "./cmd/agent", candidateDirectory); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("existing candidate was overwritten: %v", err)
	}
	file, err := os.OpenFile(candidate.BinaryPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString("tampered"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
	if err = (ProductionCandidateVerifier{}).Verify(candidateDirectory); err == nil || !strings.Contains(err.Error(), "does not match Build Provenance") {
		t.Fatalf("tampered binary was accepted: %v", err)
	}
}

func TestCurrentRepositoryProductionCandidate(t *testing.T) {
	if os.Getenv("DOMAINRY_VERIFY_CURRENT_PRODUCTION_BUILD") != "1" {
		t.Skip("set DOMAINRY_VERIFY_CURRENT_PRODUCTION_BUILD=1 for the repository build acceptance")
	}
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	builder, err := NewProductionBuilder(HermeticBuildCommandRunner{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := builder.Build(t.Context(), root, "./cmd/domainry-agent", filepath.Join(t.TempDir(), "candidate"))
	if err != nil {
		t.Fatal(err)
	}
	if err = (ProductionCandidateVerifier{}).Verify(candidate.Directory); err != nil {
		t.Fatal(err)
	}
	t.Logf("source_files=%d source_digest=%s binary_digest=%s provenance_digest=%s", candidate.Provenance.Spec().SourceFileCount, candidate.Source.Digest(), candidate.Provenance.Spec().BinarySHA256, candidate.Provenance.Digest())
}

func runTestCommand(t *testing.T, directory, name string, arguments ...string) {
	t.Helper()
	command := exec.CommandContext(t.Context(), name, arguments...)
	command.Dir = directory
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("run %s: %v: %s", name, err, output)
	}
}
