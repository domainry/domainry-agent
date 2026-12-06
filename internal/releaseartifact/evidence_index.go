package releaseartifact

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

const EvidenceIndexVersion = 1

type EvidenceArtifactSpec struct {
	Path                 string   `json:"path"`
	Kind                 string   `json:"kind"`
	Command              string   `json:"command"`
	Inputs               []string `json:"inputs,omitempty"`
	SourceCommit         string   `json:"source_commit,omitempty"`
	SourceManifestDigest string   `json:"source_manifest_digest,omitempty"`
}

type EvidenceIndexSpec struct {
	Version int                    `json:"version"`
	Entries []EvidenceArtifactSpec `json:"entries"`
}

type EvidenceInput struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type EvidenceArtifact struct {
	Path                 string          `json:"path"`
	Kind                 string          `json:"kind"`
	SHA256               string          `json:"sha256"`
	Bytes                int64           `json:"bytes"`
	Command              string          `json:"command"`
	Inputs               []EvidenceInput `json:"inputs,omitempty"`
	SourceCommit         string          `json:"source_commit,omitempty"`
	SourceManifestDigest string          `json:"source_manifest_digest,omitempty"`
	SourceIdentityKnown  bool            `json:"source_identity_known"`
}

type EvidenceIndex struct {
	Digest  string             `json:"digest"`
	Version int                `json:"version"`
	Entries []EvidenceArtifact `json:"entries"`
}

func NewEvidenceIndex(version int, entries []EvidenceArtifact) (EvidenceIndex, error) {
	if version != EvidenceIndexVersion || len(entries) == 0 {
		return EvidenceIndex{}, fmt.Errorf("release evidence index identity is invalid")
	}
	entries = append([]EvidenceArtifact(nil), entries...)
	for index := range entries {
		entry := &entries[index]
		entry.Path, entry.Kind, entry.Command = strings.TrimSpace(entry.Path), strings.TrimSpace(entry.Kind), strings.TrimSpace(entry.Command)
		entry.SourceCommit, entry.SourceManifestDigest = strings.TrimSpace(entry.SourceCommit), strings.TrimSpace(entry.SourceManifestDigest)
		if !validInventoryPath(entry.Path) || !validEvidenceKind(entry.Kind) || entry.Command == "" || !validInventoryDigest(entry.SHA256) || entry.Bytes < 0 {
			return EvidenceIndex{}, fmt.Errorf("release evidence index entry %d is invalid", index)
		}
		entry.SourceIdentityKnown = entry.SourceCommit != "" && validInventoryDigest(entry.SourceManifestDigest)
		if entry.SourceManifestDigest != "" && !validInventoryDigest(entry.SourceManifestDigest) || entry.SourceCommit == "" && entry.SourceManifestDigest != "" {
			return EvidenceIndex{}, fmt.Errorf("release evidence index entry %q source identity is invalid", entry.Path)
		}
		entry.Inputs = append([]EvidenceInput(nil), entry.Inputs...)
		sort.Slice(entry.Inputs, func(left, right int) bool { return entry.Inputs[left].Path < entry.Inputs[right].Path })
		for inputIndex := range entry.Inputs {
			input := entry.Inputs[inputIndex]
			if !validInventoryPath(input.Path) || !validInventoryDigest(input.SHA256) || input.Bytes < 0 || inputIndex > 0 && input.Path == entry.Inputs[inputIndex-1].Path {
				return EvidenceIndex{}, fmt.Errorf("release evidence index input %d for %q is invalid", inputIndex, entry.Path)
			}
		}
	}
	sort.Slice(entries, func(left, right int) bool { return entries[left].Path < entries[right].Path })
	for index := 1; index < len(entries); index++ {
		if entries[index].Path == entries[index-1].Path {
			return EvidenceIndex{}, fmt.Errorf("release evidence index contains duplicate path %q", entries[index].Path)
		}
	}
	projection := struct {
		Version int                `json:"version"`
		Entries []EvidenceArtifact `json:"entries"`
	}{Version: version, Entries: entries}
	raw, err := json.Marshal(projection)
	if err != nil {
		return EvidenceIndex{}, fmt.Errorf("encode release evidence index: %w", err)
	}
	digest := sha256.Sum256(raw)
	return EvidenceIndex{Digest: hex.EncodeToString(digest[:]), Version: version, Entries: entries}, nil
}

func (index EvidenceIndex) Valid() bool {
	value, err := NewEvidenceIndex(index.Version, index.Entries)
	return err == nil && value.Digest == index.Digest
}

func (index EvidenceIndex) ReleaseReady() bool {
	if !index.Valid() {
		return false
	}
	for _, entry := range index.Entries {
		if !entry.SourceIdentityKnown {
			return false
		}
	}
	return true
}

func (index EvidenceIndex) ValidateReleaseSource(sourceCommit, sourceManifestDigest string) error {
	sourceCommit = strings.TrimSpace(sourceCommit)
	sourceManifestDigest = strings.ToLower(strings.TrimSpace(sourceManifestDigest))
	if !index.Valid() || sourceCommit == "" || !validInventoryDigest(sourceManifestDigest) {
		return fmt.Errorf("release Evidence Index or source identity is invalid")
	}
	for _, entry := range index.Entries {
		if !entry.SourceIdentityKnown || entry.SourceCommit != sourceCommit || entry.SourceManifestDigest != sourceManifestDigest {
			return fmt.Errorf("release Evidence Index entry %q is not bound to the release source", entry.Path)
		}
	}
	return nil
}

func DecodeEvidenceIndexFile(path string) (EvidenceIndex, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return EvidenceIndex{}, fmt.Errorf("read Evidence Index %s: %w", path, err)
	}
	var index EvidenceIndex
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&index); err != nil {
		return EvidenceIndex{}, fmt.Errorf("decode Evidence Index %s: %w", path, err)
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("Evidence Index contains multiple JSON values")
		}
		return EvidenceIndex{}, fmt.Errorf("decode Evidence Index %s: %w", path, err)
	}
	if !index.Valid() {
		return EvidenceIndex{}, fmt.Errorf("Evidence Index %s is invalid", path)
	}
	return index, nil
}

type EvidenceIndexBuilder struct {
	hasher *SourceManifestBuilder
}

func NewEvidenceIndexBuilder(workers int) (*EvidenceIndexBuilder, error) {
	hasher, err := NewSourceManifestBuilder(noCommandRunner{}, workers)
	if err != nil {
		return nil, err
	}
	return &EvidenceIndexBuilder{hasher: hasher}, nil
}

type noCommandRunner struct{}

func (noCommandRunner) Run(context.Context, string, string, ...string) ([]byte, error) {
	return nil, fmt.Errorf("Evidence Index builder does not execute commands")
}

// Build hashes the complete artifact/input set once. Commands are recorded as
// provenance and deliberately never executed by the indexer.
func (builder *EvidenceIndexBuilder) Build(ctx context.Context, root string, spec EvidenceIndexSpec) (EvidenceIndex, error) {
	if builder == nil || builder.hasher == nil || spec.Version != EvidenceIndexVersion || len(spec.Entries) == 0 {
		return EvidenceIndex{}, fmt.Errorf("Evidence Index build specification is invalid")
	}
	root, err := filepath.Abs(strings.TrimSpace(root))
	if err != nil {
		return EvidenceIndex{}, fmt.Errorf("resolve Evidence Index root: %w", err)
	}
	pathSet := map[string]struct{}{}
	for index, entry := range spec.Entries {
		if !validInventoryPath(entry.Path) || strings.TrimSpace(entry.Kind) == "" || strings.TrimSpace(entry.Command) == "" {
			return EvidenceIndex{}, fmt.Errorf("Evidence Index specification entry %d is invalid", index)
		}
		pathSet[entry.Path] = struct{}{}
		for _, input := range entry.Inputs {
			if !validInventoryPath(input) {
				return EvidenceIndex{}, fmt.Errorf("Evidence Index specification input %q is invalid", input)
			}
			pathSet[input] = struct{}{}
		}
	}
	paths := make([]sourcePath, 0, len(pathSet))
	for name := range pathSet {
		paths = append(paths, sourcePath{absolute: filepath.Join(root, filepath.FromSlash(name)), relative: name, category: "source"})
	}
	paths = canonicalSourcePaths(paths)
	files, err := builder.hasher.hashFiles(ctx, paths)
	if err != nil {
		return EvidenceIndex{}, fmt.Errorf("hash Evidence Index artifacts: %w", err)
	}
	byPath := make(map[string]releasegovernance.SourceFile, len(files))
	for _, file := range files {
		byPath[file.Path] = file
	}
	entries := make([]EvidenceArtifact, len(spec.Entries))
	for index, item := range spec.Entries {
		file := byPath[item.Path]
		entry := EvidenceArtifact{
			Path: item.Path, Kind: item.Kind, SHA256: file.SHA256, Bytes: file.Bytes, Command: item.Command,
			SourceCommit: item.SourceCommit, SourceManifestDigest: item.SourceManifestDigest,
		}
		entry.Inputs = make([]EvidenceInput, len(item.Inputs))
		for inputIndex, name := range item.Inputs {
			input := byPath[name]
			entry.Inputs[inputIndex] = EvidenceInput{Path: name, SHA256: input.SHA256, Bytes: input.Bytes}
		}
		entries[index] = entry
	}
	return NewEvidenceIndex(spec.Version, entries)
}

func validEvidenceKind(value string) bool {
	switch value {
	case "benchmark", "evaluation_suite", "evaluation_report", "recovery_drill", "failure_diagnostic", "query_plan", "soak":
		return true
	default:
		return false
	}
}
