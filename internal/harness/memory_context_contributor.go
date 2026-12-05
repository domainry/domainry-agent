package harness

import (
	"encoding/json"
	"fmt"
)

const memoryContextContributorVersion = "harn-072.v1"

// MemoryContextContributor is the only Harness projection from a frozen
// MemorySnapshot into model Context. It emits untrusted data with immutable
// lineage; callers never concatenate Memory content into a prompt string.
type MemoryContextContributor struct {
	descriptor ContextContributorDescriptor
}

func NewMemoryContextContributor(maxBytes int) (*MemoryContextContributor, error) {
	descriptor, err := NewContextContributorDescriptor(ContextContributorDescriptorSpec{
		Key: "memory.snapshot", Version: memoryContextContributorVersion,
		Stability: ContextStabilityRun, Refresh: ContextRefreshNever, Authorization: ContextAuthorizationCurrent,
		Trust: ContextTrustUntrustedData, Lineage: ContextLineageRequired, Priority: 1_000, MaxBytes: maxBytes, Optional: true,
	})
	if err != nil {
		return nil, err
	}
	return &MemoryContextContributor{descriptor: descriptor}, nil
}

func (contributor *MemoryContextContributor) Descriptor() ContextContributorDescriptor {
	if contributor == nil {
		return ContextContributorDescriptor{}
	}
	return contributor.descriptor
}

func (contributor *MemoryContextContributor) Contribute(snapshot MemorySnapshot, scopeDigest Digest, capturedAt int64) (ContextContribution, error) {
	if contributor == nil || !contributor.descriptor.Valid() || !snapshot.Valid() || !scopeDigest.Valid() || capturedAt <= 0 {
		return ContextContribution{}, ErrContextContributionInvalid
	}
	payload := struct {
		ContextType string       `json:"context_type"`
		SnapshotID  string       `json:"snapshot_id"`
		ContentHash Digest       `json:"content_hash"`
		FrozenAt    int64        `json:"frozen_at"`
		Items       []MemoryItem `json:"items"`
	}{ContextType: "memory_snapshot", SnapshotID: snapshot.ID, ContentHash: snapshot.ContentHash, FrozenAt: snapshot.FrozenAt, Items: cloneMemoryItems(snapshot.Items)}
	raw, err := json.Marshal(payload)
	if err != nil {
		return ContextContribution{}, fmt.Errorf("encode Memory Context payload: %w", err)
	}
	payloadDigest := NewDigest(raw)
	identity := NewDigest([]byte(snapshot.ID + "\x00" + string(snapshot.ContentHash) + "\x00" + string(scopeDigest)))
	fragment, err := FreezeContextFragment(ContextFragmentSpec{
		ID: FragmentID("memory-" + string(identity[:32])), Kind: ContextKindData, Trust: ContextTrustUntrustedData, ScopeDigest: scopeDigest,
		Origin: ContextOrigin{Class: ContextOriginExternalData, Locator: "memory-snapshot:" + snapshot.ID, Revision: string(snapshot.ContentHash), Digest: payloadDigest},
	}, payload)
	if err != nil {
		return ContextContribution{}, fmt.Errorf("freeze Memory Context fragment: %w", err)
	}
	return NewContextContribution(contributor.descriptor, fragment, capturedAt)
}

func (contributor *MemoryContextContributor) Envelope(snapshot MemorySnapshot, scopeDigest Digest, capturedAt int64) (ContextObjectEnvelope, error) {
	contribution, err := contributor.Contribute(snapshot, scopeDigest, capturedAt)
	if err != nil {
		return ContextObjectEnvelope{}, err
	}
	return NewContextObjectEnvelope(contribution.Fragment())
}
