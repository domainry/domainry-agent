package harnessscenario

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// MemoryBackend is the reference store for the Scenario contract. It is
// concurrency-safe and implements the same revision/fence/exact-replay rules
// as the SQL adapter; it does not emulate storage through JSON.
type MemoryBackend struct {
	mu       sync.Mutex
	initial  InitialRun
	current  harness.CommittedState
	journal  []harness.CommitRequest
	prepared map[harness.EffectID]harness.PreparedEffect
}

func NewMemoryBackend() *MemoryBackend {
	return &MemoryBackend{}
}

func (*MemoryBackend) Name() string { return "memory" }

func (backend *MemoryBackend) Initialize(_ context.Context, initial InitialRun) (harnessports.CommitDecisionStore, harnessports.PreparedEffectStore, error) {
	if backend == nil || !initial.valid() {
		return nil, nil, ErrScenarioInvalid
	}
	state, err := harness.NewState(initial.RunID)
	if err != nil {
		return nil, nil, fmt.Errorf("create memory scenario state: %w", err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.initial = initial
	backend.current = harness.CommittedState{
		RunNamespace: initial.Namespace, ScopeKey: initial.ScopeKey, Revision: 0, Fence: initial.Fence,
		Digest: harness.NewDigest([]byte("scenario-initial:" + string(initial.RunID))), State: state,
	}
	backend.journal = nil
	backend.prepared = make(map[harness.EffectID]harness.PreparedEffect)
	return backend, backend, nil
}

func (backend *MemoryBackend) CommitDecision(_ context.Context, request harness.CommitRequest) (harness.CommitReceipt, error) {
	if backend == nil {
		return harness.CommitReceipt{}, ErrScenarioInvalid
	}
	if err := request.Validate(); err != nil {
		return harness.CommitReceipt{}, err
	}
	digest, err := request.Digest()
	if err != nil {
		return harness.CommitReceipt{}, fmt.Errorf("digest memory scenario commit: %w", err)
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.current.RunNamespace != request.RunNamespace || backend.current.ScopeKey != request.ScopeKey || backend.current.State.RunID() != request.Decision.Transition.After.RunID() {
		return harness.CommitReceipt{}, harness.ErrRevisionConflict
	}
	if backend.current.Fence != request.Fence {
		return harness.CommitReceipt{}, harness.ErrFenceRejected
	}
	if backend.current.Revision == request.ExpectedRevision+1 && backend.current.Digest == digest {
		return harness.CommitReceipt{RunID: backend.current.State.RunID(), Revision: backend.current.Revision, Digest: digest, Duplicate: true}, nil
	}
	if backend.current.Revision != request.ExpectedRevision || !backend.current.State.Equal(request.Decision.Transition.Before) {
		return harness.CommitReceipt{}, harness.ErrRevisionConflict
	}
	for _, effect := range request.PreparedEffects {
		id := effect.Request().ID
		if _, exists := backend.prepared[id]; exists {
			return harness.CommitReceipt{}, harness.ErrRevisionConflict
		}
	}
	backend.current.Revision = request.Decision.Transition.After.Sequence()
	backend.current.State = request.Decision.Transition.After.Clone()
	backend.current.Digest = digest
	backend.journal = append(backend.journal, cloneCommitRequest(request))
	for _, effect := range request.PreparedEffects {
		backend.prepared[effect.Request().ID] = effect.Clone()
	}
	return harness.CommitReceipt{RunID: backend.current.State.RunID(), Revision: backend.current.Revision, Digest: digest}, nil
}

func (backend *MemoryBackend) LoadCommittedState(_ context.Context, namespace, scope string, runID harness.RunID) (harness.CommittedState, bool, error) {
	if backend == nil {
		return harness.CommittedState{}, false, ErrScenarioInvalid
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.current.RunNamespace != namespace || backend.current.ScopeKey != scope || backend.current.State.RunID() != runID {
		return harness.CommittedState{}, false, nil
	}
	value := backend.current
	value.State = backend.current.State.Clone()
	return value, true, nil
}

func (backend *MemoryBackend) LoadPreparedEffects(_ context.Context, namespace, scope string, runID harness.RunID, effectIDs []harness.EffectID) ([]harnessports.PreparedEffectRecord, error) {
	if backend == nil || len(effectIDs) == 0 {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.current.RunNamespace != namespace || backend.current.ScopeKey != scope || backend.current.State.RunID() != runID {
		return nil, harnessports.ErrPreparedEffectLoadInvalid
	}
	records := make([]harnessports.PreparedEffectRecord, len(effectIDs))
	for index, id := range effectIDs {
		prepared, found := backend.prepared[id]
		if !found {
			return nil, harnessports.ErrPreparedEffectLoadInvalid
		}
		records[index] = harnessports.PreparedEffectRecord{Index: index, EffectID: id, Prepared: prepared.Clone()}
	}
	return records, nil
}

func (backend *MemoryBackend) ReplaceFence(_ context.Context, initial InitialRun, fence harness.LeaseFence) error {
	if backend == nil || !fence.Valid() {
		return ErrScenarioInvalid
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.current.RunNamespace != initial.Namespace || backend.current.ScopeKey != initial.ScopeKey || backend.current.State.RunID() != initial.RunID || backend.current.Fence != initial.Fence || fence.Token <= initial.Fence.Token {
		return harness.ErrFenceRejected
	}
	backend.current.Fence = fence
	backend.initial.Fence = fence
	return nil
}

func (backend *MemoryBackend) Observe(_ context.Context, initial InitialRun) (Observation, error) {
	if backend == nil {
		return Observation{}, ErrScenarioInvalid
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.current.RunNamespace != initial.Namespace || backend.current.ScopeKey != initial.ScopeKey || backend.current.State.RunID() != initial.RunID {
		return Observation{}, errors.New("memory scenario Run not found")
	}
	committed := backend.current
	committed.State = committed.State.Clone()
	return Observation{Committed: committed, JournalEntries: len(backend.journal), PreparedEffects: len(backend.prepared)}, nil
}

var _ Backend = (*MemoryBackend)(nil)
var _ harnessports.CommitDecisionStore = (*MemoryBackend)(nil)
var _ harnessports.PreparedEffectStore = (*MemoryBackend)(nil)
