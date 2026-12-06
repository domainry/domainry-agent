package releaseartifact

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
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
	if spec := candidate.Provenance.Spec(); spec.DependencyCount != 0 || spec.DependencyGraphDigest == "" {
		t.Fatalf("candidate dependency identity=%+v", spec)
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

func TestProductionBuilderPreservesDependencyPreparationFailure(t *testing.T) {
	cause := errors.New("dependency download failed")
	builder, err := NewProductionBuilder(productionDependencyFailureRunner{cause: cause}, 1)
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	_, err = builder.Build(t.Context(), root, "./cmd/agent", filepath.Join(t.TempDir(), "candidate"))
	if !errors.Is(err, cause) {
		t.Fatalf("Build() error=%v, want dependency verification cause", err)
	}
}

func TestProductionDependencyIdentityIsCanonicalAndRejectsReplacements(t *testing.T) {
	const sum = "h1:1RLvQDyJZbNq7u7ckSHu9QLKYi8jLkfDw3vmSK3M57Q="
	left, err := productionDependencyIdentity(&debug.BuildInfo{Deps: []*debug.Module{
		{Path: "example.test/b", Version: "v1.0.0", Sum: sum},
		{Path: "example.test/a", Version: "v1.0.0", Sum: sum},
	}})
	if err != nil {
		t.Fatal(err)
	}
	right, err := productionDependencyIdentity(&debug.BuildInfo{Deps: []*debug.Module{
		{Path: "example.test/a", Version: "v1.0.0", Sum: sum},
		{Path: "example.test/b", Version: "v1.0.0", Sum: sum},
	}})
	if err != nil || left != right || left.Count != 2 {
		t.Fatalf("left=%+v right=%+v err=%v", left, right, err)
	}
	_, err = productionDependencyIdentity(&debug.BuildInfo{Deps: []*debug.Module{{
		Path: "example.test/a", Version: "v1.0.0", Sum: sum, Replace: &debug.Module{Path: "../a"},
	}}})
	if err == nil {
		t.Fatal("Production dependency graph accepted a replaced module")
	}
}

func TestProductionBuildCacheCleanupHandlesReadOnlyModuleDirectories(t *testing.T) {
	root := t.TempDir()
	moduleCache := filepath.Join(t.TempDir(), "module-cache")
	readOnlyDirectory := filepath.Join(moduleCache, "example.test", "module@v1.0.0")
	if err := os.MkdirAll(readOnlyDirectory, 0o755); err != nil {
		t.Fatal(err)
	}
	readOnlyFile := filepath.Join(readOnlyDirectory, "module.go")
	if err := os.WriteFile(readOnlyFile, []byte("package module\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnlyDirectory, 0o555); err != nil {
		t.Fatal(err)
	}
	buildCache := filepath.Join(t.TempDir(), "build-cache")
	if err := os.MkdirAll(buildCache, 0o755); err != nil {
		t.Fatal(err)
	}
	runner := (HermeticBuildCommandRunner{}).WithBuildCaches(moduleCache, buildCache)
	if err := cleanupProductionBuildCaches(t.Context(), runner, root, moduleCache, buildCache); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{moduleCache, buildCache} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Production cache %s survived cleanup: %v", path, err)
		}
	}
}

type productionDependencyFailureRunner struct{ cause error }

func (runner productionDependencyFailureRunner) WithBuildCaches(string, string) ProductionCommandRunner {
	return runner
}

func (runner productionDependencyFailureRunner) Run(context.Context, string, string, ...string) ([]byte, error) {
	return nil, runner.cause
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
