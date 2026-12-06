package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var ErrEffectCacheInvalid = errors.New("effect result cache invalid")

type EffectCacheLookup struct {
	ItemID string
	Key    harness.Digest
}

type EffectCacheLookupOutcome struct {
	ItemID string
	Key    harness.Digest
	Hit    bool
	Result harnessports.EffectResult
	Err    error
}

type EffectCacheWrite struct {
	ItemID string
	Key    harness.Digest
	Result harnessports.EffectResult
}

// EffectResultCache exposes collection-only I/O. Implementations must not
// implement GetMany/PutMany by calling a single-item backend method in a loop.
type EffectResultCache interface {
	GetMany(context.Context, []EffectCacheLookup) ([]EffectCacheLookupOutcome, error)
	PutMany(context.Context, []EffectCacheWrite) error
}

type memoryEffectResultCache struct {
	mu       sync.RWMutex
	capacity int
	values   map[harness.Digest]harnessports.EffectResult
	order    []harness.Digest
}

func NewMemoryEffectResultCache(capacity int) (EffectResultCache, error) {
	if capacity < 1 || capacity > 1_000_000 {
		return nil, ErrEffectCacheInvalid
	}
	return &memoryEffectResultCache{capacity: capacity, values: make(map[harness.Digest]harnessports.EffectResult, capacity)}, nil
}

func (cache *memoryEffectResultCache) GetMany(ctx context.Context, values []EffectCacheLookup) ([]EffectCacheLookupOutcome, error) {
	if cache == nil || len(values) == 0 {
		return nil, ErrEffectCacheInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cache.mu.RLock()
	defer cache.mu.RUnlock()
	outcomes := make([]EffectCacheLookupOutcome, len(values))
	for index, value := range values {
		outcomes[index] = EffectCacheLookupOutcome{ItemID: value.ItemID, Key: value.Key}
		if result, exists := cache.values[value.Key]; exists {
			outcomes[index].Hit = true
			outcomes[index].Result = result.Clone()
		}
	}
	return outcomes, nil
}

func (cache *memoryEffectResultCache) PutMany(ctx context.Context, values []EffectCacheWrite) error {
	if cache == nil || len(values) == 0 {
		return ErrEffectCacheInvalid
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cache.mu.Lock()
	defer cache.mu.Unlock()
	for _, value := range values {
		if !value.Key.Valid() || !value.Result.Valid() || value.Result.Outcome() != harness.EffectOutcomeSucceeded {
			return ErrEffectCacheInvalid
		}
		if _, exists := cache.values[value.Key]; !exists {
			cache.order = append(cache.order, value.Key)
		}
		cache.values[value.Key] = value.Result.Clone()
	}
	for len(cache.values) > cache.capacity {
		oldest := cache.order[0]
		cache.order = cache.order[1:]
		delete(cache.values, oldest)
	}
	return nil
}

func effectCacheKey(effect harness.PreparedEffect, descriptor harnessports.EffectDescriptor) (harness.Digest, bool, error) {
	request := effect.Request()
	if request.CacheIdentity == nil {
		return "", false, nil
	}
	if !descriptor.Cacheable() || descriptor.Mutability() != harness.EffectMutabilityRead || !request.CacheIdentity.Valid() {
		return "", false, ErrEffectCacheInvalid
	}
	identity := request.CacheIdentity
	raw, err := json.Marshal(struct {
		ActorKey           string         `json:"actor_key"`
		TenantKey          string         `json:"tenant_key"`
		HandlerKey         string         `json:"handler_key"`
		HandlerVersion     string         `json:"handler_version"`
		ParametersDigest   harness.Digest `json:"parameters_digest"`
		LineageDigest      harness.Digest `json:"lineage_digest"`
		SourceRevision     string         `json:"source_revision"`
		AuthorizationEpoch string         `json:"authorization_epoch"`
	}{
		ActorKey: identity.PrincipalScope(), TenantKey: identity.IsolationScope(), HandlerKey: descriptor.HandlerKey(), HandlerVersion: descriptor.Version(),
		ParametersDigest: identity.ParametersDigest(), LineageDigest: identity.LineageDigest(), SourceRevision: identity.SourceRevision(),
		AuthorizationEpoch: identity.AuthorizationEpoch(),
	})
	if err != nil {
		return "", false, fmt.Errorf("compile Effect cache key: %w", err)
	}
	return harness.NewDigest(raw), true, nil
}

func (dispatcher *EffectDispatcher) loadEffectCache(ctx context.Context, prepared []harness.PreparedEffect, resolutions []harnessports.EffectResolution) (map[int]harnessports.EffectResult, map[int]harness.Digest, error) {
	lookups := make([]EffectCacheLookup, 0, len(prepared))
	positions := make(map[harness.Digest][]int, len(prepared))
	keysByIndex := make(map[int]harness.Digest, len(prepared))
	for index, effect := range prepared {
		key, cacheable, err := effectCacheKey(effect, resolutions[index].Descriptor)
		if err != nil {
			return nil, nil, fmt.Errorf("Effect %q cache identity: %w", effect.Request().ID, err)
		}
		if !cacheable {
			continue
		}
		keysByIndex[index] = key
		if _, exists := positions[key]; !exists {
			lookups = append(lookups, EffectCacheLookup{ItemID: string(key), Key: key})
		}
		positions[key] = append(positions[key], index)
	}
	if len(lookups) == 0 {
		return nil, keysByIndex, nil
	}
	outcomes, err := dispatcher.cache.GetMany(ctx, lookups)
	if err != nil {
		return nil, nil, fmt.Errorf("get Effect cache batch: %w", err)
	}
	if len(outcomes) != len(lookups) {
		return nil, nil, ErrEffectCacheInvalid
	}
	hits := make(map[int]harnessports.EffectResult)
	seen := make(map[harness.Digest]struct{}, len(outcomes))
	for _, outcome := range outcomes {
		if outcome.Err != nil {
			return nil, nil, fmt.Errorf("get Effect cache item %q: %w", outcome.ItemID, outcome.Err)
		}
		if _, exists := positions[outcome.Key]; !exists || outcome.ItemID != string(outcome.Key) {
			return nil, nil, ErrEffectCacheInvalid
		}
		if _, duplicate := seen[outcome.Key]; duplicate {
			return nil, nil, ErrEffectCacheInvalid
		}
		seen[outcome.Key] = struct{}{}
		if !outcome.Hit {
			continue
		}
		if !outcome.Result.Valid() || outcome.Result.Outcome() != harness.EffectOutcomeSucceeded {
			return nil, nil, ErrEffectCacheInvalid
		}
		for _, index := range positions[outcome.Key] {
			hits[index] = outcome.Result.Clone()
		}
	}
	return hits, keysByIndex, nil
}

func (dispatcher *EffectDispatcher) storeEffectCache(ctx context.Context, outcomes []harnessports.EffectExecutionOutcome, hits map[int]harnessports.EffectResult, keys map[int]harness.Digest) error {
	writes := make([]EffectCacheWrite, 0, len(keys))
	seen := make(map[harness.Digest]harnessports.EffectResult, len(keys))
	for index, key := range keys {
		if _, cached := hits[index]; cached || outcomes[index].Err != nil || !outcomes[index].Result.Valid() || outcomes[index].Result.Outcome() != harness.EffectOutcomeSucceeded {
			continue
		}
		if previous, exists := seen[key]; exists {
			left, right := previous.Receipt(), outcomes[index].Result.Receipt()
			if left.Contract() != right.Contract() || left.Version() != right.Version() || left.Digest() != right.Digest() {
				return ErrEffectCacheInvalid
			}
			continue
		}
		result := outcomes[index].Result.Clone()
		seen[key] = result
		writes = append(writes, EffectCacheWrite{ItemID: string(key), Key: key, Result: result})
	}
	if len(writes) == 0 {
		return nil
	}
	if err := dispatcher.cache.PutMany(ctx, writes); err != nil {
		return fmt.Errorf("put Effect cache batch: %w", err)
	}
	return nil
}
