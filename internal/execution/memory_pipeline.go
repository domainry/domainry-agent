package execution

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var ErrMemoryPipelineInvalid = errors.New("memory pipeline invalid")

type MemoryPipeline struct {
	provider harnessports.MemoryProvider
	ranker   harnessports.MemoryRanker
}

type MemoryCandidatePipeline struct {
	sink harnessports.MemoryCandidateSink
}

func NewMemoryCandidatePipeline(sink harnessports.MemoryCandidateSink) (*MemoryCandidatePipeline, error) {
	if sink == nil {
		return nil, fmt.Errorf("%w: candidate sink is required", ErrMemoryPipelineInvalid)
	}
	return &MemoryCandidatePipeline{sink: sink}, nil
}

func (pipeline *MemoryCandidatePipeline) Submit(ctx context.Context, request harness.CandidateRequest) ([]harness.CandidateReceipt, error) {
	if pipeline == nil || pipeline.sink == nil || !request.Valid() {
		return nil, fmt.Errorf("%w: candidate request", ErrMemoryPipelineInvalid)
	}
	receipts, err := pipeline.sink.SubmitMemoryCandidates(ctx, request)
	if err != nil {
		return nil, fmt.Errorf("submit Memory candidate collection: %w", err)
	}
	if len(receipts) != len(request.Candidates) {
		return nil, fmt.Errorf("%w: candidate receipt cardinality", harness.ErrMemoryResultInvalid)
	}
	expected := make(map[string]struct{}, len(request.Candidates))
	for _, candidate := range request.Candidates {
		expected[candidate.ID] = struct{}{}
	}
	seen := make(map[string]struct{}, len(receipts))
	out := make([]harness.CandidateReceipt, len(receipts))
	for index, receipt := range receipts {
		if !receipt.Valid() {
			return nil, fmt.Errorf("%w: candidate receipt %d", harness.ErrMemoryResultInvalid, index)
		}
		if _, exists := expected[receipt.CandidateID]; !exists {
			return nil, fmt.Errorf("%w: unknown candidate receipt", harness.ErrMemoryResultInvalid)
		}
		if _, duplicate := seen[receipt.CandidateID]; duplicate {
			return nil, fmt.Errorf("%w: duplicate candidate receipt", harness.ErrMemoryResultInvalid)
		}
		seen[receipt.CandidateID] = struct{}{}
		out[index] = receipt
	}
	return out, nil
}

func NewMemoryPipeline(provider harnessports.MemoryProvider, ranker harnessports.MemoryRanker) (*MemoryPipeline, error) {
	if provider == nil {
		return nil, fmt.Errorf("%w: provider is required", ErrMemoryPipelineInvalid)
	}
	return &MemoryPipeline{provider: provider, ranker: ranker}, nil
}

// Resolve performs one collection provider call, one optional collection rank
// call, deterministic merge/select, and immutable freeze. External failures
// are returned with stage context; none are converted to an empty snapshot.
func (pipeline *MemoryPipeline) Resolve(ctx context.Context, request harness.MemoryRequest, frozenAt int64) (harness.MemorySnapshot, error) {
	if pipeline == nil || pipeline.provider == nil || !request.Valid() || !request.Policy.Enabled || !request.Policy.Read || frozenAt <= 0 {
		return harness.MemorySnapshot{}, fmt.Errorf("%w: request", ErrMemoryPipelineInvalid)
	}
	result, err := pipeline.provider.ResolveMemory(ctx, request)
	if err != nil {
		return harness.MemorySnapshot{}, fmt.Errorf("resolve Memory providers: %w", err)
	}
	providers, err := validateMemoryProviderResult(request, result)
	if err != nil {
		return harness.MemorySnapshot{}, err
	}
	var ranking *harness.MemoryRankingEvidence
	if pipeline.ranker != nil && request.Policy.RetrievalMode == harness.MemoryRetrievalHybrid && strings.TrimSpace(request.Query) != "" {
		providers, ranking, err = pipeline.rank(ctx, request, providers, frozenAt)
		if err != nil {
			return harness.MemorySnapshot{}, err
		}
	}
	items, receipts, err := selectMemory(request, providers, frozenAt)
	if err != nil {
		return harness.MemorySnapshot{}, err
	}
	queryHash := harness.NewDigest([]byte(request.Query))
	snapshot, err := harness.NewMemorySnapshot(request.Consumer, request.AttemptID, queryHash, items, receipts, ranking, frozenAt, request.TenantID+"\x00"+request.RunID)
	if err != nil {
		return harness.MemorySnapshot{}, fmt.Errorf("freeze Memory snapshot: %w", err)
	}
	return snapshot, nil
}

func validateMemoryProviderResult(request harness.MemoryRequest, result harness.MemoryResult) ([]harness.MemoryProviderResult, error) {
	if result.RequestID != request.RequestID || len(result.Providers) > 128 {
		return nil, fmt.Errorf("%w: provider collection identity", harness.ErrMemoryResultInvalid)
	}
	providers := make([]harness.MemoryProviderResult, len(result.Providers))
	providerKeys := make(map[string]struct{}, len(result.Providers))
	itemKeys := make(map[string]struct{})
	provided := 0
	for index, value := range result.Providers {
		provider := value.Clone()
		provider.ProviderKey = strings.TrimSpace(provider.ProviderKey)
		provider.Revision = strings.TrimSpace(provider.Revision)
		if provider.ProviderKey == "" || len(provider.ProviderKey) > 128 || provider.Revision == "" || len(provider.Revision) > 128 || !request.Policy.AllowsProvider(provider.ProviderKey) {
			return nil, fmt.Errorf("%w: provider key or revision", harness.ErrMemoryResultInvalid)
		}
		if _, duplicate := providerKeys[provider.ProviderKey]; duplicate {
			return nil, fmt.Errorf("%w: duplicate provider %q", harness.ErrMemoryResultInvalid, provider.ProviderKey)
		}
		providerKeys[provider.ProviderKey] = struct{}{}
		provided += len(provider.Items) + len(provider.Receipts)
		if provided > harness.MemoryMaximumCandidates {
			return nil, fmt.Errorf("%w: candidate limit", harness.ErrMemoryResultInvalid)
		}
		for itemIndex := range provider.Items {
			item := provider.Items[itemIndex].Clone()
			item.ProviderKey = strings.TrimSpace(item.ProviderKey)
			if !item.Valid() || item.ProviderKey != provider.ProviderKey {
				return nil, fmt.Errorf("%w: provider %q item", harness.ErrMemoryResultInvalid, provider.ProviderKey)
			}
			key := memoryTuple(item.ProviderKey, item.ID, "")
			if _, duplicate := itemKeys[key]; duplicate {
				return nil, fmt.Errorf("%w: multiple revisions for %q", harness.ErrMemoryResultInvalid, key)
			}
			itemKeys[key] = struct{}{}
			provider.Items[itemIndex] = item
		}
		for _, receipt := range provider.Receipts {
			if !receipt.Valid() || receipt.ProviderKey != provider.ProviderKey || receipt.Decision != harness.MemoryDecisionExcluded {
				return nil, fmt.Errorf("%w: provider %q receipt", harness.ErrMemoryResultInvalid, provider.ProviderKey)
			}
		}
		providers[index] = provider
	}
	return providers, nil
}

type memoryRankPosition struct {
	providerIndex int
	itemIndex     int
	item          harness.MemoryItem
	baseScore     float64
	size          int
}

func (pipeline *MemoryPipeline) rank(ctx context.Context, request harness.MemoryRequest, providers []harness.MemoryProviderResult, frozenAt int64) ([]harness.MemoryProviderResult, *harness.MemoryRankingEvidence, error) {
	candidates := make([]memoryRankPosition, 0)
	for providerIndex := range providers {
		for itemIndex, item := range providers[providerIndex].Items {
			baseScore, _, eligible := gateMemoryItem(request, item, frozenAt)
			if !eligible {
				continue
			}
			raw, err := json.Marshal(item)
			if err != nil {
				return nil, nil, fmt.Errorf("encode Memory rank candidate: %w", err)
			}
			candidates = append(candidates, memoryRankPosition{
				providerIndex: providerIndex, itemIndex: itemIndex, item: item,
				baseScore: baseScore + max(item.Relevance, memoryLexicalRelevance(item, request.Query))*100, size: len(raw),
			})
		}
	}
	if len(candidates) == 0 {
		return providers, nil, nil
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].baseScore != candidates[j].baseScore {
			return candidates[i].baseScore > candidates[j].baseScore
		}
		if candidates[i].item.UpdatedAt != candidates[j].item.UpdatedAt {
			return candidates[i].item.UpdatedAt > candidates[j].item.UpdatedAt
		}
		return memoryTuple(candidates[i].item.ProviderKey, candidates[i].item.ID, candidates[i].item.Revision) < memoryTuple(candidates[j].item.ProviderKey, candidates[j].item.ID, candidates[j].item.Revision)
	})
	items := make([]harness.MemoryItem, 0, min(len(candidates), harness.MemoryMaximumRankItems))
	positions := make(map[string]memoryRankPosition, len(candidates))
	used := 0
	for _, candidate := range candidates {
		if len(items) == harness.MemoryMaximumRankItems || candidate.size > harness.MemoryMaximumRankBytes || used+candidate.size > harness.MemoryMaximumRankBytes {
			continue
		}
		used += candidate.size
		items = append(items, candidate.item.Clone())
		positions[memoryTuple(candidate.item.ProviderKey, candidate.item.ID, candidate.item.Revision)] = candidate
	}
	if len(items) == 0 {
		return providers, nil, nil
	}
	ranked, err := pipeline.ranker.RankMemory(ctx, harness.MemoryRankRequest{RequestID: request.RequestID, Context: request, Items: items})
	if err != nil {
		return nil, nil, fmt.Errorf("rank Memory candidates: %w", err)
	}
	usage, usageErr := json.Marshal(ranked.Usage)
	if ranked.RequestID != request.RequestID || len(ranked.Ranker) > 128 || usageErr != nil || len(usage) > 16<<10 || len(ranked.Scores) > len(items) {
		return nil, nil, fmt.Errorf("%w: evidence", harness.ErrMemoryRankInvalid)
	}
	out := make([]harness.MemoryProviderResult, len(providers))
	for index := range providers {
		out[index] = providers[index].Clone()
	}
	seen := make(map[string]struct{}, len(ranked.Scores))
	for _, score := range ranked.Scores {
		key := memoryTuple(strings.TrimSpace(score.ProviderKey), strings.TrimSpace(score.MemoryID), strings.TrimSpace(score.Revision))
		position, exists := positions[key]
		if !exists || !finiteMemoryUnit(score.Relevance) {
			return nil, nil, fmt.Errorf("%w: unknown score tuple", harness.ErrMemoryRankInvalid)
		}
		if _, duplicate := seen[key]; duplicate {
			return nil, nil, fmt.Errorf("%w: duplicate score tuple", harness.ErrMemoryRankInvalid)
		}
		seen[key] = struct{}{}
		item := out[position.providerIndex].Items[position.itemIndex]
		if score.Relevance > item.Relevance {
			item.Relevance = score.Relevance
			item.RelevanceSource = "semantic_ranker"
			out[position.providerIndex].Items[position.itemIndex] = item
		}
	}
	scoreRaw, err := json.Marshal(ranked.Scores)
	if err != nil {
		return nil, nil, fmt.Errorf("encode Memory rank evidence: %w", err)
	}
	usageCopy, err := cloneMemoryUsage(ranked.Usage)
	if err != nil {
		return nil, nil, fmt.Errorf("clone Memory rank usage: %w", err)
	}
	evidence := &harness.MemoryRankingEvidence{
		Ranker: ranked.Ranker, CandidateCount: len(items), ScoreCount: len(ranked.Scores),
		ScoresHash: harness.NewDigest(scoreRaw), Usage: usageCopy,
	}
	return out, evidence, nil
}

type scoredMemoryItem struct {
	item    harness.MemoryItem
	score   float64
	reasons []string
	size    int
}

func selectMemory(request harness.MemoryRequest, providers []harness.MemoryProviderResult, now int64) ([]harness.MemoryItem, []harness.MemoryReceipt, error) {
	candidates := make([]scoredMemoryItem, 0)
	receipts := make([]harness.MemoryReceipt, 0)
	for _, provider := range providers {
		receipts = append(receipts, provider.Receipts...)
		for _, item := range provider.Items {
			score, reasons, eligible := scoreMemoryItem(request, item, now)
			contentHash, err := harness.MemoryItemDigest(item)
			if err != nil {
				return nil, nil, err
			}
			if !eligible {
				receipts = append(receipts, harness.MemoryReceipt{ProviderKey: item.ProviderKey, MemoryID: item.ID, Revision: item.Revision, Decision: harness.MemoryDecisionExcluded, Reasons: reasons, Score: score, ContentHash: contentHash})
				continue
			}
			raw, err := json.Marshal(item)
			if err != nil {
				return nil, nil, fmt.Errorf("encode Memory selection candidate: %w", err)
			}
			candidates = append(candidates, scoredMemoryItem{item: item, score: score, reasons: reasons, size: len(raw)})
		}
	}
	superseded := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if candidate.item.SupersedesID != "" {
			superseded[memoryTuple(candidate.item.ProviderKey, candidate.item.SupersedesID, "")] = struct{}{}
		}
	}
	filtered := candidates[:0]
	for _, candidate := range candidates {
		if _, excluded := superseded[memoryTuple(candidate.item.ProviderKey, candidate.item.ID, "")]; excluded {
			receipt, err := excludedMemoryReceipt(candidate, "superseded")
			if err != nil {
				return nil, nil, err
			}
			receipts = append(receipts, receipt)
			continue
		}
		filtered = append(filtered, candidate)
	}
	candidates = filtered
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		if candidates[i].item.UpdatedAt != candidates[j].item.UpdatedAt {
			return candidates[i].item.UpdatedAt > candidates[j].item.UpdatedAt
		}
		return memoryTuple(candidates[i].item.ProviderKey, candidates[i].item.ID, candidates[i].item.Revision) < memoryTuple(candidates[j].item.ProviderKey, candidates[j].item.ID, candidates[j].item.Revision)
	})
	maxItems, maxBytes := request.Policy.MaxItems, request.Policy.MaxBytes
	if maxItems == 0 {
		maxItems = 8
	}
	if maxBytes == 0 {
		maxBytes = 4096
	}
	items := make([]harness.MemoryItem, 0, min(maxItems, len(candidates)))
	used := 0
	for _, candidate := range candidates {
		if len(items) >= maxItems {
			receipt, err := excludedMemoryReceipt(candidate, "item_budget")
			if err != nil {
				return nil, nil, err
			}
			receipts = append(receipts, receipt)
			continue
		}
		if candidate.size > maxBytes || used+candidate.size > maxBytes {
			receipt, err := excludedMemoryReceipt(candidate, "byte_budget")
			if err != nil {
				return nil, nil, err
			}
			receipts = append(receipts, receipt)
			continue
		}
		used += candidate.size
		items = append(items, candidate.item.Clone())
		contentHash, err := harness.MemoryItemDigest(candidate.item)
		if err != nil {
			return nil, nil, err
		}
		receipts = append(receipts, harness.MemoryReceipt{
			ProviderKey: candidate.item.ProviderKey, MemoryID: candidate.item.ID, Revision: candidate.item.Revision,
			Decision: harness.MemoryDecisionSelected, Reasons: append([]string{"selected"}, candidate.reasons...), Score: candidate.score, ContentHash: contentHash,
		})
	}
	return items, receipts, nil
}

func scoreMemoryItem(request harness.MemoryRequest, item harness.MemoryItem, now int64) (float64, []string, bool) {
	base, reasons, eligible := gateMemoryItem(request, item, now)
	if !eligible {
		return base, reasons, false
	}
	lexical := memoryLexicalRelevance(item, request.Query)
	relevance := clampMemoryUnit(max(item.Relevance, lexical))
	if relevance == 0 && !item.GlobalRelevance {
		return base, append(reasons, "unrelated"), false
	}
	if item.Relevance > lexical && item.Relevance > 0 {
		if item.RelevanceSource == "semantic_ranker" {
			reasons = append(reasons, "semantic_relevance")
		} else {
			reasons = append(reasons, "provider_relevance")
		}
	} else if lexical > 0 {
		reasons = append(reasons, "lexical_relevance")
	}
	if item.GlobalRelevance {
		reasons = append(reasons, "general_preference")
		relevance = max(relevance, 0.2)
	}
	return base + relevance*100, reasons, true
}

func gateMemoryItem(request harness.MemoryRequest, item harness.MemoryItem, now int64) (float64, []string, bool) {
	if !item.Valid() {
		return 0, []string{"invalid_contract"}, false
	}
	if !request.Policy.AllowsProvider(item.ProviderKey) {
		return 0, []string{"provider_not_allowed"}, false
	}
	if item.Status != harness.MemoryStatusActive {
		return 0, []string{"status_" + item.Status}, false
	}
	if item.DoNotMention {
		return 0, []string{"mention_suppressed"}, false
	}
	if item.ValidFrom > 0 && now < item.ValidFrom {
		return 0, []string{"not_yet_valid"}, false
	}
	if item.ValidUntil > 0 && now >= item.ValidUntil {
		return 0, []string{"expired"}, false
	}
	if request.Policy.RequiredPartition != "" && item.PartitionKind != request.Policy.RequiredPartition {
		return 0, []string{"required_partition_mismatch"}, false
	}
	reasons := make([]string, 0, 4)
	partitionScore := -1.0
	for _, partition := range request.Partitions {
		if partition.Kind == item.PartitionKind && partition.Key == item.PartitionKey && partition.Priority > partitionScore {
			partitionScore = partition.Priority
		}
	}
	if partitionScore < 0 {
		return 0, []string{"partition_mismatch"}, false
	}
	reasons = append(reasons, "partition_match")
	if item.LastVerifiedAt > 0 {
		reasons = append(reasons, "verified")
	}
	return partitionScore + clampMemoryUnit(item.Importance)*20 + clampMemoryUnit(item.Confidence)*10, reasons, true
}

func memoryLexicalRelevance(item harness.MemoryItem, query string) float64 {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return 0
	}
	for _, topic := range item.AppliesTo {
		topic = strings.ToLower(strings.TrimSpace(topic))
		if topic != "" && (strings.Contains(query, topic) || strings.Contains(topic, query)) {
			return 1
		}
	}
	title := strings.ToLower(strings.TrimSpace(item.Title))
	if title != "" && (strings.Contains(query, title) || strings.Contains(title, query)) {
		return .9
	}
	haystack := strings.ToLower(strings.Join(append([]string{item.Title, item.Content, item.Kind, item.PartitionKind, item.Uncertainty}, item.AppliesTo...), "\n"))
	terms := strings.Fields(query)
	if len(terms) == 0 {
		return 0
	}
	matches := 0
	for _, term := range terms {
		if len([]rune(term)) > 1 && strings.Contains(haystack, term) {
			matches++
		}
	}
	return min(.8, float64(matches)/float64(len(terms)))
}

func excludedMemoryReceipt(candidate scoredMemoryItem, reason string) (harness.MemoryReceipt, error) {
	digest, err := harness.MemoryItemDigest(candidate.item)
	if err != nil {
		return harness.MemoryReceipt{}, err
	}
	return harness.MemoryReceipt{ProviderKey: candidate.item.ProviderKey, MemoryID: candidate.item.ID, Revision: candidate.item.Revision, Decision: harness.MemoryDecisionExcluded, Reasons: []string{reason}, Score: candidate.score, ContentHash: digest}, nil
}

func memoryTuple(providerKey, itemID, revision string) string {
	return providerKey + "\x00" + itemID + "\x00" + revision
}

func finiteMemoryUnit(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 1
}

func clampMemoryUnit(value float64) float64 {
	return max(0, min(1, value))
}

func cloneMemoryUsage(value map[string]any) (map[string]any, error) {
	if value == nil {
		return nil, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err = json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}
