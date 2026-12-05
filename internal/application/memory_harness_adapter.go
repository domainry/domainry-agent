package application

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
)

type sdkMemoryProviderCollection struct {
	request   agentsdk.MemoryContextRequest
	providers []agentsdk.MemoryContextProvider
}

// ResolveMemory is one collection boundary for the Harness. The current SDK
// exposes independent source providers, so the edge adapter executes them
// concurrently and returns their stable configured order. Enterprise owner
// adapters can replace this with one physical backend batch without changing
// the pipeline.
func (provider sdkMemoryProviderCollection) ResolveMemory(ctx context.Context, request harness.MemoryRequest) (harness.MemoryResult, error) {
	if request.RequestID == "" || len(provider.providers) == 0 {
		return harness.MemoryResult{}, fmt.Errorf("Memory provider collection is incomplete")
	}
	results := make([]agentsdk.MemoryContextResult, len(provider.providers))
	if len(provider.providers) == 1 {
		result, err := provider.providers[0].ResolveMemoryContext(ctx, provider.request)
		if err != nil {
			return harness.MemoryResult{}, fmt.Errorf("resolve Memory provider 0: %w", err)
		}
		results[0] = result
	} else {
		type providerOutcome struct {
			index  int
			result agentsdk.MemoryContextResult
			err    error
		}
		outcomes := make(chan providerOutcome, len(provider.providers))
		callCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		for index, value := range provider.providers {
			index, value := index, value
			go func() {
				result, err := value.ResolveMemoryContext(callCtx, provider.request)
				outcomes <- providerOutcome{index: index, result: result, err: err}
			}()
		}
		var failures []error
		for range provider.providers {
			outcome := <-outcomes
			if outcome.err != nil {
				failures = append(failures, fmt.Errorf("resolve Memory provider %d: %w", outcome.index, outcome.err))
				cancel()
				continue
			}
			results[outcome.index] = outcome.result
		}
		if len(failures) != 0 {
			return harness.MemoryResult{}, errors.Join(failures...)
		}
	}
	out := harness.MemoryResult{RequestID: request.RequestID, Providers: make([]harness.MemoryProviderResult, len(results))}
	for index := range results {
		converted, err := harnessMemoryProviderResult(results[index])
		if err != nil {
			return harness.MemoryResult{}, fmt.Errorf("convert Memory provider %d: %w", index, err)
		}
		out.Providers[index] = converted
	}
	return out, nil
}

type sdkMemoryRankerAdapter struct {
	request agentsdk.MemoryContextRequest
	ranker  agentsdk.MemoryContextRanker
}

func (adapter sdkMemoryRankerAdapter) RankMemory(ctx context.Context, request harness.MemoryRankRequest) (harness.MemoryRankResult, error) {
	items := make([]agentsdk.MemoryContextItem, len(request.Items))
	for index := range request.Items {
		items[index] = enterprisememory.ToSDKItem(request.Items[index])
	}
	ranked, err := adapter.ranker.RankMemoryContext(ctx, agentsdk.MemoryContextRankRequest{Context: adapter.request, Items: items})
	if err != nil {
		return harness.MemoryRankResult{}, err
	}
	out := harness.MemoryRankResult{RequestID: request.RequestID, Ranker: ranked.Ranker, Usage: cloneTaskMap(ranked.Usage), Scores: make([]harness.MemoryRankScore, len(ranked.Scores))}
	for index, score := range ranked.Scores {
		out.Scores[index] = harness.MemoryRankScore{ProviderKey: score.ProviderKey, MemoryID: score.MemoryID, Revision: score.Revision, Relevance: score.Relevance}
	}
	return out, nil
}

func resolveMemorySnapshotWithHarness(ctx context.Context, request agentsdk.MemoryContextRequest, attemptID string, providers []agentsdk.MemoryContextProvider, ranker agentsdk.MemoryContextRanker, now time.Time) (agentsdk.MemoryContextSnapshot, error) {
	if len(providers) == 0 {
		return agentsdk.MemoryContextSnapshot{}, fmt.Errorf("Memory provider collection is empty")
	}
	policy, err := harnessMemoryPolicy(request.Policy, request.Preference)
	if err != nil {
		return agentsdk.MemoryContextSnapshot{}, fmt.Errorf("compile Harness Memory policy: %w", err)
	}
	requestID := "memory:" + request.RunID + ":" + attemptID
	harnessRequest := harness.MemoryRequest{
		RequestID: requestID, Consumer: request.Consumer, RuntimeID: request.RuntimeID, TenantID: request.TenantID,
		PrincipalID: request.UserID, RoleKey: request.RoleKey, AuthorizationRevision: request.AuthorizationRevision,
		Partitions: sdkMemoryPartitions(request), RunID: request.RunID,
		AttemptID: attemptID, Query: request.Query, Policy: policy,
	}
	provider := sdkMemoryProviderCollection{request: request, providers: append([]agentsdk.MemoryContextProvider(nil), providers...)}
	var pipeline *execution.MemoryPipeline
	if ranker != nil {
		pipeline, err = execution.NewMemoryPipeline(provider, &sdkMemoryRankerAdapter{request: request, ranker: ranker})
	} else {
		pipeline, err = execution.NewMemoryPipeline(provider, nil)
	}
	if err != nil {
		return agentsdk.MemoryContextSnapshot{}, err
	}
	snapshot, err := pipeline.Resolve(ctx, harnessRequest, now.UTC().UnixMilli())
	if err != nil {
		return agentsdk.MemoryContextSnapshot{}, err
	}
	return enterprisememory.ToSDKSnapshot(snapshot), nil
}

func harnessMemoryPolicy(policy agentsdk.AgentMemoryPolicy, preference agentsdk.AgentMemoryPreference) (harness.MemoryPolicy, error) {
	providers := append([]string(nil), policy.ProviderKeys...)
	if policy.ReferenceSaved {
		providers = append(providers, agentsdk.AgentMemoryProviderPersonal)
	}
	if policy.ReferenceHistory {
		providers = append(providers, agentsdk.AgentMemoryProviderHistory)
	}
	read, write := effectiveMemoryPreference(policy, preference)
	if !read && !write {
		return harness.DisabledMemoryPolicy(), nil
	}
	retrieval := ""
	if read {
		retrieval = agentsdk.EffectiveAgentMemoryRetrievalMode(policy, preference)
	}
	return harness.NewMemoryPolicy(harness.MemoryPolicy{
		Enabled: true, Read: read, Write: write, ProviderKeys: providers, RetrievalMode: retrieval,
		RequiredPartition: valueWhen(preference.ProjectOnly, agentsdk.ConversationMemoryScopeProject), MaxItems: policy.MaxItems, MaxBytes: policy.MaxBytes,
	})
}

func harnessMemoryProviderResult(result agentsdk.MemoryContextResult) (harness.MemoryProviderResult, error) {
	providerKey := strings.TrimSpace(result.ProviderKey)
	revision := strings.TrimSpace(result.Revision)
	if providerKey == "" || revision == "" {
		return harness.MemoryProviderResult{}, fmt.Errorf("provider key and revision are required")
	}
	out := harness.MemoryProviderResult{ProviderKey: providerKey, Revision: revision, Items: make([]harness.MemoryItem, len(result.Items)), Receipts: make([]harness.MemoryReceipt, len(result.Receipts))}
	for index := range result.Items {
		out.Items[index] = enterprisememory.ToHarnessItem(result.Items[index])
	}
	for index, receipt := range result.Receipts {
		out.Receipts[index] = harness.MemoryReceipt{
			ProviderKey: receipt.ProviderKey, MemoryID: receipt.MemoryID, Revision: receipt.Revision,
			Decision: receipt.Decision, Reasons: append([]string(nil), receipt.Reasons...), Score: receipt.Score, ContentHash: harness.Digest(receipt.ContentHash),
		}
	}
	return out, nil
}

func timeMillis(value time.Time) int64 {
	if value.IsZero() {
		return 0
	}
	return value.UTC().UnixMilli()
}

func memoryAttemptID(runID string, attempt int) string {
	return strings.TrimSpace(runID) + ":attempt:" + strconv.Itoa(max(1, attempt))
}

func sdkMemoryPartitions(request agentsdk.MemoryContextRequest) []harness.MemoryPartition {
	partitions := []harness.MemoryPartition{{Kind: agentsdk.ConversationMemoryScopeTenant, Priority: 100}}
	if request.ConversationID != "" {
		partitions = append(partitions, harness.MemoryPartition{Kind: agentsdk.ConversationMemoryScopeConversation, Key: request.ConversationID, Priority: 200})
	}
	if request.ProjectID != "" {
		partitions = append(partitions, harness.MemoryPartition{Kind: agentsdk.ConversationMemoryScopeProject, Key: request.ProjectID, Priority: 250})
	}
	if request.TaskID != "" {
		partitions = append(partitions, harness.MemoryPartition{Kind: agentsdk.ConversationMemoryScopeTask, Key: request.TaskID, Priority: 300})
	}
	return partitions
}

func valueWhen(condition bool, value string) string {
	if condition {
		return value
	}
	return ""
}
