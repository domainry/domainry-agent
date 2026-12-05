package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var (
	ErrContextContributorInvalid  = errors.New("context contributor invalid")
	ErrContextContributionInvalid = errors.New("context contribution invalid")
	ErrContextBudgetExceeded      = errors.New("context budget exceeded")
)

type ContextStability string
type ContextRefreshPolicy string
type ContextAuthorizationPolicy string
type ContextLineagePolicy string

const (
	ContextStabilityImmutable ContextStability = "immutable"
	ContextStabilityRun       ContextStability = "run_frozen"
	ContextStabilityStep      ContextStability = "step_dynamic"

	ContextRefreshNever ContextRefreshPolicy = "never"
	ContextRefreshRun   ContextRefreshPolicy = "run"
	ContextRefreshStep  ContextRefreshPolicy = "step"

	// A frozen contribution is evidence, not authority. Every Model Effect must
	// obtain a fresh authorization epoch for the exact fragment before admission.
	ContextAuthorizationCurrent ContextAuthorizationPolicy = "current_required"

	ContextLineageRequired ContextLineagePolicy = "required"
)

func (value ContextStability) valid() bool {
	return value == ContextStabilityImmutable || value == ContextStabilityRun || value == ContextStabilityStep
}

func (value ContextRefreshPolicy) valid() bool {
	return value == ContextRefreshNever || value == ContextRefreshRun || value == ContextRefreshStep
}

type ContextContributorDescriptorSpec struct {
	Key              string                     `json:"key"`
	Version          string                     `json:"version"`
	Stability        ContextStability           `json:"stability"`
	Refresh          ContextRefreshPolicy       `json:"refresh"`
	Authorization    ContextAuthorizationPolicy `json:"authorization"`
	Trust            ContextTrust               `json:"trust"`
	Lineage          ContextLineagePolicy       `json:"lineage"`
	Priority         int                        `json:"priority"`
	MaxBytes         int                        `json:"max_bytes"`
	Optional         bool                       `json:"optional,omitempty"`
	RequireExpiry    bool                       `json:"require_expiry,omitempty"`
	MaximumAgeMillis int64                      `json:"maximum_age_millis,omitempty"`
}

// ContextContributorDescriptor is immutable deployment policy. Product code
// may choose the descriptor, but fragment payload cannot rewrite it.
type ContextContributorDescriptor struct {
	spec   ContextContributorDescriptorSpec
	digest Digest
}

func NewContextContributorDescriptor(spec ContextContributorDescriptorSpec) (ContextContributorDescriptor, error) {
	spec.Key = strings.TrimSpace(spec.Key)
	spec.Version = strings.TrimSpace(spec.Version)
	descriptor := ContextContributorDescriptor{spec: spec}
	if !descriptor.validSpec() {
		return ContextContributorDescriptor{}, ErrContextContributorInvalid
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return ContextContributorDescriptor{}, fmt.Errorf("%w: encode descriptor: %w", ErrContextContributorInvalid, err)
	}
	descriptor.digest = NewDigest(raw)
	return descriptor, nil
}

func (descriptor ContextContributorDescriptor) validSpec() bool {
	spec := descriptor.spec
	if !stableSnapshotText(spec.Key, 128) || !stableSnapshotText(spec.Version, 64) || !spec.Stability.valid() || !spec.Refresh.valid() || spec.Authorization != ContextAuthorizationCurrent || !spec.Trust.Valid() || spec.Lineage != ContextLineageRequired || spec.Priority < -1_000_000 || spec.Priority > 1_000_000 || spec.MaxBytes < 1 || spec.MaxBytes > maxSnapshotBytes || spec.MaximumAgeMillis < 0 {
		return false
	}
	if spec.RequireExpiry != (spec.MaximumAgeMillis > 0) {
		return false
	}
	switch spec.Stability {
	case ContextStabilityImmutable:
		return spec.Refresh == ContextRefreshNever
	case ContextStabilityRun:
		return spec.Refresh == ContextRefreshRun || spec.Refresh == ContextRefreshNever
	case ContextStabilityStep:
		return spec.Refresh == ContextRefreshStep
	default:
		return false
	}
}

func (descriptor ContextContributorDescriptor) Valid() bool {
	if !descriptor.validSpec() || !descriptor.digest.Valid() {
		return false
	}
	raw, err := json.Marshal(descriptor.spec)
	return err == nil && descriptor.digest == NewDigest(raw)
}

func (descriptor ContextContributorDescriptor) sealed() bool {
	return descriptor.digest.Valid()
}

func (descriptor ContextContributorDescriptor) Spec() ContextContributorDescriptorSpec {
	return descriptor.spec
}
func (descriptor ContextContributorDescriptor) Key() string         { return descriptor.spec.Key }
func (descriptor ContextContributorDescriptor) Version() string     { return descriptor.spec.Version }
func (descriptor ContextContributorDescriptor) Trust() ContextTrust { return descriptor.spec.Trust }
func (descriptor ContextContributorDescriptor) Priority() int       { return descriptor.spec.Priority }
func (descriptor ContextContributorDescriptor) MaxBytes() int       { return descriptor.spec.MaxBytes }
func (descriptor ContextContributorDescriptor) Optional() bool      { return descriptor.spec.Optional }
func (descriptor ContextContributorDescriptor) Digest() Digest      { return descriptor.digest }

type contextContributorDescriptorWire struct {
	Spec   ContextContributorDescriptorSpec `json:"spec"`
	Digest Digest                           `json:"digest"`
}

func (descriptor ContextContributorDescriptor) MarshalJSON() ([]byte, error) {
	if !descriptor.sealed() {
		return nil, ErrContextContributorInvalid
	}
	return json.Marshal(contextContributorDescriptorWire{Spec: descriptor.spec, Digest: descriptor.digest})
}

func (descriptor *ContextContributorDescriptor) UnmarshalJSON(raw []byte) error {
	if descriptor == nil {
		return ErrContextContributorInvalid
	}
	var wire contextContributorDescriptorWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode descriptor: %w", ErrContextContributorInvalid, err)
	}
	value, err := NewContextContributorDescriptor(wire.Spec)
	if err != nil || value.digest != wire.Digest {
		return ErrContextContributorInvalid
	}
	*descriptor = value
	return nil
}

// ContextContribution binds one immutable fragment to the deployment-owned
// contributor policy that produced it. CapturedAt is a boundary timestamp,
// not a source of authority.
type ContextContribution struct {
	descriptor ContextContributorDescriptor
	fragment   ContextFragment
	capturedAt int64
	bytes      int
}

func NewContextContribution(descriptor ContextContributorDescriptor, fragment ContextFragment, capturedAt int64) (ContextContribution, error) {
	if !descriptor.sealed() || !fragment.sealed() || capturedAt <= 0 || fragment.Trust() != descriptor.Trust() {
		return ContextContribution{}, ErrContextContributionInvalid
	}
	raw, err := json.Marshal(fragment)
	if err != nil {
		return ContextContribution{}, fmt.Errorf("%w: encode fragment: %w", ErrContextContributionInvalid, err)
	}
	spec := descriptor.Spec()
	if len(raw) > spec.MaxBytes || spec.RequireExpiry && (fragment.ExpiresAt() == 0 || fragment.ExpiresAt() < capturedAt || fragment.ExpiresAt()-capturedAt > spec.MaximumAgeMillis) || !spec.RequireExpiry && fragment.ExpiresAt() != 0 && fragment.ExpiresAt() < capturedAt {
		return ContextContribution{}, ErrContextContributionInvalid
	}
	return ContextContribution{descriptor: descriptor, fragment: fragment, capturedAt: capturedAt, bytes: len(raw)}, nil
}

func (contribution ContextContribution) Descriptor() ContextContributorDescriptor {
	return contribution.descriptor
}
func (contribution ContextContribution) Fragment() ContextFragment {
	return contribution.fragment
}
func (contribution ContextContribution) CapturedAt() int64 { return contribution.capturedAt }
func (contribution ContextContribution) Bytes() int        { return contribution.bytes }
func (contribution ContextContribution) sealed() bool {
	return contribution.descriptor.sealed() && contribution.fragment.sealed() && contribution.capturedAt > 0 && contribution.bytes > 0
}
func (contribution ContextContribution) Valid() bool {
	if !contribution.descriptor.Valid() || !contribution.fragment.Valid() || contribution.capturedAt <= 0 || contribution.fragment.Trust() != contribution.descriptor.Trust() {
		return false
	}
	raw, err := json.Marshal(contribution.fragment)
	return err == nil && len(raw) == contribution.bytes
}

type ContextBuild struct {
	bundle       ContextBundle
	contributors []ContextContributorDescriptor
	usedBytes    int
	omitted      []FragmentID
}

func (build ContextBuild) Bundle() ContextBundle { return build.bundle }
func (build ContextBuild) Contributors() []ContextContributorDescriptor {
	return append([]ContextContributorDescriptor(nil), build.contributors...)
}
func (build ContextBuild) UsedBytes() int        { return build.usedBytes }
func (build ContextBuild) Omitted() []FragmentID { return append([]FragmentID(nil), build.omitted...) }

// ContextBuilder is deliberately source-neutral. It only validates immutable
// contributions, closes dependencies, applies the byte budget and preserves
// the original order of selected fragments.
type ContextBuilder struct{ maxBytes int }

func NewContextBuilder(maxBytes int) (ContextBuilder, error) {
	if maxBytes < 1 || maxBytes > maxSnapshotBytes {
		return ContextBuilder{}, ErrContextBudgetExceeded
	}
	return ContextBuilder{maxBytes: maxBytes}, nil
}

func (builder ContextBuilder) Build(contributions []ContextContribution) (ContextBuild, error) {
	if builder.maxBytes < 1 || len(contributions) == 0 || len(contributions) > 512 {
		return ContextBuild{}, ErrContextContributionInvalid
	}
	fragments := make([]ContextFragment, len(contributions))
	byID := make(map[FragmentID]int, len(contributions))
	byContributor := make(map[string]int)
	contributorDigests := make(map[string]Digest)
	for index, contribution := range contributions {
		if !contribution.sealed() {
			return ContextBuild{}, fmt.Errorf("%w: unsealed contribution at index %d", ErrContextContributionInvalid, index)
		}
		fragment := contribution.fragment
		if _, duplicate := byID[fragment.ID()]; duplicate {
			return ContextBuild{}, fmt.Errorf("%w: duplicate fragment at index %d", ErrContextContributionInvalid, index)
		}
		byID[fragment.ID()] = index
		fragments[index] = fragment
		key := contribution.descriptor.Key()
		if digest, exists := contributorDigests[key]; exists && digest != contribution.descriptor.Digest() {
			return ContextBuild{}, fmt.Errorf("%w: contributor %q changed policy at index %d", ErrContextContributionInvalid, key, index)
		}
		contributorDigests[key] = contribution.descriptor.Digest()
		byContributor[key] += contribution.bytes
		if byContributor[key] > contribution.descriptor.MaxBytes() {
			return ContextBuild{}, fmt.Errorf("%w: contributor %q used %d bytes above its %d-byte limit", ErrContextContributionInvalid, key, byContributor[key], contribution.descriptor.MaxBytes())
		}
	}
	allFragments, err := NewContextBundle(fragments)
	if err != nil {
		return ContextBuild{}, fmt.Errorf("%w: dependency bundle: %w", ErrContextContributionInvalid, err)
	}
	selected := make(map[int]bool, len(contributions))
	used := 0
	var include func(int) (int, error)
	include = func(index int) (int, error) {
		if selected[index] {
			return 0, nil
		}
		additional := contributions[index].bytes
		for _, parent := range contributions[index].fragment.Parents() {
			parentIndex, found := byID[parent.ID]
			if !found {
				return 0, fmt.Errorf("%w: contribution at index %d has a missing parent", ErrContextContributionInvalid, index)
			}
			parentBytes, err := include(parentIndex)
			if err != nil {
				return 0, err
			}
			additional += parentBytes
		}
		selected[index] = true
		return additional, nil
	}
	for index, contribution := range contributions {
		if contribution.descriptor.Optional() {
			continue
		}
		added, err := include(index)
		if err != nil {
			return ContextBuild{}, err
		}
		used += added
		if used > builder.maxBytes {
			return ContextBuild{}, ErrContextBudgetExceeded
		}
	}
	optional := make([]int, 0, len(contributions))
	for index, contribution := range contributions {
		if contribution.descriptor.Optional() && !selected[index] {
			optional = append(optional, index)
		}
	}
	sort.SliceStable(optional, func(i, j int) bool {
		return contributions[optional[i]].descriptor.Priority() > contributions[optional[j]].descriptor.Priority()
	})
	for _, index := range optional {
		before := make(map[int]bool, len(selected))
		for selectedIndex := range selected {
			before[selectedIndex] = true
		}
		added, err := include(index)
		if err != nil {
			return ContextBuild{}, err
		}
		if used+added <= builder.maxBytes {
			used += added
			continue
		}
		selected = before
	}
	chosen := make([]ContextFragment, 0, len(selected))
	descriptors := make([]ContextContributorDescriptor, 0, len(selected))
	omitted := make([]FragmentID, 0, len(contributions)-len(selected))
	seenDescriptor := make(map[Digest]bool, len(selected))
	for index, contribution := range contributions {
		if !selected[index] {
			omitted = append(omitted, contribution.fragment.ID())
			continue
		}
		chosen = append(chosen, contribution.fragment)
		if digest := contribution.descriptor.Digest(); !seenDescriptor[digest] {
			seenDescriptor[digest] = true
			descriptors = append(descriptors, contribution.descriptor)
		}
	}
	bundle := allFragments
	if len(chosen) != len(fragments) {
		bundle, err = NewContextBundle(chosen)
		if err != nil {
			return ContextBuild{}, fmt.Errorf("%w: selected bundle: %w", ErrContextContributionInvalid, err)
		}
	}
	return ContextBuild{bundle: bundle, contributors: descriptors, usedBytes: used, omitted: omitted}, nil
}
