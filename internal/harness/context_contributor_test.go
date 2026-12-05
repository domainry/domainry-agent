package harness

import (
	"errors"
	"fmt"
	"testing"
)

func contextContributorFixture(t *testing.T, key string, trust ContextTrust, optional bool, priority int, maxBytes int) ContextContributorDescriptor {
	t.Helper()
	descriptor, err := NewContextContributorDescriptor(ContextContributorDescriptorSpec{
		Key: key, Version: "v1", Stability: ContextStabilityRun, Refresh: ContextRefreshRun,
		Authorization: ContextAuthorizationCurrent, Trust: trust, Lineage: ContextLineageRequired,
		Priority: priority, MaxBytes: maxBytes, Optional: optional,
	})
	if err != nil {
		t.Fatal(err)
	}
	return descriptor
}

func contextContributionFragment(t *testing.T, id string, trust ContextTrust, parents ...ContextFragment) ContextFragment {
	t.Helper()
	kind, class := ContextKindData, ContextOriginExternalData
	if trust == ContextTrustPolicyInstruction {
		kind, class = ContextKindPolicy, ContextOriginCodePolicy
	}
	spec := ContextFragmentSpec{
		ID: FragmentID(id), Kind: kind, Trust: trust, ScopeDigest: NewDigest([]byte("scope")),
		Origin: ContextOrigin{Class: class, Locator: "fixture:" + id, Revision: "v1", Digest: NewDigest([]byte(id))},
	}
	var (
		fragment ContextFragment
		err      error
	)
	if len(parents) == 0 {
		fragment, err = FreezeContextFragment(spec, map[string]any{"id": id})
	} else {
		fragment, err = DeriveContextFragment(spec, map[string]any{"id": id}, parents)
	}
	if err != nil {
		t.Fatal(err)
	}
	return fragment
}

func TestContextBuilderPreservesBoundariesAndDependencyMetadata(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			descriptor := contextContributorFixture(t, "history", ContextTrustUntrustedData, false, 10, 1<<20)
			contributions := make([]ContextContribution, count)
			fragments := make([]ContextFragment, count)
			for index := range contributions {
				parents := []ContextFragment(nil)
				if index > 0 {
					parents = []ContextFragment{fragments[index-1]}
				}
				fragments[index] = contextContributionFragment(t, fmt.Sprintf("fragment-%03d", index), ContextTrustUntrustedData, parents...)
				var err error
				contributions[index], err = NewContextContribution(descriptor, fragments[index], 100)
				if err != nil {
					t.Fatal(err)
				}
			}
			builder, err := NewContextBuilder(1 << 20)
			if err != nil {
				t.Fatal(err)
			}
			build, err := builder.Build(contributions)
			if err != nil {
				t.Fatal(err)
			}
			selected := build.Bundle().Fragments()
			if len(selected) != count || len(build.Omitted()) != 0 {
				t.Fatalf("selected=%d omitted=%d", len(selected), len(build.Omitted()))
			}
			for index := range selected {
				if selected[index].Digest() != fragments[index].Digest() || selected[index].LineageDigest() != fragments[index].LineageDigest() || selected[index].Trust() != fragments[index].Trust() || selected[index].ScopeDigest() != fragments[index].ScopeDigest() {
					t.Fatalf("fragment %d changed during composition", index)
				}
			}
		})
	}
}

func TestContextBuilderTrimsOnlyOptionalDependencyClosedFragments(t *testing.T) {
	requiredDescriptor := contextContributorFixture(t, "principal", ContextTrustUntrustedData, false, 100, 16*1024)
	optionalHigh := contextContributorFixture(t, "memory", ContextTrustUntrustedData, true, 20, 16*1024)
	optionalLow := contextContributorFixture(t, "recall", ContextTrustUntrustedData, true, 10, 16*1024)
	parent := contextContributionFragment(t, "principal", ContextTrustUntrustedData)
	high := contextContributionFragment(t, "memory", ContextTrustUntrustedData, parent)
	low := contextContributionFragment(t, "recall", ContextTrustUntrustedData)
	first, _ := NewContextContribution(requiredDescriptor, parent, 100)
	second, _ := NewContextContribution(optionalHigh, high, 100)
	third, _ := NewContextContribution(optionalLow, low, 100)
	builder, _ := NewContextBuilder(first.Bytes() + second.Bytes())
	build, err := builder.Build([]ContextContribution{first, second, third})
	if err != nil {
		t.Fatal(err)
	}
	selected := build.Bundle().Fragments()
	if len(selected) != 2 || selected[0].ID() != parent.ID() || selected[1].ID() != high.ID() || len(build.Omitted()) != 1 || build.Omitted()[0] != low.ID() {
		t.Fatalf("unexpected selection: selected=%v omitted=%v", selected, build.Omitted())
	}
}

func TestContextContributionRejectsTrustPromotionAndExpiredOutput(t *testing.T) {
	descriptor := contextContributorFixture(t, "external", ContextTrustUntrustedData, false, 1, 4096)
	policy := contextContributionFragment(t, "policy", ContextTrustPolicyInstruction)
	if _, err := NewContextContribution(descriptor, policy, 100); !errors.Is(err, ErrContextContributionInvalid) {
		t.Fatalf("trust promotion accepted: %v", err)
	}
	expiring, err := NewContextContributorDescriptor(ContextContributorDescriptorSpec{
		Key: "expiring", Version: "v1", Stability: ContextStabilityStep, Refresh: ContextRefreshStep,
		Authorization: ContextAuthorizationCurrent, Trust: ContextTrustUntrustedData, Lineage: ContextLineageRequired,
		Priority: 1, MaxBytes: 4096, RequireExpiry: true, MaximumAgeMillis: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	fragment := contextContributionFragment(t, "without-expiry", ContextTrustUntrustedData)
	if _, err = NewContextContribution(expiring, fragment, 100); !errors.Is(err, ErrContextContributionInvalid) {
		t.Fatalf("missing expiry accepted: %v", err)
	}
}
