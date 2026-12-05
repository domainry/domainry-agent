package execution

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

type memoryProviderFixture struct {
	result harness.MemoryResult
	err    error
	calls  int
}

func (provider *memoryProviderFixture) ResolveMemory(context.Context, harness.MemoryRequest) (harness.MemoryResult, error) {
	provider.calls++
	return provider.result.Clone(), provider.err
}

type memoryRankerFixture struct {
	unknown bool
	calls   int
	seen    int
}

func (ranker *memoryRankerFixture) RankMemory(_ context.Context, request harness.MemoryRankRequest) (harness.MemoryRankResult, error) {
	ranker.calls++
	ranker.seen = len(request.Items)
	scores := make([]harness.MemoryRankScore, len(request.Items))
	for index, item := range request.Items {
		scores[index] = harness.MemoryRankScore{ProviderKey: item.ProviderKey, MemoryID: item.ID, Revision: item.Revision, Relevance: 1}
	}
	if ranker.unknown {
		scores = append(scores, harness.MemoryRankScore{ProviderKey: "business", MemoryID: "injected", Revision: "1", Relevance: 1})
	}
	return harness.MemoryRankResult{RequestID: request.RequestID, Ranker: "fixture", Scores: scores}, nil
}

func memoryPipelinePolicy(t *testing.T) harness.MemoryPolicy {
	t.Helper()
	policy, err := harness.NewMemoryPolicy(harness.MemoryPolicy{
		Enabled: true, Read: true, Write: true, ProviderKeys: []string{"business"},
		RetrievalMode: harness.MemoryRetrievalHybrid, MaxItems: harness.MemoryMaximumItems, MaxBytes: harness.MemoryMaximumBytes,
	})
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func memoryPipelineRequest(t *testing.T) harness.MemoryRequest {
	t.Helper()
	return harness.MemoryRequest{
		RequestID: "request-one", Consumer: "test", ScopeKey: "tenant", PrincipalID: "principal",
		Partitions: []harness.MemoryPartition{{Kind: "tenant", Priority: 100}}, RunID: "run", AttemptID: "run:attempt:1", Query: "architecture", Policy: memoryPipelinePolicy(t),
	}
}

func memoryPipelineItem(index int) harness.MemoryItem {
	id := fmt.Sprintf("item-%03d", index)
	return harness.MemoryItem{
		ID: id, ProviderKey: "business", Revision: "revision-1", Kind: "fact", PartitionKind: "tenant",
		Title: "architecture", Content: "Architecture fact " + id, Status: harness.MemoryStatusActive,
		Importance: .5, Confidence: .8, Source: harness.MemorySource{ProviderKey: "business", SourceID: id, SourceRevision: "revision-1"}, UpdatedAt: 1_700_000_000_000,
	}
}

func TestMemoryPipelineUsesCollectionBoundariesAndStableAttemptSnapshot(t *testing.T) {
	items := make([]harness.MemoryItem, 100)
	for index := range items {
		items[index] = memoryPipelineItem(index)
	}
	provider := &memoryProviderFixture{result: harness.MemoryResult{
		RequestID: "request-one", Providers: []harness.MemoryProviderResult{{ProviderKey: "business", Revision: "provider-revision-1", Items: items}},
	}}
	ranker := &memoryRankerFixture{}
	pipeline, err := NewMemoryPipeline(provider, ranker)
	if err != nil {
		t.Fatal(err)
	}
	request := memoryPipelineRequest(t)
	first, err := pipeline.Resolve(t.Context(), request, 1_700_000_100_000)
	if err != nil {
		t.Fatal(err)
	}
	second, err := pipeline.Resolve(t.Context(), request, 1_700_000_200_000)
	if err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 || ranker.calls != 2 || ranker.seen != harness.MemoryMaximumRankItems {
		t.Fatalf("collection boundaries provider=%d ranker=%d ranked=%d", provider.calls, ranker.calls, ranker.seen)
	}
	if len(first.Items) != harness.MemoryMaximumItems {
		t.Fatalf("selected %d items", len(first.Items))
	}
	if first.ID != second.ID || first.ContentHash != second.ContentHash || first.QueryHash != second.QueryHash {
		t.Fatalf("same Attempt/source revision changed frozen identity: first=%+v second=%+v", first, second)
	}
}

func TestMemoryPipelineRejectsRankerCandidateInjection(t *testing.T) {
	provider := &memoryProviderFixture{result: harness.MemoryResult{
		RequestID: "request-one", Providers: []harness.MemoryProviderResult{{ProviderKey: "business", Revision: "provider-revision-1", Items: []harness.MemoryItem{memoryPipelineItem(1)}}},
	}}
	pipeline, err := NewMemoryPipeline(provider, &memoryRankerFixture{unknown: true})
	if err != nil {
		t.Fatal(err)
	}
	_, err = pipeline.Resolve(t.Context(), memoryPipelineRequest(t), 1_700_000_100_000)
	if !errors.Is(err, harness.ErrMemoryRankInvalid) {
		t.Fatalf("ranker injection was not rejected: %v", err)
	}
}

func TestMemoryPipelineRequiresProviderRevisionAndReturnsProviderFailure(t *testing.T) {
	request := memoryPipelineRequest(t)
	provider := &memoryProviderFixture{result: harness.MemoryResult{
		RequestID: request.RequestID, Providers: []harness.MemoryProviderResult{{ProviderKey: "business", Items: []harness.MemoryItem{memoryPipelineItem(1)}}},
	}}
	pipeline, err := NewMemoryPipeline(provider, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pipeline.Resolve(t.Context(), request, 1_700_000_100_000); !errors.Is(err, harness.ErrMemoryResultInvalid) {
		t.Fatalf("missing provider revision was accepted: %v", err)
	}
	want := errors.New("backend unavailable")
	provider.err = want
	if _, err = pipeline.Resolve(t.Context(), request, 1_700_000_100_000); !errors.Is(err, want) || err == want {
		t.Fatalf("provider error lost stage context: %v", err)
	}
}
