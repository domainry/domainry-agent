package application

import (
	"context"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type fixedMemoryContextProvider struct{ result agentsdk.MemoryContextResult }

func (provider fixedMemoryContextProvider) ResolveMemoryContext(context.Context, agentsdk.MemoryContextRequest) (agentsdk.MemoryContextResult, error) {
	return provider.result, nil
}

// BuildMemoryContextSnapshotForEvaluation executes the production ranking and
// selection path for a fixed provider result. It exists so offline benchmarks
// measure the shipped policy gates, relevance merge, budgets and receipts
// instead of a second implementation that merely resembles them.
func BuildMemoryContextSnapshotForEvaluation(ctx context.Context, request agentsdk.MemoryContextRequest, results []agentsdk.MemoryContextResult, ranker agentsdk.MemoryContextRanker, now time.Time) (agentsdk.MemoryContextSnapshot, error) {
	if len(results) == 0 {
		return agentsdk.MemoryContextSnapshot{}, fmt.Errorf("evaluation Memory provider results are empty")
	}
	providers := make([]agentsdk.MemoryContextProvider, len(results))
	for index := range results {
		providers[index] = fixedMemoryContextProvider{result: results[index]}
	}
	return resolveMemorySnapshotWithHarness(ctx, effectiveMemoryContextRequest(request), "evaluation:"+request.RunID, providers, ranker, now)
}
