// Package releasegovernance owns immutable Agent release identity, Canary
// routing, SLO decisions and incident containment. It does not own Harness
// execution or Enterprise business behavior.
package releasegovernance

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
)

type EvaluationReports struct {
	Development              string `json:"development"`
	Holdout                  string `json:"holdout"`
	Gate                     string `json:"gate"`
	ProviderCacheDevelopment string `json:"provider_cache_development"`
	ProviderCacheHoldout     string `json:"provider_cache_holdout"`
	MemoryDevelopment        string `json:"memory_development"`
	MemoryHoldout            string `json:"memory_holdout"`
	CompactionDevelopment    string `json:"compaction_development"`
	CompactionHoldout        string `json:"compaction_holdout"`
}

type EvaluationReportReference struct {
	Stage  string
	Digest string
}

func (reports EvaluationReports) References() []EvaluationReportReference {
	return []EvaluationReportReference{
		{Stage: "development", Digest: reports.Development},
		{Stage: "holdout", Digest: reports.Holdout},
		{Stage: "gate", Digest: reports.Gate},
		{Stage: "provider_cache_development", Digest: reports.ProviderCacheDevelopment},
		{Stage: "provider_cache_holdout", Digest: reports.ProviderCacheHoldout},
		{Stage: "memory_development", Digest: reports.MemoryDevelopment},
		{Stage: "memory_holdout", Digest: reports.MemoryHoldout},
		{Stage: "compaction_development", Digest: reports.CompactionDevelopment},
		{Stage: "compaction_holdout", Digest: reports.CompactionHoldout},
	}
}

type ManifestSpec struct {
	Version               string            `json:"version"`
	AgentBinaryCommit     string            `json:"agent_binary_commit"`
	AgentBinaryDigest     string            `json:"agent_binary_digest"`
	AgentSourceDigest     string            `json:"agent_source_digest"`
	BuildProvenanceDigest string            `json:"build_provenance_digest"`
	HarnessVersion        string            `json:"harness_version"`
	SDKVersion            string            `json:"sdk_version"`
	SchemaDigest          string            `json:"schema_digest"`
	HarnessSpecDigest     string            `json:"harness_spec_digest"`
	ModelConfigDigest     string            `json:"model_config_digest"`
	PromptDigest          string            `json:"prompt_digest"`
	ToolCatalogDigest     string            `json:"tool_catalog_digest"`
	PolicyDigest          string            `json:"policy_digest"`
	ContextMemoryDigest   string            `json:"context_memory_digest"`
	ChangedComponents     []string          `json:"changed_components"`
	TaskSetDigest         string            `json:"task_set_digest"`
	PriceTableDigest      string            `json:"price_table_digest"`
	ModelTapeDigest       string            `json:"model_tape_digest"`
	EvidenceIndexDigest   string            `json:"evidence_index_digest"`
	EvaluationReports     EvaluationReports `json:"evaluation_reports"`
}

type manifestWire struct {
	Digest string       `json:"digest"`
	Spec   ManifestSpec `json:"spec"`
}

// Manifest is immutable and content-addressed. Spec returns a value copy and
// there are no setters, so a Run can safely freeze Digest at admission.
type Manifest struct {
	digest string
	spec   ManifestSpec
}

func NewManifest(spec ManifestSpec) (Manifest, error) {
	spec.Version = strings.TrimSpace(spec.Version)
	spec.AgentBinaryCommit = strings.TrimSpace(spec.AgentBinaryCommit)
	spec.HarnessVersion = strings.TrimSpace(spec.HarnessVersion)
	spec.SDKVersion = strings.TrimSpace(spec.SDKVersion)
	spec.ChangedComponents = append([]string(nil), spec.ChangedComponents...)
	sort.Strings(spec.ChangedComponents)
	if spec.Version == "" || spec.AgentBinaryCommit == "" || spec.HarnessVersion == "" || spec.SDKVersion == "" {
		return Manifest{}, fmt.Errorf("release manifest version identity is incomplete")
	}
	if err := spec.ChangeDigestSet().Validate(); err != nil {
		return Manifest{}, fmt.Errorf("release manifest change identity is invalid: %w", err)
	}
	for _, field := range []struct{ name, digest string }{
		{"Agent binary", spec.AgentBinaryDigest}, {"Agent source", spec.AgentSourceDigest}, {"Build Provenance", spec.BuildProvenanceDigest}, {"schema", spec.SchemaDigest},
		{"task set", spec.TaskSetDigest}, {"price table", spec.PriceTableDigest}, {"Model Tape", spec.ModelTapeDigest}, {"Evidence Index", spec.EvidenceIndexDigest},
	} {
		if !validDigest(field.digest) {
			return Manifest{}, fmt.Errorf("release manifest %s digest is invalid", field.name)
		}
	}
	references := spec.EvaluationReports.References()
	reportDigests := make([]string, len(references))
	for index, reference := range references {
		if !validDigest(reference.Digest) {
			return Manifest{}, fmt.Errorf("release manifest %s report digest is invalid", reference.Stage)
		}
		reportDigests[index] = reference.Digest
	}
	if _, err := canonicalDigests(reportDigests); err != nil {
		return Manifest{}, fmt.Errorf("release manifest evaluation report identities are ambiguous: %w", err)
	}
	digest, err := digestValue(spec)
	if err != nil {
		return Manifest{}, err
	}
	return Manifest{digest: digest, spec: spec}, nil
}

func (manifest Manifest) Digest() string { return manifest.digest }
func (manifest Manifest) Spec() ManifestSpec {
	spec := manifest.spec
	spec.ChangedComponents = append([]string(nil), manifest.spec.ChangedComponents...)
	return spec
}

func (spec ManifestSpec) ChangeDigestSet() ChangeDigestSet {
	return ChangeDigestSet{
		HarnessSpecDigest: spec.HarnessSpecDigest, ModelConfigDigest: spec.ModelConfigDigest,
		PromptDigest: spec.PromptDigest, ToolCatalogDigest: spec.ToolCatalogDigest, PolicyDigest: spec.PolicyDigest,
		ContextMemoryDigest: spec.ContextMemoryDigest, ChangedComponents: append([]string(nil), spec.ChangedComponents...),
	}
}

func (manifest Manifest) ChangeDigest() (string, error) {
	if !manifest.Valid() {
		return "", fmt.Errorf("release manifest is invalid")
	}
	return manifest.spec.ChangeDigestSet().Digest()
}
func (manifest Manifest) Valid() bool {
	if !validDigest(manifest.digest) {
		return false
	}
	value, err := NewManifest(manifest.spec)
	return err == nil && value.digest == manifest.digest
}

func (manifest Manifest) MarshalJSON() ([]byte, error) {
	if !manifest.Valid() {
		return nil, fmt.Errorf("release manifest is invalid")
	}
	return json.Marshal(manifestWire{Digest: manifest.digest, Spec: manifest.spec})
}

func (manifest *Manifest) UnmarshalJSON(raw []byte) error {
	if manifest == nil {
		return fmt.Errorf("release manifest target is nil")
	}
	var wire manifestWire
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&wire); err != nil {
		return fmt.Errorf("decode release manifest: %w", err)
	}
	value, err := NewManifest(wire.Spec)
	if err != nil || value.digest != wire.Digest {
		return fmt.Errorf("release manifest digest does not match its immutable spec")
	}
	*manifest = value
	return nil
}

// Catalog gives Run/Effect release digests and evaluation report digests one
// reverse lookup. Register rejects ambiguous report or HarnessSpec ownership.
type Catalog struct {
	mu       sync.RWMutex
	byDigest map[string]Manifest
	bySpec   map[string]string
	byReport map[string]string
}

func NewCatalog() *Catalog {
	return &Catalog{byDigest: map[string]Manifest{}, bySpec: map[string]string{}, byReport: map[string]string{}}
}

func (catalog *Catalog) Register(manifest Manifest) error {
	if catalog == nil || !manifest.Valid() {
		return fmt.Errorf("release manifest catalog registration is invalid")
	}
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	if existing, exists := catalog.byDigest[manifest.digest]; exists {
		if existing.Valid() && existing.digest == manifest.digest {
			return nil
		}
		return fmt.Errorf("release manifest digest collision")
	}
	if owner := catalog.bySpec[manifest.spec.HarnessSpecDigest]; owner != "" {
		return fmt.Errorf("HarnessSpec digest is already owned by release %s", owner)
	}
	reports := manifest.spec.EvaluationReports.References()
	for _, report := range reports {
		if owner := catalog.byReport[report.Digest]; owner != "" {
			return fmt.Errorf("evaluation report digest is already owned by release %s", owner)
		}
	}
	catalog.byDigest[manifest.digest] = manifest
	catalog.bySpec[manifest.spec.HarnessSpecDigest] = manifest.digest
	for _, report := range reports {
		catalog.byReport[report.Digest] = manifest.digest
	}
	return nil
}

func (catalog *Catalog) ResolveRelease(digest string) (Manifest, bool) {
	if catalog == nil {
		return Manifest{}, false
	}
	catalog.mu.RLock()
	defer catalog.mu.RUnlock()
	manifest, exists := catalog.byDigest[digest]
	return manifest, exists
}

func (catalog *Catalog) ResolveHarnessSpec(specDigest string) (Manifest, bool) {
	if catalog == nil {
		return Manifest{}, false
	}
	catalog.mu.RLock()
	defer catalog.mu.RUnlock()
	manifestDigest := catalog.bySpec[specDigest]
	manifest, exists := catalog.byDigest[manifestDigest]
	return manifest, exists
}

func (catalog *Catalog) ResolveEvaluationReport(reportDigest string) (Manifest, bool) {
	if catalog == nil {
		return Manifest{}, false
	}
	catalog.mu.RLock()
	defer catalog.mu.RUnlock()
	manifestDigest := catalog.byReport[reportDigest]
	manifest, exists := catalog.byDigest[manifestDigest]
	return manifest, exists
}

func digestValue(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode release digest projection: %w", err)
	}
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:]), nil
}

func validDigest(value string) bool {
	if len(value) != sha256.Size*2 || strings.ToLower(value) != value {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == sha256.Size
}

func canonicalDigests(values []string) ([]string, error) {
	out := append([]string(nil), values...)
	for _, value := range out {
		if !validDigest(value) {
			return nil, fmt.Errorf("release digest set contains an invalid value")
		}
	}
	sort.Strings(out)
	for index := 1; index < len(out); index++ {
		if out[index] == out[index-1] {
			return nil, fmt.Errorf("release digest set contains a duplicate")
		}
	}
	return out, nil
}
