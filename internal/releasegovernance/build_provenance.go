package releasegovernance

import (
	"encoding/json"
	"fmt"
	"strings"
)

const BuildProvenanceVersion = 2

type BuildProvenanceSpec struct {
	Version               int      `json:"version"`
	SourceManifestDigest  string   `json:"source_manifest_digest"`
	SourceCommit          string   `json:"source_commit"`
	MainPackage           string   `json:"main_package"`
	GoVersion             string   `json:"go_version"`
	GOOS                  string   `json:"goos"`
	GOARCH                string   `json:"goarch"`
	CGOEnabled            bool     `json:"cgo_enabled"`
	BuildFlags            []string `json:"build_flags"`
	BuildCommandDigest    string   `json:"build_command_digest"`
	DependencyGraphDigest string   `json:"dependency_graph_digest"`
	DependencyCount       int      `json:"dependency_count"`
	SourceFileCount       int      `json:"source_file_count"`
	SourceBytes           int64    `json:"source_bytes"`
	BinarySHA256          string   `json:"binary_sha256"`
	BinaryBytes           int64    `json:"binary_bytes"`
}

type buildProvenanceWire struct {
	Digest string              `json:"digest"`
	Spec   BuildProvenanceSpec `json:"spec"`
}

// BuildProvenance is the content-addressed receipt emitted only after a build
// has completed from a copied and hash-verified Source Manifest snapshot.
type BuildProvenance struct {
	digest string
	spec   BuildProvenanceSpec
}

func NewBuildProvenance(spec BuildProvenanceSpec) (BuildProvenance, error) {
	spec.SourceManifestDigest = strings.TrimSpace(spec.SourceManifestDigest)
	spec.SourceCommit = strings.TrimSpace(spec.SourceCommit)
	spec.MainPackage = strings.TrimSpace(spec.MainPackage)
	spec.GoVersion = strings.TrimSpace(spec.GoVersion)
	spec.GOOS = strings.TrimSpace(spec.GOOS)
	spec.GOARCH = strings.TrimSpace(spec.GOARCH)
	spec.BuildFlags = append([]string(nil), spec.BuildFlags...)
	seenFlags := make(map[string]bool, len(spec.BuildFlags))
	for index := range spec.BuildFlags {
		spec.BuildFlags[index] = strings.TrimSpace(spec.BuildFlags[index])
		if spec.BuildFlags[index] == "" || seenFlags[spec.BuildFlags[index]] {
			return BuildProvenance{}, fmt.Errorf("release Build Provenance flag %d is invalid", index)
		}
		seenFlags[spec.BuildFlags[index]] = true
	}
	if spec.Version != BuildProvenanceVersion || !validDigest(spec.SourceManifestDigest) || spec.SourceCommit == "" || spec.MainPackage == "" ||
		spec.GoVersion == "" || spec.GOOS == "" || spec.GOARCH == "" || spec.CGOEnabled || !validDigest(spec.BuildCommandDigest) ||
		!validDigest(spec.DependencyGraphDigest) || spec.DependencyCount < 0 ||
		spec.SourceFileCount < 1 || spec.SourceBytes < 1 || !validDigest(spec.BinarySHA256) || spec.BinaryBytes < 1 {
		return BuildProvenance{}, fmt.Errorf("release Build Provenance identity is incomplete")
	}
	digest, err := digestValue(spec)
	if err != nil {
		return BuildProvenance{}, fmt.Errorf("digest release Build Provenance: %w", err)
	}
	return BuildProvenance{digest: digest, spec: spec}, nil
}

func (provenance BuildProvenance) Digest() string { return provenance.digest }
func (provenance BuildProvenance) Spec() BuildProvenanceSpec {
	out := provenance.spec
	out.BuildFlags = append([]string(nil), provenance.spec.BuildFlags...)
	return out
}

func (provenance BuildProvenance) Valid() bool {
	if !validDigest(provenance.digest) {
		return false
	}
	value, err := NewBuildProvenance(provenance.spec)
	return err == nil && value.digest == provenance.digest
}

func (provenance BuildProvenance) MarshalJSON() ([]byte, error) {
	if !provenance.Valid() {
		return nil, fmt.Errorf("release Build Provenance is invalid")
	}
	return json.Marshal(buildProvenanceWire{Digest: provenance.digest, Spec: provenance.spec})
}

func (provenance *BuildProvenance) UnmarshalJSON(raw []byte) error {
	if provenance == nil {
		return fmt.Errorf("release Build Provenance target is nil")
	}
	var wire buildProvenanceWire
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return fmt.Errorf("decode release Build Provenance: %w", err)
	}
	value, err := NewBuildProvenance(wire.Spec)
	if err != nil || value.digest != wire.Digest {
		return fmt.Errorf("release Build Provenance digest does not match its immutable spec")
	}
	*provenance = value
	return nil
}

func ValidateBuildProvenanceBinding(source SourceManifest, provenance BuildProvenance) error {
	if !source.Valid() || !provenance.Valid() {
		return fmt.Errorf("release build provenance binding is invalid")
	}
	sourceSpec, buildSpec := source.Spec(), provenance.Spec()
	if buildSpec.SourceManifestDigest != source.Digest() || buildSpec.SourceCommit != source.SourceCommit() || buildSpec.MainPackage != source.MainPackage() || buildSpec.GoVersion != sourceSpec.GoVersion {
		return fmt.Errorf("release Build Provenance does not match Source Manifest")
	}
	var sourceBytes int64
	for _, file := range sourceSpec.Files {
		sourceBytes += file.Bytes
	}
	if buildSpec.SourceFileCount != len(sourceSpec.Files) || buildSpec.SourceBytes != sourceBytes {
		return fmt.Errorf("release Build Provenance source inventory does not match Source Manifest")
	}
	return nil
}
