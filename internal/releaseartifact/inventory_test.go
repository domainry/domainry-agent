package releaseartifact

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type inventoryRunner struct {
	status []byte
	tree   []byte
	counts *inventoryRunnerCounts
}

type inventoryRunnerCounts struct {
	objectFormat int
	baselineTree int
}

func (runner inventoryRunner) Run(_ context.Context, _ string, name string, arguments ...string) ([]byte, error) {
	if name != "git" {
		return nil, fmt.Errorf("unexpected command %s", name)
	}
	if len(arguments) > 0 && arguments[0] == "rev-parse" {
		if len(arguments) == 2 && arguments[1] == "--show-object-format" {
			if runner.counts != nil {
				runner.counts.objectFormat++
			}
			return []byte("sha1\n"), nil
		}
		return []byte("commit-1\n"), nil
	}
	if len(arguments) > 0 && arguments[0] == "status" {
		return append([]byte(nil), runner.status...), nil
	}
	if len(arguments) > 0 && arguments[0] == "ls-tree" {
		if runner.counts != nil {
			runner.counts.baselineTree++
		}
		return append([]byte(nil), runner.tree...), nil
	}
	return nil, fmt.Errorf("unexpected git arguments %v", arguments)
}

func TestCandidateInventorySeparatesCategoriesAndRequiresDeletionReasons(t *testing.T) {
	root := t.TempDir()
	writeSourceBuilderFile(t, root, "internal/service.go", "package internal\n")
	writeSourceBuilderFile(t, root, "internal/service_test.go", "package internal\n")
	writeSourceBuilderFile(t, root, "docs/benchmarks/result.json", "{}\n")
	writeSourceBuilderFile(t, root, "run.log", "local\n")
	status := strings.Join([]string{
		" M internal/service.go", " M internal/service_test.go", "?? docs/benchmarks/result.json", "?? run.log", " D docs/obsolete.md", "",
	}, "\x00")
	tree := "100644 blob " + strings.Repeat("a", 40) + "      12\tdocs/obsolete.md\x00"
	builder, err := NewCandidateInventoryBuilder(inventoryRunner{status: []byte(status), tree: []byte(tree)}, 4)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := builder.Build(t.Context(), root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !inventory.Valid() || inventory.Worktree != "dirty" || inventory.ReleaseReady() {
		t.Fatalf("inventory=%+v", inventory)
	}
	categories := map[string]int{}
	var deleted CandidateInventoryEntry
	for _, entry := range inventory.Entries {
		categories[entry.Category]++
		if entry.Status == "deleted" {
			deleted = entry
		}
	}
	if categories["source"] != 1 || categories["test"] != 1 || categories["benchmark"] != 1 || categories["local_temporary"] != 1 || categories["documentation"] != 1 {
		t.Fatalf("categories=%v entries=%+v", categories, inventory.Entries)
	}
	if deleted.DeletionConfirmed || deleted.DeletionReason != "" || deleted.BaselineGitBlobOID != strings.Repeat("a", 40) || deleted.BaselineBytes != 12 {
		t.Fatalf("deleted=%+v", deleted)
	}
	confirmed, err := builder.Build(t.Context(), root, map[string]string{"docs/obsolete.md": "superseded by the production hardening TODO"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range confirmed.Entries {
		if entry.Path == "docs/obsolete.md" && (!entry.DeletionConfirmed || entry.DeletionReason == "") {
			t.Fatalf("confirmed deletion=%+v", entry)
		}
	}
}

func TestCandidateInventoryReportsExactContentCandidatesWithoutConfirmingDeletion(t *testing.T) {
	root := t.TempDir()
	content := "package moved\n"
	writeSourceBuilderFile(t, root, "internal/new/location.go", content)
	writeSourceBuilderFile(t, root, "internal/different.go", "package different\n")
	hashed, err := hashInventoryMaterializedFile(sourcePath{absolute: filepath.Join(root, "internal/new/location.go"), relative: "internal/new/location.go", category: "source"}, "sha1")
	if err != nil {
		t.Fatal(err)
	}
	status := strings.Join([]string{" D internal/old/location.go", "?? internal/new/location.go", "?? internal/different.go", ""}, "\x00")
	tree := fmt.Sprintf("100644 blob %s %7d\tinternal/old/location.go\x00", hashed.gitBlobOID, len(content))
	counts := &inventoryRunnerCounts{}
	builder, err := NewCandidateInventoryBuilder(inventoryRunner{status: []byte(status), tree: []byte(tree), counts: counts}, 4)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := builder.Build(t.Context(), root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var deleted CandidateInventoryEntry
	for _, entry := range inventory.Entries {
		if entry.Status == "deleted" {
			deleted = entry
			break
		}
	}
	if deleted.Path != "internal/old/location.go" || deleted.BaselineGitBlobOID != hashed.gitBlobOID || deleted.BaselineBytes != int64(len(content)) || len(deleted.ExactContentCandidates) != 1 || deleted.ExactContentCandidates[0] != "internal/new/location.go" {
		t.Fatalf("deleted=%+v", deleted)
	}
	if deleted.DeletionConfirmed || deleted.DeletionReason != "" {
		t.Fatal("exact content evidence must not confirm a caller-owned deletion decision")
	}
	if counts.objectFormat != 1 || counts.baselineTree != 1 {
		t.Fatalf("git commands object-format=%d baseline-tree=%d", counts.objectFormat, counts.baselineTree)
	}
}

func TestCandidateInventoryDeletionEvidenceUsesFixedGitCommandsAtOneTenAndHundred(t *testing.T) {
	for _, size := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("deletions_%03d", size), func(t *testing.T) {
			root := t.TempDir()
			var status, tree strings.Builder
			for index := range size {
				oldPath := fmt.Sprintf("internal/old/file-%03d.go", index)
				newPath := fmt.Sprintf("internal/new/file-%03d.go", index)
				content := fmt.Sprintf("package moved\n// item %d\n", index)
				writeSourceBuilderFile(t, root, newPath, content)
				hashed, err := hashInventoryMaterializedFile(sourcePath{absolute: filepath.Join(root, filepath.FromSlash(newPath)), relative: newPath, category: "source"}, "sha1")
				if err != nil {
					t.Fatal(err)
				}
				status.WriteString(" D " + oldPath + "\x00?? " + newPath + "\x00")
				fmt.Fprintf(&tree, "100644 blob %s %7d\t%s%c", hashed.gitBlobOID, len(content), oldPath, byte(0))
			}
			counts := &inventoryRunnerCounts{}
			builder, err := NewCandidateInventoryBuilder(inventoryRunner{status: []byte(status.String()), tree: []byte(tree.String()), counts: counts}, 8)
			if err != nil {
				t.Fatal(err)
			}
			inventory, err := builder.Build(t.Context(), root, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			deleted, exactCandidates := 0, 0
			for _, entry := range inventory.Entries {
				if entry.Status == "deleted" {
					deleted++
					exactCandidates += len(entry.ExactContentCandidates)
				}
			}
			if deleted != size || exactCandidates != size || counts.objectFormat != 1 || counts.baselineTree != 1 {
				t.Fatalf("deleted=%d candidates=%d object-format=%d baseline-tree=%d", deleted, exactCandidates, counts.objectFormat, counts.baselineTree)
			}
		})
	}
}

func TestCandidateInventoryCleanWorktreeIsReleaseReady(t *testing.T) {
	root := t.TempDir()
	builder, err := NewCandidateInventoryBuilder(inventoryRunner{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := builder.Build(t.Context(), root, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !inventory.ReleaseReady() || len(inventory.Entries) != 0 {
		t.Fatalf("inventory=%+v", inventory)
	}
}

func TestCandidateInventoryRejectsMissingMaterializedFile(t *testing.T) {
	root := t.TempDir()
	builder, err := NewCandidateInventoryBuilder(inventoryRunner{status: []byte("?? missing.tmp\x00")}, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = builder.Build(t.Context(), root, nil, nil)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Build() = %v, want missing file cause", err)
	}
}

func TestInventoryCategoryUsesRepositoryRelativePaths(t *testing.T) {
	if got := inventoryCategory(filepath.ToSlash("docs/evidence/run.json"), "??"); got != "evidence" {
		t.Fatalf("category=%s", got)
	}
	for _, artifact := range []string{
		"docs/benchmarks/agent-release-source-manifest-2026-12-05.json",
		"docs/benchmarks/agent-release-candidate-inventory-2026-12-05.json",
		"docs/benchmarks/agent-evidence-index-2026-12-05.json",
	} {
		if got := inventoryCategory(artifact, "??"); got != "generated" {
			t.Fatalf("category(%s)=%s", artifact, got)
		}
	}
	if got := inventoryCategory("docs/benchmarks/agent-evidence-index-spec-2026-12-05.json", "??"); got != "benchmark" {
		t.Fatalf("spec category=%s", got)
	}
}

func TestCandidateInventoryExcludesAndRecordsGeneratedArtifacts(t *testing.T) {
	root := t.TempDir()
	generated := "docs/benchmarks/candidate-inventory.json"
	if err := os.MkdirAll(filepath.Join(root, "docs", "benchmarks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(generated)), []byte("old recursive inventory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "main.go"), []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	status := "?? " + generated + "\x00?? main.go\x00"
	builder, err := NewCandidateInventoryBuilder(inventoryRunner{status: []byte(status)}, 2)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := builder.Build(t.Context(), root, nil, []string{generated})
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.GeneratedArtifacts) != 1 || inventory.GeneratedArtifacts[0] != generated || len(inventory.Entries) != 1 || inventory.Entries[0].Path != "main.go" {
		t.Fatalf("inventory=%+v", inventory)
	}
}

func TestCandidateInventoryConsumesGeneratedRenameRecord(t *testing.T) {
	root := t.TempDir()
	writeSourceBuilderFile(t, root, "main.go", "package main\n")
	generated := "docs/benchmarks/candidate-inventory.json"
	status := "R  " + generated + "\x00docs/benchmarks/old-inventory.json\x00?? main.go\x00"
	builder, err := NewCandidateInventoryBuilder(inventoryRunner{status: []byte(status)}, 2)
	if err != nil {
		t.Fatal(err)
	}
	inventory, err := builder.Build(t.Context(), root, nil, []string{generated})
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Entries) != 1 || inventory.Entries[0].Path != "main.go" {
		t.Fatalf("inventory=%+v", inventory)
	}
}
