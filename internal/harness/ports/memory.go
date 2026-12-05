package ports

import (
	"context"

	"github.com/domainry/domainry-agent/internal/harness"
)

// MemoryProvider resolves every allowed source for one request in one
// collection boundary. Implementations should issue backend batch queries and
// return independently revision-bound provider results.
type MemoryProvider interface {
	ResolveMemory(context.Context, harness.MemoryRequest) (harness.MemoryResult, error)
}

// MemoryRanker may only score the exact provider/id/revision tuples supplied
// by the Harness. It cannot return item content or introduce candidates.
type MemoryRanker interface {
	RankMemory(context.Context, harness.MemoryRankRequest) (harness.MemoryRankResult, error)
}

// MemoryCandidateSink owns a whole candidate collection. The Harness never
// loops over candidates and invokes a single-candidate persistence method.
type MemoryCandidateSink interface {
	SubmitMemoryCandidates(context.Context, harness.CandidateRequest) ([]harness.CandidateReceipt, error)
}
