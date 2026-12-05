package harness

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func harnessComponent(path string, kind HarnessComponentKind, key string, requires ...HarnessComponentRef) HarnessComponentSpec {
	return HarnessComponentSpec{
		Path: path, Kind: kind, Key: key, Version: "1", PayloadDigest: NewDigest([]byte(path + key)),
		Requires: requires, Capabilities: []string{"z:v1", "a:v1"},
	}
}

func TestHarnessSpecCompilerIsOrderIndependentAndReadOnly(t *testing.T) {
	tool := harnessComponent("tools.read", HarnessComponentTool, "read")
	agent := harnessComponent("agents.default", HarnessComponentAgent, "default", HarnessComponentRef{Kind: HarnessComponentTool, Key: "read", Version: "1"})
	compiler := NewHarnessSpecCompiler()
	first, err := compiler.Compile([]HarnessComponentSpec{agent, tool})
	if err != nil {
		t.Fatal(err)
	}
	second, err := compiler.Compile([]HarnessComponentSpec{tool, agent})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Valid() || first.Digest() != second.Digest() {
		t.Fatalf("Harness Spec digest depends on input order: first=%q second=%q", first.Digest(), second.Digest())
	}
	components := first.Components()
	components[0].capabilities[0] = "mutated"
	resolved, found := first.Resolve(agentReference(agent))
	if !found || !slices.Equal(resolved.Capabilities(), []string{"a:v1", "z:v1"}) {
		t.Fatalf("Harness Spec exposed mutable state: found=%v capabilities=%v", found, resolved.Capabilities())
	}
}

func TestHarnessSpecCompilerReportsAllItemAndReferenceDiagnostics(t *testing.T) {
	compiler := NewHarnessSpecCompiler()
	invalid := harnessComponent("tools[0]", HarnessComponentTool, "")
	duplicate := harnessComponent("tools[2]", HarnessComponentTool, "read")
	missing := harnessComponent("agents.default", HarnessComponentAgent, "default", HarnessComponentRef{Kind: HarnessComponentSkill, Key: "missing", Version: "1"})
	_, err := compiler.Compile([]HarnessComponentSpec{
		invalid,
		harnessComponent("tools[1]", HarnessComponentTool, "read"),
		duplicate,
		missing,
	})
	if !errors.Is(err, ErrHarnessSpecInvalid) {
		t.Fatalf("Harness Spec error = %v", err)
	}
	for _, evidence := range []string{"tools[0]", "tools[2] duplicate tool:read@1", "agents.default", "skill:missing@1"} {
		if !strings.Contains(err.Error(), evidence) {
			t.Errorf("Harness Spec diagnostics omitted %q: %v", evidence, err)
		}
	}
}

func TestHarnessSpecCompileBatchPreservesItemIdentity(t *testing.T) {
	results := NewHarnessSpecCompiler().CompileBatch([]HarnessComponentSpec{
		harnessComponent("tools.read", HarnessComponentTool, "read"),
		harnessComponent("tools.invalid", HarnessComponentTool, ""),
	})
	if len(results) != 2 || results[0].Index != 0 || results[0].Path != "tools.read" || results[0].Err != nil || results[1].Index != 1 || results[1].Path != "tools.invalid" || results[1].Err == nil {
		t.Fatalf("batch compilation lost item identity: %+v", results)
	}
}

func agentReference(spec HarnessComponentSpec) HarnessComponentRef {
	return HarnessComponentRef{Kind: spec.Kind, Key: spec.Key, Version: spec.Version}
}
