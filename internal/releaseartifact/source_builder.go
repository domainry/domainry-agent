package releaseartifact

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

type CommandRunner interface {
	Run(context.Context, string, string, ...string) ([]byte, error)
}

type ExecCommandRunner struct{}

func (ExecCommandRunner) Run(ctx context.Context, directory, name string, arguments ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, arguments...)
	command.Dir = directory
	command.Env = environmentWithout("GOWORK")
	command.Env = append(command.Env, "GOWORK=off")
	output, err := command.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return nil, fmt.Errorf("run %s: %w: %s", name, err, strings.TrimSpace(string(exit.Stderr)))
		}
		return nil, fmt.Errorf("run %s: %w", name, err)
	}
	return output, nil
}

type SourceManifestBuilder struct {
	runner  CommandRunner
	workers int
}

func NewSourceManifestBuilder(runner CommandRunner, workers int) (*SourceManifestBuilder, error) {
	if runner == nil {
		return nil, fmt.Errorf("Source Manifest command runner is required")
	}
	if workers < 1 {
		workers = min(runtime.GOMAXPROCS(0), 8)
	}
	return &SourceManifestBuilder{runner: runner, workers: workers}, nil
}

type goListPackage struct {
	Dir          string
	ImportPath   string
	Standard     bool
	Module       *goListModule
	GoFiles      []string
	CgoFiles     []string
	CFiles       []string
	CXXFiles     []string
	MFiles       []string
	HFiles       []string
	SFiles       []string
	SwigFiles    []string
	SwigCXXFiles []string
	SysoFiles    []string
	EmbedFiles   []string
}

type goListModule struct {
	Main bool
	Dir  string
}

type sourcePath struct {
	absolute string
	relative string
	category string
}

// Build resolves the complete main-module input set with one go-list process,
// then hashes files through a bounded worker pool. It exposes no single-file
// build method that a caller could turn into an N+1 command loop.
func (builder *SourceManifestBuilder) Build(ctx context.Context, root, mainPackage string) (releasegovernance.SourceManifest, error) {
	if builder == nil || builder.runner == nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("Source Manifest builder is unavailable")
	}
	root, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("resolve Source Manifest root: %w", err)
	}
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("resolve physical Source Manifest root: %w", err)
	}
	mainPackage = strings.TrimSpace(mainPackage)
	if mainPackage == "" {
		return releasegovernance.SourceManifest{}, fmt.Errorf("Source Manifest main package is required")
	}
	commitRaw, err := builder.runner.Run(ctx, root, "git", "rev-parse", "HEAD")
	if err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("resolve Source Manifest commit: %w", err)
	}
	commit := strings.TrimSpace(string(commitRaw))
	if commit == "" {
		return releasegovernance.SourceManifest{}, fmt.Errorf("Source Manifest commit is empty")
	}
	goVersionRaw, err := builder.runner.Run(ctx, root, "go", "env", "GOVERSION")
	if err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("resolve Source Manifest Go toolchain: %w", err)
	}
	goVersion := strings.TrimSpace(string(goVersionRaw))
	if goVersion == "" {
		return releasegovernance.SourceManifest{}, fmt.Errorf("Source Manifest Go toolchain is empty")
	}
	listRaw, err := builder.runner.Run(ctx, root, "go", "list", "-deps", "-json", mainPackage)
	if err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("resolve production build inputs: %w", err)
	}
	paths, err := decodeBuildInputs(root, listRaw)
	if err != nil {
		return releasegovernance.SourceManifest{}, err
	}
	for _, moduleFile := range []string{"go.mod", "go.sum"} {
		absolute := filepath.Join(root, moduleFile)
		if _, statErr := os.Stat(absolute); statErr != nil {
			return releasegovernance.SourceManifest{}, fmt.Errorf("inspect Source Manifest module file %s: %w", moduleFile, statErr)
		}
		paths = append(paths, sourcePath{absolute: absolute, relative: moduleFile, category: "module"})
	}
	paths = canonicalSourcePaths(paths)
	files, err := builder.hashFiles(ctx, paths)
	if err != nil {
		return releasegovernance.SourceManifest{}, err
	}
	manifest, err := releasegovernance.NewSourceManifest(releasegovernance.SourceManifestSpec{
		Version: releasegovernance.SourceManifestVersion, SourceCommit: commit, MainPackage: mainPackage, GoVersion: goVersion, Files: files,
	})
	if err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("compile Source Manifest: %w", err)
	}
	return manifest, nil
}

func decodeBuildInputs(root string, raw []byte) ([]sourcePath, error) {
	decoder := json.NewDecoder(bufio.NewReader(bytes.NewReader(raw)))
	paths := make([]sourcePath, 0, 512)
	for {
		var current goListPackage
		if err := decoder.Decode(&current); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("decode production build inputs: %w", err)
		}
		if current.Standard || current.Module == nil || !current.Module.Main {
			continue
		}
		packageDirectory, err := filepath.EvalSymlinks(current.Dir)
		if err != nil {
			return nil, fmt.Errorf("resolve physical production package directory %s: %w", current.Dir, err)
		}
		groups := []struct {
			category string
			files    []string
		}{
			{category: "source", files: current.GoFiles}, {category: "source", files: current.CgoFiles},
			{category: "source", files: current.CFiles}, {category: "source", files: current.CXXFiles},
			{category: "source", files: current.MFiles}, {category: "source", files: current.HFiles},
			{category: "source", files: current.SFiles}, {category: "source", files: current.SwigFiles},
			{category: "source", files: current.SwigCXXFiles}, {category: "source", files: current.SysoFiles},
			{category: "embedded", files: current.EmbedFiles},
		}
		for _, group := range groups {
			for _, name := range group.files {
				absolute := filepath.Join(packageDirectory, name)
				relative, err := filepath.Rel(root, absolute)
				if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
					return nil, fmt.Errorf("production build input %s is outside the repository root", absolute)
				}
				paths = append(paths, sourcePath{absolute: absolute, relative: filepath.ToSlash(relative), category: group.category})
			}
		}
	}
	if len(paths) == 0 {
		return nil, fmt.Errorf("production build input set is empty")
	}
	return paths, nil
}

func canonicalSourcePaths(paths []sourcePath) []sourcePath {
	byPath := make(map[string]sourcePath, len(paths))
	for _, item := range paths {
		if previous, exists := byPath[item.relative]; exists && previous.category == "embedded" {
			continue
		}
		byPath[item.relative] = item
	}
	out := make([]sourcePath, 0, len(byPath))
	for _, item := range byPath {
		out = append(out, item)
	}
	sort.Slice(out, func(left, right int) bool { return out[left].relative < out[right].relative })
	return out
}

func (builder *SourceManifestBuilder) hashFiles(ctx context.Context, paths []sourcePath) ([]releasegovernance.SourceFile, error) {
	files := make([]releasegovernance.SourceFile, len(paths))
	jobs := make(chan int)
	failures := make(chan error, len(paths))
	var workers sync.WaitGroup
	workerCount := min(builder.workers, len(paths))
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				file, err := hashSourceFile(paths[index])
				if err != nil {
					failures <- err
					continue
				}
				files[index] = file
			}
		}()
	}
	go func() {
		defer close(jobs)
		for index := range paths {
			select {
			case jobs <- index:
			case <-ctx.Done():
				return
			}
		}
	}()
	workers.Wait()
	close(failures)
	var err error
	for failure := range failures {
		err = errors.Join(err, failure)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = errors.Join(err, fmt.Errorf("hash Source Manifest inputs: %w", ctxErr))
	}
	if err != nil {
		return nil, err
	}
	return files, nil
}

func hashSourceFile(input sourcePath) (_ releasegovernance.SourceFile, returnErr error) {
	file, err := os.Open(input.absolute)
	if err != nil {
		return releasegovernance.SourceFile{}, fmt.Errorf("open Source Manifest input %s: %w", input.relative, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Source Manifest input %s: %w", input.relative, closeErr))
		}
	}()
	hash := sha256.New()
	bytes, err := io.Copy(hash, file)
	if err != nil {
		return releasegovernance.SourceFile{}, fmt.Errorf("hash Source Manifest input %s: %w", input.relative, err)
	}
	return releasegovernance.SourceFile{Path: input.relative, Category: input.category, SHA256: hex.EncodeToString(hash.Sum(nil)), Bytes: bytes}, nil
}

func environmentWithout(names ...string) []string {
	prefixes := make([]string, len(names))
	for index, name := range names {
		prefixes[index] = name + "="
	}
	out := make([]string, 0, len(os.Environ()))
	for _, value := range os.Environ() {
		remove := false
		for _, prefix := range prefixes {
			if strings.HasPrefix(value, prefix) {
				remove = true
				break
			}
		}
		if !remove {
			out = append(out, value)
		}
	}
	return out
}
