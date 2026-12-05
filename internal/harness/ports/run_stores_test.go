package ports

import (
	"context"
	"errors"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

type runStoresTestStore struct{}

func (*runStoresTestStore) CommitDecision(context.Context, harness.CommitRequest) (harness.CommitReceipt, error) {
	return harness.CommitReceipt{}, nil
}

func (*runStoresTestStore) LoadCommittedState(context.Context, string, string, harness.RunID) (harness.CommittedState, bool, error) {
	return harness.CommittedState{}, false, nil
}

func (*runStoresTestStore) LoadPreparedEffects(context.Context, string, string, harness.RunID, []harness.EffectID) ([]PreparedEffectRecord, error) {
	return nil, nil
}

func TestRunStoresRejectMissingAndTypedNilCapabilities(t *testing.T) {
	store := &runStoresTestStore{}
	var typedNil *runStoresTestStore
	for _, test := range []struct {
		name     string
		commits  CommitDecisionStore
		prepared PreparedEffectStore
	}{
		{name: "missing commits", prepared: store},
		{name: "missing prepared effects", commits: store},
		{name: "typed nil commits", commits: typedNil, prepared: store},
		{name: "typed nil prepared effects", commits: store, prepared: typedNil},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := NewRunStores(test.commits, test.prepared); !errors.Is(err, ErrRunStoresInvalid) {
				t.Fatalf("error=%v", err)
			}
		})
	}
}

func TestRunStoresCapabilityDigestIsStableAndContainsNoImplementationData(t *testing.T) {
	firstStore, secondStore := &runStoresTestStore{}, &runStoresTestStore{}
	first, err := NewRunStores(firstStore, firstStore)
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewRunStores(secondStore, secondStore)
	if err != nil {
		t.Fatal(err)
	}
	if !first.Valid() || first.CapabilityDigest() == "" || first.CapabilityDigest() != second.CapabilityDigest() {
		t.Fatalf("first=%q second=%q", first.CapabilityDigest(), second.CapabilityDigest())
	}
}
