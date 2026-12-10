package architecturemetrics

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestBuildReportsDeterministicDependencyAndSurfaceMetrics(t *testing.T) {
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "go.mod"), "module example.com/report\n\ngo 1.26.0\n")
	writeFixture(t, filepath.Join(root, "a", "a.go"), `package a
import (
	"fmt"
	"example.com/report/b"
)
type base interface { Read(); Write() }
type combined interface { base; Close() error }
type state struct { first int; second, third string }
func NewService(first, second int, third string) *state { fmt.Print(b.Value); return nil }
`)
	writeFixture(t, filepath.Join(root, "a", "a_test.go"), "package a\nfunc TestPlaceholder() {}\n")
	writeFixture(t, filepath.Join(root, "b", "b.go"), "package b\nconst Value = 1\n")

	first, err := Build(root)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Build(root)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(first, second) || first.SourceSHA256 == "" || len(first.Packages) != 2 {
		t.Fatalf("non-deterministic report first=%+v second=%+v", first, second)
	}
	application := first.Packages[0]
	if application.Path != "example.com/report/a" || application.ProductionFiles != 1 || application.TestFiles != 1 || application.FanOut != 2 ||
		!reflect.DeepEqual(application.LocalFanOut, []string{"example.com/report/b"}) || len(application.LocalFanIn) != 0 {
		t.Fatalf("package metrics=%+v", application)
	}
	if got := application.Interfaces; len(got) != 2 || got[1].Name != "combined" || got[1].DirectMembers != 2 || got[1].ExpandedLocalMethods != 3 {
		t.Fatalf("interface metrics=%+v", got)
	}
	if got := application.Structs; len(got) != 1 || got[0] != (StructMetric{Name: "state", Fields: 3}) {
		t.Fatalf("struct metrics=%+v", got)
	}
	if got := application.Constructors; len(got) != 1 || got[0] != (ConstructorMetric{Name: "NewService", Dependencies: 3}) {
		t.Fatalf("constructor metrics=%+v", got)
	}
	if incoming := first.Packages[1].LocalFanIn; !reflect.DeepEqual(incoming, []string{"example.com/report/a"}) {
		t.Fatalf("local fan-in=%v", incoming)
	}
}

func TestBuildRequiresModuleRoot(t *testing.T) {
	if _, err := Build(t.TempDir()); err == nil {
		t.Fatal("missing go.mod was accepted")
	}
}

func writeFixture(t *testing.T, path, value string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
		t.Fatal(err)
	}
}
