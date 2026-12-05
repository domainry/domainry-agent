package releaseartifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/buildinfo"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

const (
	ProductionBinaryName          = "domainry-agent"
	ProductionSourceManifestName  = "source-manifest.json"
	ProductionBuildProvenanceName = "build-provenance.json"
)

var productionBuildFlags = []string{"-trimpath", "-buildvcs=false", "-mod=readonly"}

// ProductionBuildPolicy is the single source of truth for the build command
// identity accepted by the builder, Release Manifest verifier and startup.
type ProductionBuildPolicy struct{}

func (ProductionBuildPolicy) Flags() []string {
	return append([]string(nil), productionBuildFlags...)
}

func (ProductionBuildPolicy) CommandDigest(mainPackage string) (string, error) {
	return productionCommandDigest(mainPackage)
}

func (policy ProductionBuildPolicy) Validate(source releasegovernance.SourceManifest, provenance releasegovernance.BuildProvenance) error {
	if err := releasegovernance.ValidateBuildProvenanceBinding(source, provenance); err != nil {
		return err
	}
	spec := provenance.Spec()
	wantDigest, err := policy.CommandDigest(source.MainPackage())
	if err != nil {
		return err
	}
	wantFlags := policy.Flags()
	if len(spec.BuildFlags) != len(wantFlags) {
		return fmt.Errorf("Production Build Provenance flags do not match policy")
	}
	for index := range wantFlags {
		if spec.BuildFlags[index] != wantFlags[index] {
			return fmt.Errorf("Production Build Provenance flag %d does not match policy", index)
		}
	}
	if spec.BuildCommandDigest != wantDigest || spec.GOOS != runtime.GOOS || spec.GOARCH != runtime.GOARCH || spec.CGOEnabled {
		return fmt.Errorf("Production Build Provenance environment does not match policy")
	}
	return nil
}

// HermeticBuildCommandRunner fixes the build-affecting tenant and CGO
// switches for both go-list input discovery and go-build execution.
type HermeticBuildCommandRunner struct{}

func (HermeticBuildCommandRunner) Run(ctx context.Context, directory, name string, arguments ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, arguments...)
	command.Dir = directory
	command.Env = environmentWithout(
		"GOWORK", "CGO_ENABLED", "GOENV", "GOFLAGS", "GOEXPERIMENT", "GOOS", "GOARCH", "GOTOOLCHAIN",
		"GO386", "GOAMD64", "GOARM", "GOARM64", "GOMIPS", "GOMIPS64", "GOPPC64", "GORISCV64", "GOWASM",
	)
	command.Env = append(command.Env,
		"GOWORK=off", "CGO_ENABLED=0", "GOENV=off", "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH, "GOTOOLCHAIN=local",
	)
	output, err := command.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("run hermetic %s: %w: %s", name, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("run hermetic %s: %w", name, err)
	}
	return output, nil
}

type ProductionBuilder struct {
	runner  CommandRunner
	sources *SourceManifestBuilder
	policy  ProductionBuildPolicy
	workers int
}

func NewProductionBuilder(runner CommandRunner, workers int) (*ProductionBuilder, error) {
	if runner == nil {
		return nil, fmt.Errorf("Production build command runner is required")
	}
	if workers < 1 {
		workers = min(runtime.GOMAXPROCS(0), 8)
	}
	sources, err := NewSourceManifestBuilder(runner, workers)
	if err != nil {
		return nil, err
	}
	return &ProductionBuilder{runner: runner, sources: sources, policy: ProductionBuildPolicy{}, workers: workers}, nil
}

type ProductionCandidate struct {
	Directory      string                            `json:"directory"`
	BinaryPath     string                            `json:"binary_path"`
	SourcePath     string                            `json:"source_manifest_path"`
	ProvenancePath string                            `json:"build_provenance_path"`
	Source         releasegovernance.SourceManifest  `json:"source_manifest"`
	Provenance     releasegovernance.BuildProvenance `json:"build_provenance"`
}

// Build copies every Source Manifest input into a private snapshot, verifies
// it while copying, runs one go-build against only that snapshot, and then
// publishes the binary + source + provenance as one candidate directory.
func (builder *ProductionBuilder) Build(ctx context.Context, root, mainPackage, candidateDirectory string) (_ ProductionCandidate, returnErr error) {
	if builder == nil || builder.runner == nil || builder.sources == nil {
		return ProductionCandidate{}, fmt.Errorf("Production builder is unavailable")
	}
	root, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return ProductionCandidate{}, fmt.Errorf("resolve Production build root: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return ProductionCandidate{}, fmt.Errorf("resolve physical Production build root: %w", err)
	}
	if strings.TrimSpace(candidateDirectory) == "" {
		return ProductionCandidate{}, fmt.Errorf("Production candidate directory is required")
	}
	candidateDirectory, err = filepath.Abs(strings.TrimSpace(candidateDirectory))
	if err != nil || candidateDirectory == root || candidateDirectory == filepath.Dir(candidateDirectory) {
		return ProductionCandidate{}, fmt.Errorf("resolve Production candidate directory: %w", err)
	}
	if _, err = os.Lstat(candidateDirectory); err == nil {
		return ProductionCandidate{}, fmt.Errorf("Production candidate directory already exists: %s", candidateDirectory)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ProductionCandidate{}, fmt.Errorf("inspect Production candidate directory: %w", err)
	}
	source, err := builder.sources.Build(ctx, root, mainPackage)
	if err != nil {
		return ProductionCandidate{}, fmt.Errorf("build Production Source Manifest: %w", err)
	}
	snapshotDirectory, err := os.MkdirTemp("", "domainry-agent-source-snapshot-")
	if err != nil {
		return ProductionCandidate{}, fmt.Errorf("create Production source snapshot: %w", err)
	}
	defer func() {
		if cleanupErr := os.RemoveAll(snapshotDirectory); cleanupErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove Production source snapshot: %w", cleanupErr))
		}
	}()
	if err = builder.copySourceSnapshot(ctx, root, snapshotDirectory, source); err != nil {
		return ProductionCandidate{}, err
	}
	parent := filepath.Dir(candidateDirectory)
	if err = os.MkdirAll(parent, 0o755); err != nil {
		return ProductionCandidate{}, fmt.Errorf("create Production candidate parent: %w", err)
	}
	stage, err := os.MkdirTemp(parent, ".domainry-agent-candidate-")
	if err != nil {
		return ProductionCandidate{}, fmt.Errorf("create Production candidate stage: %w", err)
	}
	published := false
	defer func() {
		if published {
			return
		}
		if cleanupErr := os.RemoveAll(stage); cleanupErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove Production candidate stage: %w", cleanupErr))
		}
	}()
	binaryPath := filepath.Join(stage, ProductionBinaryName)
	arguments := append([]string{"build"}, builder.policy.Flags()...)
	arguments = append(arguments, "-o", binaryPath, source.MainPackage())
	if _, err = builder.runner.Run(ctx, snapshotDirectory, "go", arguments...); err != nil {
		return ProductionCandidate{}, fmt.Errorf("build Production binary from source snapshot: %w", err)
	}
	buildInfo, err := buildinfo.ReadFile(binaryPath)
	if err != nil {
		return ProductionCandidate{}, fmt.Errorf("read Production binary build info: %w", err)
	}
	if strings.TrimSpace(buildInfo.GoVersion) != source.Spec().GoVersion {
		return ProductionCandidate{}, fmt.Errorf("Production binary Go toolchain %q does not match Source Manifest %q", buildInfo.GoVersion, source.Spec().GoVersion)
	}
	binary, err := hashSourceFile(sourcePath{absolute: binaryPath, relative: ProductionBinaryName, category: "source"})
	if err != nil {
		return ProductionCandidate{}, fmt.Errorf("hash Production binary: %w", err)
	}
	commandDigest, err := builder.policy.CommandDigest(source.MainPackage())
	if err != nil {
		return ProductionCandidate{}, err
	}
	sourceSpec := source.Spec()
	var sourceBytes int64
	for _, file := range sourceSpec.Files {
		sourceBytes += file.Bytes
	}
	provenance, err := releasegovernance.NewBuildProvenance(releasegovernance.BuildProvenanceSpec{
		Version: releasegovernance.BuildProvenanceVersion, SourceManifestDigest: source.Digest(), SourceCommit: source.SourceCommit(),
		MainPackage: source.MainPackage(), GoVersion: sourceSpec.GoVersion, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, CGOEnabled: false,
		BuildFlags: builder.policy.Flags(), BuildCommandDigest: commandDigest,
		SourceFileCount: len(sourceSpec.Files), SourceBytes: sourceBytes, BinarySHA256: binary.SHA256, BinaryBytes: binary.Bytes,
	})
	if err != nil {
		return ProductionCandidate{}, err
	}
	if err = writeExclusiveJSON(filepath.Join(stage, ProductionSourceManifestName), source); err != nil {
		return ProductionCandidate{}, err
	}
	if err = writeExclusiveJSON(filepath.Join(stage, ProductionBuildProvenanceName), provenance); err != nil {
		return ProductionCandidate{}, err
	}
	if err = os.Chmod(binaryPath, 0o755); err != nil {
		return ProductionCandidate{}, fmt.Errorf("set Production binary mode: %w", err)
	}
	if err = os.Chmod(stage, 0o755); err != nil {
		return ProductionCandidate{}, fmt.Errorf("set Production candidate directory mode: %w", err)
	}
	if err = (ProductionCandidateVerifier{}).Verify(stage); err != nil {
		return ProductionCandidate{}, fmt.Errorf("verify staged Production candidate: %w", err)
	}
	if _, err = os.Lstat(candidateDirectory); err == nil {
		return ProductionCandidate{}, fmt.Errorf("Production candidate directory appeared during build: %s", candidateDirectory)
	} else if !errors.Is(err, os.ErrNotExist) {
		return ProductionCandidate{}, fmt.Errorf("reinspect Production candidate directory: %w", err)
	}
	if err = os.Rename(stage, candidateDirectory); err != nil {
		return ProductionCandidate{}, fmt.Errorf("publish Production candidate directory: %w", err)
	}
	published = true
	candidate := ProductionCandidate{
		Directory: candidateDirectory, BinaryPath: filepath.Join(candidateDirectory, ProductionBinaryName),
		SourcePath: filepath.Join(candidateDirectory, ProductionSourceManifestName), ProvenancePath: filepath.Join(candidateDirectory, ProductionBuildProvenanceName),
		Source: source, Provenance: provenance,
	}
	return candidate, nil
}

func productionCommandDigest(mainPackage string) (string, error) {
	raw, err := json.Marshal(struct {
		Command     string   `json:"command"`
		Flags       []string `json:"flags"`
		Output      string   `json:"output"`
		MainPackage string   `json:"main_package"`
		Environment []string `json:"environment"`
	}{
		Command: "go build", Flags: productionBuildFlags, Output: ProductionBinaryName, MainPackage: mainPackage,
		Environment: []string{"GOWORK=off", "CGO_ENABLED=0", "GOENV=off", "GOOS=" + runtime.GOOS, "GOARCH=" + runtime.GOARCH, "GOTOOLCHAIN=local"},
	})
	if err != nil {
		return "", fmt.Errorf("encode Production build command identity: %w", err)
	}
	return releasegovernance.SourceFileDigest(raw), nil
}

func (builder *ProductionBuilder) copySourceSnapshot(ctx context.Context, root, target string, manifest releasegovernance.SourceManifest) error {
	files := manifest.Spec().Files
	jobs := make(chan int)
	failures := make(chan error, len(files))
	var workers sync.WaitGroup
	workers.Add(min(builder.workers, len(files)))
	for range min(builder.workers, len(files)) {
		go func() {
			defer workers.Done()
			for index := range jobs {
				if err := copySourceSnapshotFile(root, target, files[index]); err != nil {
					failures <- err
				}
			}
		}()
	}
	go func() {
		defer close(jobs)
		for index := range files {
			select {
			case jobs <- index:
			case <-ctx.Done():
				return
			}
		}
	}()
	workers.Wait()
	close(failures)
	var joined error
	for failure := range failures {
		joined = errors.Join(joined, failure)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		joined = errors.Join(joined, fmt.Errorf("copy Production source snapshot: %w", ctxErr))
	}
	return joined
}

func copySourceSnapshotFile(root, target string, expected releasegovernance.SourceFile) (returnErr error) {
	sourcePath := filepath.Join(root, filepath.FromSlash(expected.Path))
	targetPath := filepath.Join(target, filepath.FromSlash(expected.Path))
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o755); err != nil {
		return fmt.Errorf("create Production snapshot directory for %s: %w", expected.Path, err)
	}
	source, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("open Production source %s: %w", expected.Path, err)
	}
	defer func() {
		if closeErr := source.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Production source %s: %w", expected.Path, closeErr))
		}
	}()
	targetFile, err := os.OpenFile(targetPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create Production snapshot %s: %w", expected.Path, err)
	}
	defer func() {
		if closeErr := targetFile.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Production snapshot %s: %w", expected.Path, closeErr))
		}
	}()
	hash := sha256.New()
	written, err := io.Copy(io.MultiWriter(targetFile, hash), source)
	if err != nil {
		return fmt.Errorf("copy Production source %s: %w", expected.Path, err)
	}
	if written != expected.Bytes || hex.EncodeToString(hash.Sum(nil)) != expected.SHA256 {
		return fmt.Errorf("Production source %s changed after Source Manifest capture", expected.Path)
	}
	return nil
}

func writeExclusiveJSON(path string, value any) (returnErr error) {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode Production artifact %s: %w", filepath.Base(path), err)
	}
	raw = append(raw, '\n')
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return fmt.Errorf("create Production artifact %s: %w", path, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Production artifact %s: %w", path, closeErr))
		}
	}()
	if _, err = io.Copy(file, bytes.NewReader(raw)); err != nil {
		return fmt.Errorf("write Production artifact %s: %w", path, err)
	}
	return nil
}

type ProductionCandidateVerifier struct{}

func (ProductionCandidateVerifier) Verify(directory string) error {
	directory = filepath.Clean(strings.TrimSpace(directory))
	entries, err := os.ReadDir(directory)
	if err != nil {
		return fmt.Errorf("read Production candidate directory: %w", err)
	}
	want := map[string]bool{
		ProductionBinaryName: false, ProductionSourceManifestName: false, ProductionBuildProvenanceName: false,
	}
	for _, entry := range entries {
		if _, exists := want[entry.Name()]; !exists {
			return fmt.Errorf("Production candidate contains unexpected artifact %s", entry.Name())
		}
		info, infoErr := entry.Info()
		if infoErr != nil {
			return fmt.Errorf("inspect Production candidate artifact %s: %w", entry.Name(), infoErr)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("Production candidate artifact %s is not a regular file", entry.Name())
		}
		want[entry.Name()] = true
	}
	for name, found := range want {
		if !found {
			return fmt.Errorf("Production candidate artifact %s is missing", name)
		}
	}
	source, err := DecodeSourceManifestFile(filepath.Join(directory, ProductionSourceManifestName))
	if err != nil {
		return err
	}
	provenance, err := DecodeBuildProvenanceFile(filepath.Join(directory, ProductionBuildProvenanceName))
	if err != nil {
		return err
	}
	policy := ProductionBuildPolicy{}
	if err = policy.Validate(source, provenance); err != nil {
		return err
	}
	binary, err := hashSourceFile(sourcePath{absolute: filepath.Join(directory, ProductionBinaryName), relative: ProductionBinaryName, category: "source"})
	if err != nil {
		return err
	}
	spec := provenance.Spec()
	if binary.SHA256 != spec.BinarySHA256 || binary.Bytes != spec.BinaryBytes {
		return fmt.Errorf("Production candidate binary does not match Build Provenance")
	}
	return nil
}

func DecodeBuildProvenanceFile(path string) (releasegovernance.BuildProvenance, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return releasegovernance.BuildProvenance{}, fmt.Errorf("read Build Provenance %s: %w", path, err)
	}
	var provenance releasegovernance.BuildProvenance
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&provenance); err != nil {
		return releasegovernance.BuildProvenance{}, fmt.Errorf("decode Build Provenance %s: %w", path, err)
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("Build Provenance contains multiple JSON values")
		}
		return releasegovernance.BuildProvenance{}, fmt.Errorf("decode Build Provenance %s: %w", path, err)
	}
	return provenance, nil
}
