package releaseartifact

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/domainry/domainry-agent/internal/releasegovernance"
)

type ReleaseManifestVerifier struct{}

func (ReleaseManifestVerifier) Verify(manifest releasegovernance.Manifest, source releasegovernance.SourceManifest, provenance releasegovernance.BuildProvenance, evidenceIndex EvidenceIndex, binaryPath string) error {
	if err := releasegovernance.ValidateSourceManifestBinding(manifest, source); err != nil {
		return err
	}
	policy := ProductionBuildPolicy{}
	if err := policy.Validate(source, provenance); err != nil {
		return err
	}
	if manifest.Spec().BuildProvenanceDigest != provenance.Digest() {
		return fmt.Errorf("Release Manifest Build Provenance digest does not match Build Provenance")
	}
	if err := evidenceIndex.ValidateReleaseSource(source.SourceCommit(), source.Digest()); err != nil {
		return err
	}
	if manifest.Spec().EvidenceIndexDigest != evidenceIndex.Digest {
		return fmt.Errorf("Release Manifest Evidence Index digest does not match Evidence Index")
	}
	binaryPath = filepath.Clean(binaryPath)
	if binaryPath == "." || binaryPath == "" {
		return fmt.Errorf("Release Manifest binary path is required")
	}
	if err := policy.ValidateBinaryDependencies(provenance, binaryPath); err != nil {
		return err
	}
	file, err := hashSourceFile(sourcePath{absolute: binaryPath, relative: filepath.Base(binaryPath), category: "source"})
	if err != nil {
		return fmt.Errorf("hash Release Manifest binary: %w", err)
	}
	spec, buildSpec := manifest.Spec(), provenance.Spec()
	if file.SHA256 != spec.AgentBinaryDigest || file.SHA256 != buildSpec.BinarySHA256 || file.Bytes != buildSpec.BinaryBytes {
		return fmt.Errorf("Release Manifest Agent binary digest does not match %s", binaryPath)
	}
	return nil
}

func DecodeSourceManifestFile(path string) (releasegovernance.SourceManifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("read Source Manifest %s: %w", path, err)
	}
	var manifest releasegovernance.SourceManifest
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&manifest); err != nil {
		return releasegovernance.SourceManifest{}, fmt.Errorf("decode Source Manifest %s: %w", path, err)
	}
	if err = decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("Source Manifest contains multiple JSON values")
		}
		return releasegovernance.SourceManifest{}, fmt.Errorf("decode Source Manifest %s: %w", path, err)
	}
	return manifest, nil
}
