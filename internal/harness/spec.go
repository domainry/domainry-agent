package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var ErrHarnessSpecInvalid = errors.New("Harness spec invalid")

type HarnessComponentKind string

const (
	HarnessComponentAgent       HarnessComponentKind = "agent"
	HarnessComponentSkill       HarnessComponentKind = "skill"
	HarnessComponentModel       HarnessComponentKind = "model"
	HarnessComponentTool        HarnessComponentKind = "tool"
	HarnessComponentContext     HarnessComponentKind = "context"
	HarnessComponentPolicy      HarnessComponentKind = "policy"
	HarnessComponentTerminal    HarnessComponentKind = "terminal"
	HarnessComponentInteraction HarnessComponentKind = "interaction"
	HarnessComponentHandler     HarnessComponentKind = "handler"
)

func (kind HarnessComponentKind) Valid() bool {
	switch kind {
	case HarnessComponentAgent, HarnessComponentSkill, HarnessComponentModel, HarnessComponentTool,
		HarnessComponentContext, HarnessComponentPolicy, HarnessComponentTerminal,
		HarnessComponentInteraction, HarnessComponentHandler:
		return true
	default:
		return false
	}
}

type HarnessComponentRef struct {
	Kind    HarnessComponentKind `json:"kind"`
	Key     string               `json:"key"`
	Version string               `json:"version"`
}

func (reference HarnessComponentRef) Valid() bool {
	return reference.Kind.Valid() && stableSnapshotText(reference.Key, 128) && stableSnapshotText(reference.Version, 64)
}

func (reference HarnessComponentRef) identity() string {
	return string(reference.Kind) + ":" + reference.Key + "@" + reference.Version
}

type HarnessComponentSpec struct {
	Path          string
	Kind          HarnessComponentKind
	Key           string
	Version       string
	PayloadDigest Digest
	Requires      []HarnessComponentRef
	Capabilities  []string
}

type HarnessComponentDescriptor struct {
	reference     HarnessComponentRef
	payloadDigest Digest
	requires      []HarnessComponentRef
	capabilities  []string
	digest        Digest
}

func NewHarnessComponentDescriptor(spec HarnessComponentSpec) (HarnessComponentDescriptor, error) {
	reference := HarnessComponentRef{Kind: spec.Kind, Key: strings.TrimSpace(spec.Key), Version: strings.TrimSpace(spec.Version)}
	requires := append([]HarnessComponentRef(nil), spec.Requires...)
	capabilities := append([]string(nil), spec.Capabilities...)
	for index := range requires {
		requires[index].Key = strings.TrimSpace(requires[index].Key)
		requires[index].Version = strings.TrimSpace(requires[index].Version)
	}
	for index := range capabilities {
		capabilities[index] = strings.TrimSpace(capabilities[index])
	}
	sort.Slice(requires, func(i, j int) bool { return requires[i].identity() < requires[j].identity() })
	sort.Strings(capabilities)
	if !reference.Valid() || !spec.PayloadDigest.Valid() || len(requires) > 256 || len(capabilities) > 256 {
		return HarnessComponentDescriptor{}, ErrHarnessSpecInvalid
	}
	for index, required := range requires {
		if !required.Valid() || index > 0 && required.identity() == requires[index-1].identity() {
			return HarnessComponentDescriptor{}, ErrHarnessSpecInvalid
		}
	}
	for index, capability := range capabilities {
		if !stableSnapshotText(capability, 128) || index > 0 && capability == capabilities[index-1] {
			return HarnessComponentDescriptor{}, ErrHarnessSpecInvalid
		}
	}
	descriptor := HarnessComponentDescriptor{
		reference: reference, payloadDigest: spec.PayloadDigest,
		requires: requires, capabilities: capabilities,
	}
	digest, err := descriptor.expectedDigest()
	if err != nil {
		return HarnessComponentDescriptor{}, fmt.Errorf("%w: encode component: %w", ErrHarnessSpecInvalid, err)
	}
	descriptor.digest = digest
	return descriptor, nil
}

func (descriptor HarnessComponentDescriptor) Reference() HarnessComponentRef {
	return descriptor.reference
}

func (descriptor HarnessComponentDescriptor) PayloadDigest() Digest { return descriptor.payloadDigest }
func (descriptor HarnessComponentDescriptor) Digest() Digest        { return descriptor.digest }

func (descriptor HarnessComponentDescriptor) Requires() []HarnessComponentRef {
	return append([]HarnessComponentRef(nil), descriptor.requires...)
}

func (descriptor HarnessComponentDescriptor) Capabilities() []string {
	return append([]string(nil), descriptor.capabilities...)
}

func (descriptor HarnessComponentDescriptor) Clone() HarnessComponentDescriptor {
	descriptor.requires = descriptor.Requires()
	descriptor.capabilities = descriptor.Capabilities()
	return descriptor
}

func (descriptor HarnessComponentDescriptor) Valid() bool {
	if !descriptor.reference.Valid() || !descriptor.payloadDigest.Valid() || !descriptor.digest.Valid() {
		return false
	}
	compiled, err := NewHarnessComponentDescriptor(HarnessComponentSpec{
		Kind: descriptor.reference.Kind, Key: descriptor.reference.Key, Version: descriptor.reference.Version,
		PayloadDigest: descriptor.payloadDigest, Requires: descriptor.requires, Capabilities: descriptor.capabilities,
	})
	return err == nil && compiled.digest == descriptor.digest
}

func (descriptor HarnessComponentDescriptor) expectedDigest() (Digest, error) {
	raw, err := json.Marshal(struct {
		Reference     HarnessComponentRef   `json:"reference"`
		PayloadDigest Digest                `json:"payload_digest"`
		Requires      []HarnessComponentRef `json:"requires,omitempty"`
		Capabilities  []string              `json:"capabilities,omitempty"`
	}{descriptor.reference, descriptor.payloadDigest, descriptor.requires, descriptor.capabilities})
	if err != nil {
		return "", err
	}
	return NewDigest(raw), nil
}

// HarnessComponentCompilation preserves the input identity of every batch
// item. Callers can surface all invalid descriptors without publishing a
// partial Spec or guessing which raw item failed.
type HarnessComponentCompilation struct {
	Index      int
	Path       string
	Reference  HarnessComponentRef
	Descriptor HarnessComponentDescriptor
	Err        error
}

type HarnessSpecCompiler struct{}

func NewHarnessSpecCompiler() HarnessSpecCompiler { return HarnessSpecCompiler{} }

func (HarnessSpecCompiler) CompileBatch(specs []HarnessComponentSpec) []HarnessComponentCompilation {
	results := make([]HarnessComponentCompilation, len(specs))
	for index, spec := range specs {
		path := strings.TrimSpace(spec.Path)
		if path == "" {
			path = fmt.Sprintf("components[%d]", index)
		}
		descriptor, err := NewHarnessComponentDescriptor(spec)
		result := HarnessComponentCompilation{
			Index: index, Path: path,
			Reference:  HarnessComponentRef{Kind: spec.Kind, Key: strings.TrimSpace(spec.Key), Version: strings.TrimSpace(spec.Version)},
			Descriptor: descriptor,
		}
		if err != nil {
			result.Err = fmt.Errorf("%w: %s (%s): %w", ErrHarnessSpecInvalid, path, result.Reference.identity(), err)
		}
		results[index] = result
	}
	return results
}

type HarnessSpec struct {
	components []HarnessComponentDescriptor
	byIdentity map[string]HarnessComponentDescriptor
	digest     Digest
}

func (compiler HarnessSpecCompiler) Compile(specs []HarnessComponentSpec) (HarnessSpec, error) {
	if len(specs) == 0 || len(specs) > 2048 {
		return HarnessSpec{}, fmt.Errorf("%w: component count %d", ErrHarnessSpecInvalid, len(specs))
	}
	results := compiler.CompileBatch(specs)
	diagnostics := make([]error, 0)
	byIdentity := make(map[string]HarnessComponentDescriptor, len(results))
	firstPath := make(map[string]string, len(results))
	for index := range results {
		result := &results[index]
		if result.Err != nil {
			diagnostics = append(diagnostics, result.Err)
			continue
		}
		identity := result.Descriptor.reference.identity()
		if first, duplicate := firstPath[identity]; duplicate {
			result.Err = fmt.Errorf("%w: %s duplicate %s first declared at %s", ErrHarnessSpecInvalid, result.Path, identity, first)
			diagnostics = append(diagnostics, result.Err)
			continue
		}
		firstPath[identity] = result.Path
		byIdentity[identity] = result.Descriptor
	}
	for index := range results {
		result := &results[index]
		if result.Err != nil {
			continue
		}
		for _, required := range result.Descriptor.requires {
			if _, found := byIdentity[required.identity()]; !found {
				diagnostic := fmt.Errorf("%w: %s (%s) requires missing %s", ErrHarnessSpecInvalid, result.Path, result.Reference.identity(), required.identity())
				diagnostics = append(diagnostics, diagnostic)
			}
		}
	}
	if len(diagnostics) != 0 {
		return HarnessSpec{}, errors.Join(diagnostics...)
	}
	components := make([]HarnessComponentDescriptor, 0, len(byIdentity))
	for _, descriptor := range byIdentity {
		components = append(components, descriptor)
	}
	sort.Slice(components, func(i, j int) bool { return components[i].reference.identity() < components[j].reference.identity() })
	digests := make([]Digest, len(components))
	for index, descriptor := range components {
		digests[index] = descriptor.digest
	}
	raw, err := json.Marshal(digests)
	if err != nil {
		return HarnessSpec{}, fmt.Errorf("%w: encode component digests: %w", ErrHarnessSpecInvalid, err)
	}
	digest := NewDigest(raw)
	return HarnessSpec{components: components, byIdentity: byIdentity, digest: digest}, nil
}

func (spec HarnessSpec) Digest() Digest { return spec.digest }

func (spec HarnessSpec) Components() []HarnessComponentDescriptor {
	out := make([]HarnessComponentDescriptor, len(spec.components))
	for index, descriptor := range spec.components {
		out[index] = descriptor.Clone()
	}
	return out
}

func (spec HarnessSpec) Resolve(reference HarnessComponentRef) (HarnessComponentDescriptor, bool) {
	if !reference.Valid() {
		return HarnessComponentDescriptor{}, false
	}
	descriptor, found := spec.byIdentity[reference.identity()]
	return descriptor.Clone(), found
}

func (spec HarnessSpec) Valid() bool {
	if !spec.digest.Valid() || len(spec.components) == 0 || len(spec.components) != len(spec.byIdentity) {
		return false
	}
	inputs := make([]HarnessComponentSpec, len(spec.components))
	for index, descriptor := range spec.components {
		if !descriptor.Valid() {
			return false
		}
		inputs[index] = HarnessComponentSpec{
			Kind: descriptor.reference.Kind, Key: descriptor.reference.Key, Version: descriptor.reference.Version,
			PayloadDigest: descriptor.payloadDigest, Requires: descriptor.Requires(), Capabilities: descriptor.Capabilities(),
		}
	}
	recompiled, err := NewHarnessSpecCompiler().Compile(inputs)
	return err == nil && recompiled.digest == spec.digest
}
