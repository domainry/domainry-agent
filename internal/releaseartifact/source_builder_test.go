package releaseartifact

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

type sourceBuilderRunner struct {
	commit string
	list   []byte
	calls  []string
}

func (runner *sourceBuilderRunner) Run(_ context.Context, _ string, name string, arguments ...string) ([]byte, error) {
	runner.calls = append(runner.calls, name+" "+fmt.Sprint(arguments))
	switch name {
	case "git":
		return []byte(runner.commit + "\n"), nil
	case "go":
		if len(arguments) == 2 && arguments[0] == "env" && arguments[1] == "GOVERSION" {
			return []byte("go1.25.4\n"), nil
		}
		return append([]byte(nil), runner.list...), nil
	default:
		return nil, fmt.Errorf("unexpected command %s", name)
	}
}

func TestSourceManifestBuilderUsesOneGoListAndHashesCompleteInputSet(t *testing.T) {
	root := t.TempDir()
	writeSourceBuilderFile(t, root, "go.mod", "module example.test/agent\n")
	writeSourceBuilderFile(t, root, "go.sum", "sum\n")
	writeSourceBuilderFile(t, root, "cmd/agent/main.go", "package main\n")
	writeSourceBuilderFile(t, root, "internal/prompt.txt", "prompt")
	packages := []goListPackage{
		{Dir: filepath.Join(root, "cmd", "agent"), ImportPath: "example.test/agent/cmd/agent", Module: &goListModule{Main: true, Dir: root}, GoFiles: []string{"main.go"}},
		{Dir: filepath.Join(root, "internal"), ImportPath: "example.test/agent/internal", Module: &goListModule{Main: true, Dir: root}, EmbedFiles: []string{"prompt.txt"}},
		{Dir: "/goroot/src/context", ImportPath: "context", Standard: true},
	}
	var list []byte
	for _, current := range packages {
		raw, err := json.Marshal(current)
		if err != nil {
			t.Fatal(err)
		}
		list = append(list, raw...)
	}
	runner := &sourceBuilderRunner{commit: "commit-1", list: list}
	builder, err := NewSourceManifestBuilder(runner, 4)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := builder.Build(t.Context(), root, "./cmd/agent")
	if err != nil {
		t.Fatal(err)
	}
	if !manifest.Valid() || manifest.SourceCommit() != "commit-1" || manifest.MainPackage() != "./cmd/agent" {
		t.Fatalf("manifest=%+v", manifest)
	}
	files := manifest.Spec().Files
	if len(files) != 4 || files[0].Path != "cmd/agent/main.go" || files[0].Category != "source" || files[1].Path != "go.mod" || files[1].Category != "module" || files[2].Path != "go.sum" || files[3].Path != "internal/prompt.txt" || files[3].Category != "embedded" {
		t.Fatalf("files=%+v", files)
	}
	if len(runner.calls) != 3 {
		t.Fatalf("command calls=%v, want one git, one go env and one go list", runner.calls)
	}
}

func TestSourceManifestBuilderJoinsParallelFileFailures(t *testing.T) {
	root := t.TempDir()
	writeSourceBuilderFile(t, root, "go.mod", "module example.test/agent\n")
	writeSourceBuilderFile(t, root, "go.sum", "sum\n")
	current := goListPackage{Dir: root, ImportPath: "example.test/agent", Module: &goListModule{Main: true, Dir: root}, GoFiles: []string{"missing-a.go", "missing-b.go"}}
	list, err := json.Marshal(current)
	if err != nil {
		t.Fatal(err)
	}
	builder, err := NewSourceManifestBuilder(&sourceBuilderRunner{commit: "commit-1", list: list}, 2)
	if err != nil {
		t.Fatal(err)
	}
	_, err = builder.Build(t.Context(), root, ".")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Build() = %v, want joined file causes", err)
	}
}

func writeSourceBuilderFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
