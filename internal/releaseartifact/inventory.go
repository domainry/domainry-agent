package releaseartifact

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

const CandidateInventoryVersion = 2

type CandidateInventoryEntry struct {
	Path                   string   `json:"path"`
	PreviousPath           string   `json:"previous_path,omitempty"`
	Category               string   `json:"category"`
	Status                 string   `json:"status"`
	SHA256                 string   `json:"sha256,omitempty"`
	Bytes                  int64    `json:"bytes,omitempty"`
	BaselineGitBlobOID     string   `json:"baseline_git_blob_oid,omitempty"`
	BaselineBytes          int64    `json:"baseline_bytes,omitempty"`
	ExactContentCandidates []string `json:"exact_content_candidates,omitempty"`
	DeletionConfirmed      bool     `json:"deletion_confirmed,omitempty"`
	DeletionReason         string   `json:"deletion_reason,omitempty"`
}

type CandidateInventorySpec struct {
	Version            int                       `json:"version"`
	SourceCommit       string                    `json:"source_commit"`
	Worktree           string                    `json:"worktree"`
	GeneratedArtifacts []string                  `json:"generated_artifacts,omitempty"`
	Entries            []CandidateInventoryEntry `json:"entries"`
}

type CandidateInventory struct {
	Digest string `json:"digest"`
	CandidateInventorySpec
}

func NewCandidateInventory(spec CandidateInventorySpec) (CandidateInventory, error) {
	spec.SourceCommit = strings.TrimSpace(spec.SourceCommit)
	if spec.Version != CandidateInventoryVersion || spec.SourceCommit == "" || spec.Worktree != "clean" && spec.Worktree != "dirty" {
		return CandidateInventory{}, fmt.Errorf("release candidate inventory identity is invalid")
	}
	spec.GeneratedArtifacts = canonicalInventoryPaths(spec.GeneratedArtifacts)
	for index, artifact := range spec.GeneratedArtifacts {
		if !validInventoryPath(artifact) || index > 0 && artifact == spec.GeneratedArtifacts[index-1] {
			return CandidateInventory{}, fmt.Errorf("release candidate generated artifact %q is invalid or duplicated", artifact)
		}
	}
	entries := append([]CandidateInventoryEntry(nil), spec.Entries...)
	for index := range entries {
		entry := &entries[index]
		entry.Path = strings.TrimSpace(entry.Path)
		entry.PreviousPath = strings.TrimSpace(entry.PreviousPath)
		entry.BaselineGitBlobOID = strings.ToLower(strings.TrimSpace(entry.BaselineGitBlobOID))
		entry.ExactContentCandidates = canonicalInventoryPaths(entry.ExactContentCandidates)
		entry.DeletionReason = strings.TrimSpace(entry.DeletionReason)
		if !validInventoryPath(entry.Path) || entry.PreviousPath != "" && !validInventoryPath(entry.PreviousPath) || !validInventoryCategory(entry.Category) || !validInventoryStatus(entry.Status) || entry.Bytes < 0 || entry.BaselineBytes < 0 {
			return CandidateInventory{}, fmt.Errorf("release candidate inventory entry %d is invalid", index)
		}
		if entry.Status == "deleted" {
			if entry.SHA256 != "" || entry.Bytes != 0 || !validGitObjectID(entry.BaselineGitBlobOID) || entry.DeletionConfirmed != (entry.DeletionReason != "") {
				return CandidateInventory{}, fmt.Errorf("release candidate deleted entry %q is invalid", entry.Path)
			}
			for candidateIndex, candidate := range entry.ExactContentCandidates {
				if !validInventoryPath(candidate) || candidate == entry.Path || candidateIndex > 0 && candidate == entry.ExactContentCandidates[candidateIndex-1] {
					return CandidateInventory{}, fmt.Errorf("release candidate deleted entry %q exact-content candidate %q is invalid or duplicated", entry.Path, candidate)
				}
			}
		} else if !validInventoryDigest(entry.SHA256) || entry.BaselineGitBlobOID != "" || entry.BaselineBytes != 0 || len(entry.ExactContentCandidates) != 0 || entry.DeletionConfirmed || entry.DeletionReason != "" {
			return CandidateInventory{}, fmt.Errorf("release candidate materialized entry %q is invalid", entry.Path)
		}
	}
	sort.Slice(entries, func(left, right int) bool {
		if entries[left].Category != entries[right].Category {
			return entries[left].Category < entries[right].Category
		}
		return entries[left].Path < entries[right].Path
	})
	for index := 1; index < len(entries); index++ {
		if entries[index].Path == entries[index-1].Path {
			return CandidateInventory{}, fmt.Errorf("release candidate inventory contains duplicate path %q", entries[index].Path)
		}
	}
	spec.Entries = entries
	raw, err := json.Marshal(spec)
	if err != nil {
		return CandidateInventory{}, fmt.Errorf("encode release candidate inventory: %w", err)
	}
	digest := sha256.Sum256(raw)
	return CandidateInventory{Digest: hex.EncodeToString(digest[:]), CandidateInventorySpec: spec}, nil
}

func (inventory CandidateInventory) Valid() bool {
	value, err := NewCandidateInventory(inventory.CandidateInventorySpec)
	return err == nil && value.Digest == inventory.Digest
}

func (inventory CandidateInventory) ReleaseReady() bool {
	if !inventory.Valid() || inventory.Worktree != "clean" {
		return false
	}
	for _, entry := range inventory.Entries {
		if entry.Status == "deleted" && !entry.DeletionConfirmed || entry.Category == "local_temporary" {
			return false
		}
	}
	return true
}

type CandidateInventoryBuilder struct {
	runner *SourceManifestBuilder
}

func NewCandidateInventoryBuilder(runner CommandRunner, workers int) (*CandidateInventoryBuilder, error) {
	sourceBuilder, err := NewSourceManifestBuilder(runner, workers)
	if err != nil {
		return nil, err
	}
	return &CandidateInventoryBuilder{runner: sourceBuilder}, nil
}

// Build takes one NUL-delimited git status snapshot and hashes every
// materialized changed file through the same bounded collection worker pool as
// SourceManifestBuilder. Deletion decisions are explicit caller-owned facts.
// Generated artifacts are named explicitly and omitted from the entry set so
// the inventory cannot recursively hash its own previous contents.
func (builder *CandidateInventoryBuilder) Build(ctx context.Context, root string, deletionReasons map[string]string, generatedArtifacts []string) (CandidateInventory, error) {
	if builder == nil || builder.runner == nil {
		return CandidateInventory{}, fmt.Errorf("release candidate inventory builder is unavailable")
	}
	root, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return CandidateInventory{}, fmt.Errorf("resolve release candidate root: %w", err)
	}
	commitRaw, err := builder.runner.runner.Run(ctx, root, "git", "rev-parse", "HEAD")
	if err != nil {
		return CandidateInventory{}, fmt.Errorf("resolve release candidate commit: %w", err)
	}
	statusRaw, err := builder.runner.runner.Run(ctx, root, "git", "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return CandidateInventory{}, fmt.Errorf("read release candidate worktree: %w", err)
	}
	generatedArtifacts = canonicalInventoryPaths(generatedArtifacts)
	generated := make(map[string]struct{}, len(generatedArtifacts))
	for _, artifact := range generatedArtifacts {
		if !validInventoryPath(artifact) {
			return CandidateInventory{}, fmt.Errorf("release candidate generated artifact %q is invalid", artifact)
		}
		generated[artifact] = struct{}{}
	}
	entries, paths, err := parseCandidateStatus(root, statusRaw, deletionReasons, generated)
	if err != nil {
		return CandidateInventory{}, err
	}
	hasDeletions := false
	for _, entry := range entries {
		if entry.Status == "deleted" {
			hasDeletions = true
			break
		}
	}
	if hasDeletions {
		formatRaw, formatErr := builder.runner.runner.Run(ctx, root, "git", "rev-parse", "--show-object-format")
		if formatErr != nil {
			return CandidateInventory{}, fmt.Errorf("resolve release candidate Git object format: %w", formatErr)
		}
		objectFormat := strings.TrimSpace(string(formatRaw))
		treeRaw, treeErr := builder.runner.runner.Run(ctx, root, "git", "ls-tree", "-r", "-z", "--long", "HEAD")
		if treeErr != nil {
			return CandidateInventory{}, fmt.Errorf("read release candidate baseline tree: %w", treeErr)
		}
		baseline, treeErr := parseInventoryBaselineTree(treeRaw, objectFormat)
		if treeErr != nil {
			return CandidateInventory{}, treeErr
		}
		materialized, hashErr := builder.hashMaterializedFiles(ctx, paths, objectFormat)
		if hashErr != nil {
			return CandidateInventory{}, fmt.Errorf("hash release candidate changes: %w", hashErr)
		}
		if err = applyDeletionEvidence(entries, baseline, materialized); err != nil {
			return CandidateInventory{}, err
		}
	} else if len(paths) != 0 {
		files, hashErr := builder.runner.hashFiles(ctx, paths)
		if hashErr != nil {
			return CandidateInventory{}, fmt.Errorf("hash release candidate changes: %w", hashErr)
		}
		byPath := make(map[string]releasegovernance.SourceFile, len(files))
		for _, file := range files {
			byPath[file.Path] = file
		}
		for index := range entries {
			if file, exists := byPath[entries[index].Path]; exists {
				entries[index].SHA256, entries[index].Bytes = file.SHA256, file.Bytes
			}
		}
	}
	worktree := "clean"
	if len(entries) != 0 {
		worktree = "dirty"
	}
	return NewCandidateInventory(CandidateInventorySpec{
		Version: CandidateInventoryVersion, SourceCommit: strings.TrimSpace(string(commitRaw)), Worktree: worktree,
		GeneratedArtifacts: generatedArtifacts, Entries: entries,
	})
}

type inventoryBaselineFile struct {
	gitBlobOID string
	bytes      int64
}

type inventoryMaterializedFile struct {
	path       string
	sha256     string
	bytes      int64
	gitBlobOID string
}

func parseInventoryBaselineTree(raw []byte, objectFormat string) (map[string]inventoryBaselineFile, error) {
	expectedOIDBytes, err := gitObjectDigestBytes(objectFormat)
	if err != nil {
		return nil, err
	}
	records := bytes.Split(raw, []byte{0})
	files := make(map[string]inventoryBaselineFile, len(records))
	for index, record := range records {
		if len(record) == 0 {
			continue
		}
		metadata, name, found := bytes.Cut(record, []byte{'\t'})
		fields := bytes.Fields(metadata)
		if !found || len(fields) != 4 || string(fields[1]) != "blob" {
			return nil, fmt.Errorf("release candidate baseline tree record %d is invalid", index)
		}
		gitBlobOID := strings.ToLower(string(fields[2]))
		if len(gitBlobOID) != expectedOIDBytes*2 || !validGitObjectID(gitBlobOID) {
			return nil, fmt.Errorf("release candidate baseline tree record %d blob identity is invalid", index)
		}
		fileBytes, parseErr := strconv.ParseInt(string(fields[3]), 10, 64)
		path := filepath.ToSlash(string(name))
		if parseErr != nil || fileBytes < 0 || !validInventoryPath(path) {
			return nil, fmt.Errorf("release candidate baseline tree record %d path or size is invalid", index)
		}
		if _, exists := files[path]; exists {
			return nil, fmt.Errorf("release candidate baseline tree contains duplicate path %q", path)
		}
		files[path] = inventoryBaselineFile{gitBlobOID: gitBlobOID, bytes: fileBytes}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("release candidate baseline tree is empty")
	}
	return files, nil
}

func (builder *CandidateInventoryBuilder) hashMaterializedFiles(ctx context.Context, paths []sourcePath, objectFormat string) ([]inventoryMaterializedFile, error) {
	if _, err := gitObjectDigestBytes(objectFormat); err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, nil
	}
	files := make([]inventoryMaterializedFile, len(paths))
	jobs := make(chan int)
	failures := make(chan error, len(paths))
	var workers sync.WaitGroup
	workerCount := min(builder.runner.workers, len(paths))
	workers.Add(workerCount)
	for range workerCount {
		go func() {
			defer workers.Done()
			for index := range jobs {
				file, err := hashInventoryMaterializedFile(paths[index], objectFormat)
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
		err = errors.Join(err, fmt.Errorf("hash release candidate materialized files: %w", ctxErr))
	}
	if err != nil {
		return nil, err
	}
	return files, nil
}

func hashInventoryMaterializedFile(input sourcePath, objectFormat string) (_ inventoryMaterializedFile, returnErr error) {
	file, err := os.Open(input.absolute)
	if err != nil {
		return inventoryMaterializedFile{}, fmt.Errorf("open release candidate input %s: %w", input.relative, err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close release candidate input %s: %w", input.relative, closeErr))
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return inventoryMaterializedFile{}, fmt.Errorf("inspect release candidate input %s: %w", input.relative, err)
	}
	if !info.Mode().IsRegular() {
		return inventoryMaterializedFile{}, fmt.Errorf("release candidate input %s is not a regular file", input.relative)
	}
	gitHash, err := newGitObjectHasher(objectFormat)
	if err != nil {
		return inventoryMaterializedFile{}, err
	}
	if _, err = fmt.Fprintf(gitHash, "blob %d%c", info.Size(), byte(0)); err != nil {
		return inventoryMaterializedFile{}, fmt.Errorf("initialize release candidate Git blob hash for %s: %w", input.relative, err)
	}
	contentHash := sha256.New()
	written, err := io.Copy(io.MultiWriter(contentHash, gitHash), file)
	if err != nil {
		return inventoryMaterializedFile{}, fmt.Errorf("hash release candidate input %s: %w", input.relative, err)
	}
	if written != info.Size() {
		return inventoryMaterializedFile{}, fmt.Errorf("release candidate input %s changed while hashing", input.relative)
	}
	return inventoryMaterializedFile{
		path: input.relative, sha256: hex.EncodeToString(contentHash.Sum(nil)), bytes: written, gitBlobOID: hex.EncodeToString(gitHash.Sum(nil)),
	}, nil
}

func applyDeletionEvidence(entries []CandidateInventoryEntry, baseline map[string]inventoryBaselineFile, materialized []inventoryMaterializedFile) error {
	materializedByPath := make(map[string]inventoryMaterializedFile, len(materialized))
	candidatesByBlob := make(map[string][]string, len(materialized))
	for _, file := range materialized {
		if _, exists := materializedByPath[file.path]; exists {
			return fmt.Errorf("release candidate materialized files contain duplicate path %q", file.path)
		}
		materializedByPath[file.path] = file
		candidatesByBlob[file.gitBlobOID] = append(candidatesByBlob[file.gitBlobOID], file.path)
	}
	for gitBlobOID := range candidatesByBlob {
		sort.Strings(candidatesByBlob[gitBlobOID])
	}
	for index := range entries {
		entry := &entries[index]
		if entry.Status == "deleted" {
			base, exists := baseline[entry.Path]
			if !exists {
				return fmt.Errorf("release candidate deleted path %q is missing from baseline tree", entry.Path)
			}
			entry.BaselineGitBlobOID = base.gitBlobOID
			entry.BaselineBytes = base.bytes
			entry.ExactContentCandidates = append([]string(nil), candidatesByBlob[base.gitBlobOID]...)
			continue
		}
		file, exists := materializedByPath[entry.Path]
		if !exists {
			return fmt.Errorf("release candidate materialized path %q has no hash result", entry.Path)
		}
		entry.SHA256, entry.Bytes = file.sha256, file.bytes
	}
	return nil
}

func gitObjectDigestBytes(objectFormat string) (int, error) {
	switch strings.TrimSpace(objectFormat) {
	case "sha1":
		return sha1.Size, nil
	case "sha256":
		return sha256.Size, nil
	default:
		return 0, fmt.Errorf("release candidate Git object format %q is unsupported", objectFormat)
	}
}

func newGitObjectHasher(objectFormat string) (hash.Hash, error) {
	switch strings.TrimSpace(objectFormat) {
	case "sha1":
		return sha1.New(), nil
	case "sha256":
		return sha256.New(), nil
	default:
		return nil, fmt.Errorf("release candidate Git object format %q is unsupported", objectFormat)
	}
}

func parseCandidateStatus(root string, raw []byte, deletionReasons map[string]string, generated map[string]struct{}) ([]CandidateInventoryEntry, []sourcePath, error) {
	records := bytes.Split(raw, []byte{0})
	entries := make([]CandidateInventoryEntry, 0, len(records))
	paths := make([]sourcePath, 0, len(records))
	for index := 0; index < len(records); index++ {
		record := records[index]
		if len(record) == 0 {
			continue
		}
		if len(record) < 4 || record[2] != ' ' {
			return nil, nil, fmt.Errorf("release candidate git status record %d is invalid", index)
		}
		code := string(record[:2])
		name := filepath.ToSlash(string(record[3:]))
		entry := CandidateInventoryEntry{Path: name, Category: inventoryCategory(name, code), Status: inventoryStatus(code)}
		if entry.Status == "renamed" || entry.Status == "copied" {
			index++
			if index >= len(records) || len(records[index]) == 0 {
				return nil, nil, fmt.Errorf("release candidate rename %q has no previous path", name)
			}
			entry.PreviousPath = filepath.ToSlash(string(records[index]))
		}
		if _, excluded := generated[name]; excluded {
			continue
		}
		if entry.Status == "deleted" {
			entry.DeletionReason = strings.TrimSpace(deletionReasons[name])
			entry.DeletionConfirmed = entry.DeletionReason != ""
		} else {
			paths = append(paths, sourcePath{absolute: filepath.Join(root, filepath.FromSlash(name)), relative: name, category: "source"})
		}
		entries = append(entries, entry)
	}
	return entries, paths, nil
}

func canonicalInventoryPaths(values []string) []string {
	out := make([]string, len(values))
	for index, value := range values {
		out[index] = filepath.ToSlash(strings.TrimSpace(value))
	}
	sort.Strings(out)
	return out
}

func inventoryStatus(code string) string {
	if code == "??" {
		return "untracked"
	}
	if strings.Contains(code, "R") {
		return "renamed"
	}
	if strings.Contains(code, "C") {
		return "copied"
	}
	if strings.Contains(code, "D") {
		return "deleted"
	}
	if strings.Contains(code, "A") {
		return "added"
	}
	return "modified"
}

func inventoryCategory(name, status string) string {
	lower := strings.ToLower(name)
	switch {
	case strings.Contains(lower, "/generated/") || strings.HasSuffix(lower, ".pb.go") || strings.HasSuffix(lower, "_gen.go") ||
		strings.HasPrefix(lower, "docs/benchmarks/agent-release-source-manifest-") ||
		strings.HasPrefix(lower, "docs/benchmarks/agent-release-candidate-inventory-") ||
		strings.HasPrefix(lower, "docs/benchmarks/agent-evidence-index-") && !strings.Contains(lower, "-spec-"):
		return "generated"
	case strings.HasSuffix(lower, "_test.go"):
		return "test"
	case strings.HasPrefix(lower, "docs/benchmarks/"):
		return "benchmark"
	case strings.HasPrefix(lower, "docs/evidence/"):
		return "evidence"
	case strings.HasPrefix(lower, "docs/") || strings.HasSuffix(lower, ".md"):
		return "documentation"
	case status == "??" && (strings.HasSuffix(lower, ".tmp") || strings.HasSuffix(lower, ".log") || strings.HasSuffix(lower, ".out") || strings.HasSuffix(lower, ".prof") || strings.HasSuffix(lower, ".test") || strings.Contains(lower, "/tmp/")):
		return "local_temporary"
	case strings.HasSuffix(lower, ".go") || lower == "go.mod" || lower == "go.sum" || strings.HasSuffix(lower, ".json") || strings.HasSuffix(lower, ".yaml") || strings.HasSuffix(lower, ".yml") || strings.HasSuffix(lower, ".sql") || strings.HasSuffix(lower, ".txt"):
		return "source"
	default:
		return "other"
	}
}

func validInventoryPath(value string) bool {
	return value != "" && !strings.Contains(value, "\\") && !strings.HasPrefix(value, "/") && path.Clean(value) == value && value != "." && value != ".." && !strings.HasPrefix(value, "../")
}

func validGitObjectID(value string) bool {
	if len(value) != sha1.Size*2 && len(value) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil && strings.ToLower(value) == value
}

func validInventoryCategory(value string) bool {
	switch value {
	case "source", "test", "benchmark", "documentation", "evidence", "generated", "local_temporary", "other":
		return true
	default:
		return false
	}
}

func validInventoryStatus(value string) bool {
	switch value {
	case "modified", "added", "deleted", "renamed", "copied", "untracked":
		return true
	default:
		return false
	}
}

func validInventoryDigest(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}
