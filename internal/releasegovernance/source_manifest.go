package releasegovernance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
)

const SourceManifestVersion = 1

type SourceFile struct {
	Path     string `json:"path"`
	Category string `json:"category"`
	SHA256   string `json:"sha256"`
	Bytes    int64  `json:"bytes"`
}

type SourceManifestSpec struct {
	Version      int          `json:"version"`
	SourceCommit string       `json:"source_commit"`
	MainPackage  string       `json:"main_package"`
	GoVersion    string       `json:"go_version"`
	Files        []SourceFile `json:"files"`
}

type sourceManifestWire struct {
	Digest string             `json:"digest"`
	Spec   SourceManifestSpec `json:"spec"`
}

// SourceManifest is the immutable set of repository-owned inputs selected by
// `go list -deps` for one production binary. Module versions remain bound by
// go.mod/go.sum; dependency source is never copied or vendored into the set.
type SourceManifest struct {
	digest string
	spec   SourceManifestSpec
}

func NewSourceManifest(spec SourceManifestSpec) (SourceManifest, error) {
	spec.SourceCommit = strings.TrimSpace(spec.SourceCommit)
	spec.MainPackage = strings.TrimSpace(spec.MainPackage)
	spec.GoVersion = strings.TrimSpace(spec.GoVersion)
	if spec.Version != SourceManifestVersion || spec.SourceCommit == "" || spec.MainPackage == "" || spec.GoVersion == "" || len(spec.Files) == 0 {
		return SourceManifest{}, fmt.Errorf("release source manifest identity is incomplete")
	}
	files := append([]SourceFile(nil), spec.Files...)
	for index := range files {
		files[index].Path = strings.TrimSpace(files[index].Path)
		files[index].Category = strings.TrimSpace(files[index].Category)
		if !validSourcePath(files[index].Path) || !validSourceCategory(files[index].Category) || !validDigest(files[index].SHA256) || files[index].Bytes < 0 {
			return SourceManifest{}, fmt.Errorf("release source manifest file %d is invalid", index)
		}
	}
	sort.Slice(files, func(left, right int) bool { return files[left].Path < files[right].Path })
	for index := 1; index < len(files); index++ {
		if files[index].Path == files[index-1].Path {
			return SourceManifest{}, fmt.Errorf("release source manifest contains duplicate path %q", files[index].Path)
		}
	}
	spec.Files = files
	digest, err := digestValue(spec)
	if err != nil {
		return SourceManifest{}, fmt.Errorf("digest release source manifest: %w", err)
	}
	return SourceManifest{digest: digest, spec: spec}, nil
}

func (manifest SourceManifest) Digest() string { return manifest.digest }
func (manifest SourceManifest) Spec() SourceManifestSpec {
	return cloneSourceManifestSpec(manifest.spec)
}
func (manifest SourceManifest) SourceCommit() string { return manifest.spec.SourceCommit }
func (manifest SourceManifest) MainPackage() string  { return manifest.spec.MainPackage }
func (manifest SourceManifest) Valid() bool {
	if !validDigest(manifest.digest) {
		return false
	}
	value, err := NewSourceManifest(manifest.spec)
	return err == nil && value.digest == manifest.digest
}

func (manifest SourceManifest) MarshalJSON() ([]byte, error) {
	if !manifest.Valid() {
		return nil, fmt.Errorf("release source manifest is invalid")
	}
	return json.Marshal(sourceManifestWire{Digest: manifest.digest, Spec: manifest.spec})
}

func (manifest *SourceManifest) UnmarshalJSON(raw []byte) error {
	if manifest == nil {
		return fmt.Errorf("release source manifest target is nil")
	}
	var wire sourceManifestWire
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return fmt.Errorf("decode release source manifest: %w", err)
	}
	value, err := NewSourceManifest(wire.Spec)
	if err != nil || value.digest != wire.Digest {
		return fmt.Errorf("release source manifest digest does not match its immutable spec")
	}
	*manifest = value
	return nil
}

func ValidateSourceManifestBinding(manifest Manifest, source SourceManifest) error {
	if !manifest.Valid() || !source.Valid() {
		return fmt.Errorf("release source binding is invalid")
	}
	spec := manifest.Spec()
	if spec.AgentSourceDigest != source.Digest() {
		return fmt.Errorf("Release Manifest Agent source digest does not match Source Manifest")
	}
	if spec.AgentBinaryCommit != source.SourceCommit() {
		return fmt.Errorf("Release Manifest binary commit does not match Source Manifest commit")
	}
	return nil
}

func validSourcePath(value string) bool {
	if value == "" || strings.Contains(value, "\\") || strings.HasPrefix(value, "/") || path.Clean(value) != value || value == "." || value == ".." || strings.HasPrefix(value, "../") {
		return false
	}
	return true
}

func validSourceCategory(value string) bool {
	return value == "source" || value == "embedded" || value == "module"
}

func cloneSourceManifestSpec(spec SourceManifestSpec) SourceManifestSpec {
	out := spec
	out.Files = append([]SourceFile(nil), spec.Files...)
	return out
}

func SourceFileDigest(raw []byte) string {
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}
