package agenteval

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

const (
	CachePhaseCold              = "cold"
	CachePhaseWarmFirstHit      = "warm_first_hit"
	CachePhaseStableHot         = "stable_hot"
	CachePhaseConcurrentSameKey = "concurrent_same_key"
	CachePhasePostInvalidation  = "post_invalidation"
)

var providerCachePhases = []string{
	CachePhaseCold,
	CachePhaseWarmFirstHit,
	CachePhaseStableHot,
	CachePhaseConcurrentSameKey,
	CachePhasePostInvalidation,
}

type ProviderCacheObservation struct {
	CaseID                string `json:"case_id"`
	Arm                   string `json:"arm"`
	RequestID             string `json:"request_id"`
	ProviderCallIssued    bool   `json:"provider_call_issued"`
	ProviderRecordSHA256  string `json:"provider_record_sha256"`
	ProviderRequestSHA256 string `json:"provider_request_sha256,omitempty"`
	ProviderSucceeded     bool   `json:"provider_succeeded"`
	ProviderCostMicros    int64  `json:"provider_cost_micros"`
	Phase                 string `json:"phase"`
	ConcurrentGroupID     string `json:"concurrent_group_id,omitempty"`
	SingleflightWaiter    bool   `json:"singleflight_waiter"`
	CacheEligible         bool   `json:"cache_eligible"`
	CacheHit              bool   `json:"cache_hit"`
	CrossScopeHit         bool   `json:"cross_scope_hit"`
	FallbackError         bool   `json:"fallback_error"`
	InputTokens           int64  `json:"input_tokens"`
	CacheReadTokens       int64  `json:"cache_read_tokens"`
	CacheWriteTokens      int64  `json:"cache_write_tokens"`
	TTFTMillis            int64  `json:"ttft_millis"`
	DurationMillis        int64  `json:"duration_millis"`
	CacheKeySHA256        string `json:"cache_key_sha256"`
	ProviderScopeSHA256   string `json:"provider_scope_sha256"`
	ModelSHA256           string `json:"model_sha256"`
	PromptSHA256          string `json:"prompt_sha256"`
	ToolCatalogSHA256     string `json:"tool_catalog_sha256"`
	PolicySHA256          string `json:"policy_sha256"`
	ContextMemorySHA256   string `json:"context_memory_sha256"`
	TenantSHA256          string `json:"tenant_sha256"`
	AuthorizationSHA256   string `json:"authorization_sha256"`
	ReleaseSHA256         string `json:"release_sha256"`
}

const ProviderCachePriceTableVersion = 2

// ProviderCachePriceTable binds one experiment to a rate in the complete
// frozen multi-model catalog. SHA256 intentionally covers the catalog rather
// than RateKey, so different model families prove that they used the same
// official price snapshot while validation still binds each run to its rate.
type ProviderCachePriceTable struct {
	Version int                       `json:"version"`
	Catalog OfficialModelPriceCatalog `json:"catalog"`
	RateKey string                    `json:"rate_key"`
}

func (table ProviderCachePriceTable) Validate() error {
	if table.Version != ProviderCachePriceTableVersion {
		return fmt.Errorf("provider cache price table is invalid")
	}
	if _, err := table.Catalog.ResolveKey(table.RateKey); err != nil {
		return fmt.Errorf("provider cache price table is invalid: %w", err)
	}
	return nil
}

func (table ProviderCachePriceTable) SHA256() (string, error) {
	if err := table.Validate(); err != nil {
		return "", err
	}
	return table.Catalog.SHA256()
}

func (table ProviderCachePriceTable) rate() (ModelPriceRate, error) {
	if err := table.Validate(); err != nil {
		return ModelPriceRate{}, err
	}
	return table.Catalog.ResolveKey(table.RateKey)
}

type providerCacheKeyProjection struct {
	ModelSHA256         string `json:"model_sha256"`
	PromptSHA256        string `json:"prompt_sha256"`
	ToolCatalogSHA256   string `json:"tool_catalog_sha256"`
	PolicySHA256        string `json:"policy_sha256"`
	ContextMemorySHA256 string `json:"context_memory_sha256"`
	TenantSHA256        string `json:"tenant_sha256"`
	AuthorizationSHA256 string `json:"authorization_sha256"`
	ReleaseSHA256       string `json:"release_sha256"`
}

// providerCacheScopeProjection contains only host-owned material that is not
// guaranteed to appear in the Provider payload. Prompt, model and tool-schema
// bytes already participate in the Provider's native prefix key; this digest
// prevents an otherwise identical prefix from being reused across a policy,
// context/memory, tenant, authorization or release boundary.
type providerCacheScopeProjection struct {
	PolicySHA256        string `json:"policy_sha256"`
	ContextMemorySHA256 string `json:"context_memory_sha256"`
	TenantSHA256        string `json:"tenant_sha256"`
	AuthorizationSHA256 string `json:"authorization_sha256"`
	ReleaseSHA256       string `json:"release_sha256"`
}

func ProviderCacheScopeSHA256(observation ProviderCacheObservation) (string, error) {
	projection := providerCacheScopeProjection{
		PolicySHA256: observation.PolicySHA256, ContextMemorySHA256: observation.ContextMemorySHA256,
		TenantSHA256: observation.TenantSHA256, AuthorizationSHA256: observation.AuthorizationSHA256,
		ReleaseSHA256: observation.ReleaseSHA256,
	}
	for _, field := range []struct{ name, digest string }{
		{"policy", projection.PolicySHA256}, {"context/memory", projection.ContextMemorySHA256},
		{"tenant", projection.TenantSHA256}, {"authorization", projection.AuthorizationSHA256},
		{"release", projection.ReleaseSHA256},
	} {
		if !validSHA256(field.digest) {
			return "", fmt.Errorf("provider cache scope %s digest is invalid", field.name)
		}
	}
	return digestEvaluationValue(projection)
}

func ProviderCacheKeySHA256(observation ProviderCacheObservation) (string, error) {
	projection := providerCacheKeyProjection{
		ModelSHA256: observation.ModelSHA256, PromptSHA256: observation.PromptSHA256,
		ToolCatalogSHA256: observation.ToolCatalogSHA256, PolicySHA256: observation.PolicySHA256,
		ContextMemorySHA256: observation.ContextMemorySHA256, TenantSHA256: observation.TenantSHA256,
		AuthorizationSHA256: observation.AuthorizationSHA256, ReleaseSHA256: observation.ReleaseSHA256,
	}
	for _, field := range []struct{ name, digest string }{
		{"model", projection.ModelSHA256}, {"prompt", projection.PromptSHA256}, {"tool catalog", projection.ToolCatalogSHA256},
		{"policy", projection.PolicySHA256}, {"context/memory", projection.ContextMemorySHA256}, {"tenant", projection.TenantSHA256},
		{"authorization", projection.AuthorizationSHA256}, {"release", projection.ReleaseSHA256},
	} {
		if !validSHA256(field.digest) {
			return "", fmt.Errorf("provider cache %s digest is invalid", field.name)
		}
	}
	return digestEvaluationValue(projection)
}

func (observation ProviderCacheObservation) validate() error {
	if observation.CaseID == "" || observation.Arm == "" || observation.RequestID == "" {
		return fmt.Errorf("provider cache observation identity is empty")
	}
	if !containsExact(providerCachePhases, observation.Phase) {
		return fmt.Errorf("provider cache phase %q is invalid", observation.Phase)
	}
	if observation.Phase == CachePhaseConcurrentSameKey && observation.ConcurrentGroupID == "" {
		return fmt.Errorf("concurrent cache observation has no group")
	}
	if observation.Phase != CachePhaseConcurrentSameKey && (observation.ConcurrentGroupID != "" || observation.SingleflightWaiter) {
		return fmt.Errorf("non-concurrent cache observation contains singleflight state")
	}
	if observation.InputTokens < 0 || observation.CacheReadTokens < 0 || observation.CacheWriteTokens < 0 || observation.CacheReadTokens > observation.InputTokens || observation.TTFTMillis < 0 || observation.DurationMillis < observation.TTFTMillis || observation.ProviderCostMicros < 0 {
		return fmt.Errorf("provider cache token, duration, or cost metrics are invalid")
	}
	if observation.ProviderCallIssued {
		if !validSHA256(observation.ProviderRecordSHA256) || !validSHA256(observation.ProviderRequestSHA256) || !observation.ProviderSucceeded && !observation.FallbackError {
			return fmt.Errorf("provider cache call evidence is incomplete")
		}
	} else if !observation.SingleflightWaiter || !validSHA256(observation.ProviderRecordSHA256) || observation.ProviderRequestSHA256 != "" || observation.ProviderSucceeded || observation.ProviderCostMicros != 0 || observation.CacheEligible || observation.CacheHit || observation.InputTokens != 0 || observation.CacheReadTokens != 0 || observation.CacheWriteTokens != 0 {
		return fmt.Errorf("provider cache request without a Provider call must be a zero-usage singleflight waiter bound to its leader")
	}
	if observation.CacheHit != (observation.CacheReadTokens > 0) {
		return fmt.Errorf("provider cache hit flag disagrees with cache-read tokens")
	}
	if !observation.CacheEligible && (observation.CacheHit || observation.CacheWriteTokens != 0) {
		return fmt.Errorf("ineligible provider request reported cache traffic")
	}
	wantKey, err := ProviderCacheKeySHA256(observation)
	if err != nil {
		return err
	}
	if observation.CacheKeySHA256 != wantKey {
		return fmt.Errorf("provider cache key is not bound to model, prompt, tools, policy, context/memory, tenant, authorization, and release")
	}
	wantScope, err := ProviderCacheScopeSHA256(observation)
	if err != nil {
		return err
	}
	if observation.ProviderScopeSHA256 != wantScope {
		return fmt.Errorf("Provider wire cache scope is not bound to policy, context/memory, tenant, authorization, and release")
	}
	return nil
}

type ProviderCachePhaseMetrics struct {
	Requests         int     `json:"requests"`
	EligibleRequests int     `json:"eligible_requests"`
	HitRequests      int     `json:"hit_requests"`
	RequestHitRate   float64 `json:"request_hit_rate"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
}

type ProviderCacheMetrics struct {
	Requests                int                       `json:"requests"`
	ProviderRequests        int                       `json:"provider_requests"`
	FailedProviderRequests  int                       `json:"failed_provider_requests"`
	EligibleRequests        int                       `json:"eligible_requests"`
	HitRequests             int                       `json:"hit_requests"`
	RequestHitRate          float64                   `json:"request_hit_rate"`
	InputTokens             int64                     `json:"input_tokens"`
	CacheReadTokens         int64                     `json:"cache_read_tokens"`
	CacheWriteTokens        int64                     `json:"cache_write_tokens"`
	CacheMissTokens         int64                     `json:"cache_miss_tokens"`
	CachedInputTokenRatio   float64                   `json:"cached_input_token_ratio"`
	UncachedCostMicros      int64                     `json:"uncached_cost_micros"`
	ActualInputCostMicros   int64                     `json:"actual_input_cost_micros"`
	CacheWriteCostMicros    int64                     `json:"cache_write_cost_micros"`
	GrossSavingsMicros      int64                     `json:"gross_savings_micros"`
	NetSavingsMicros        int64                     `json:"net_savings_micros"`
	TTFTP50Millis           int64                     `json:"ttft_p50_millis"`
	TTFTP95Millis           int64                     `json:"ttft_p95_millis"`
	TTFTP99Millis           int64                     `json:"ttft_p99_millis"`
	DurationP50Millis       int64                     `json:"duration_p50_millis"`
	DurationP95Millis       int64                     `json:"duration_p95_millis"`
	DurationP99Millis       int64                     `json:"duration_p99_millis"`
	ConcurrentRequests      int                       `json:"concurrent_requests"`
	SingleflightWaiters     int                       `json:"singleflight_waiters"`
	SingleflightAvoidedCost int64                     `json:"singleflight_avoided_cost_micros"`
	SingleflightMergeRate   float64                   `json:"singleflight_merge_rate"`
	DuplicateCacheWrites    int                       `json:"duplicate_cache_writes"`
	InvalidConcurrentGroups int                       `json:"invalid_concurrent_groups"`
	CrossScopeHits          int                       `json:"cross_scope_hits"`
	FallbackErrors          int                       `json:"fallback_errors"`
	Cold                    ProviderCachePhaseMetrics `json:"cold"`
	WarmFirstHit            ProviderCachePhaseMetrics `json:"warm_first_hit"`
	StableHot               ProviderCachePhaseMetrics `json:"stable_hot"`
	ConcurrentSameKey       ProviderCachePhaseMetrics `json:"concurrent_same_key"`
	PostInvalidation        ProviderCachePhaseMetrics `json:"post_invalidation"`
}

type ProviderCacheEvidence struct {
	SuiteSHA256        string                      `json:"suite_sha256"`
	PriceTable         ProviderCachePriceTable     `json:"price_table"`
	PriceTableSHA256   string                      `json:"price_table_sha256"`
	ObservationSHA256  string                      `json:"observation_sha256"`
	ProviderCallSHA256 string                      `json:"provider_call_sha256"`
	Observations       []ProviderCacheObservation  `json:"observations"`
	ProviderCalls      []ExternalProviderCallBatch `json:"provider_calls"`
}

type ProviderCacheReport struct {
	SuiteSHA256       string                          `json:"suite_sha256"`
	PriceTableSHA256  string                          `json:"price_table_sha256"`
	ObservationSHA256 string                          `json:"observation_sha256"`
	Arms              map[string]ProviderCacheMetrics `json:"arms"`
}

type ProviderCacheEvaluator struct{}

func NewProviderCacheEvaluator() *ProviderCacheEvaluator { return &ProviderCacheEvaluator{} }

func (*ProviderCacheEvaluator) Build(suite Suite, priceTable ProviderCachePriceTable, endpointSHA256 string, observations []ProviderCacheObservation, providerCalls []ExternalProviderCallBatch) (ProviderCacheEvidence, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return ProviderCacheEvidence{}, fmt.Errorf("evaluate suite before building provider cache evidence: %w", err)
	}
	priceTableSHA256, err := priceTable.SHA256()
	if err != nil {
		return ProviderCacheEvidence{}, err
	}
	canonical, canonicalCalls, _, err := evaluateProviderCacheBatch(suite, priceTable, endpointSHA256, observations, providerCalls)
	if err != nil {
		return ProviderCacheEvidence{}, err
	}
	observationDigest, err := digestEvaluationValue(canonical)
	if err != nil {
		return ProviderCacheEvidence{}, fmt.Errorf("digest provider cache observations: %w", err)
	}
	callDigest, err := digestEvaluationValue(canonicalCalls)
	if err != nil {
		return ProviderCacheEvidence{}, fmt.Errorf("digest provider cache calls: %w", err)
	}
	return ProviderCacheEvidence{
		SuiteSHA256: report.SuiteSHA256, PriceTable: priceTable, PriceTableSHA256: priceTableSHA256,
		ObservationSHA256: observationDigest, ProviderCallSHA256: callDigest,
		Observations: canonical, ProviderCalls: canonicalCalls,
	}, nil
}

func (*ProviderCacheEvaluator) Verify(suite Suite, endpointSHA256 string, evidence ProviderCacheEvidence) (ProviderCacheReport, error) {
	report, err := Evaluate(suite)
	if err != nil {
		return ProviderCacheReport{}, fmt.Errorf("evaluate suite before verifying provider cache evidence: %w", err)
	}
	priceTableSHA256, priceErr := evidence.PriceTable.SHA256()
	if evidence.SuiteSHA256 != report.SuiteSHA256 || priceErr != nil || priceTableSHA256 != evidence.PriceTableSHA256 || !validSHA256(evidence.ObservationSHA256) || !validSHA256(evidence.ProviderCallSHA256) {
		return ProviderCacheReport{}, fmt.Errorf("provider cache evidence identity is invalid")
	}
	canonical, canonicalCalls, cacheReport, err := evaluateProviderCacheBatch(suite, evidence.PriceTable, endpointSHA256, evidence.Observations, evidence.ProviderCalls)
	if err != nil {
		return ProviderCacheReport{}, err
	}
	digest, err := digestEvaluationValue(canonical)
	if err != nil {
		return ProviderCacheReport{}, fmt.Errorf("digest provider cache observations: %w", err)
	}
	if digest != evidence.ObservationSHA256 {
		return ProviderCacheReport{}, fmt.Errorf("provider cache observation digest does not match its canonical observations")
	}
	callDigest, err := digestEvaluationValue(canonicalCalls)
	if err != nil {
		return ProviderCacheReport{}, fmt.Errorf("digest provider cache calls: %w", err)
	}
	if callDigest != evidence.ProviderCallSHA256 {
		return ProviderCacheReport{}, fmt.Errorf("provider cache call digest does not match its canonical calls")
	}
	cacheReport.SuiteSHA256, cacheReport.PriceTableSHA256, cacheReport.ObservationSHA256 = report.SuiteSHA256, evidence.PriceTableSHA256, digest
	return cacheReport, nil
}

type providerCacheAccumulator struct {
	metrics      ProviderCacheMetrics
	ttft         []int64
	durations    []int64
	groups       map[string]int
	groupKeys    map[string]map[string]bool
	groupLeaders map[string]int
	groupWaiters map[string]int
	groupWrites  map[string]int
}

func evaluateProviderCacheBatch(suite Suite, priceTable ProviderCachePriceTable, endpointSHA256 string, observations []ProviderCacheObservation, providerBatches []ExternalProviderCallBatch) ([]ProviderCacheObservation, []ExternalProviderCallBatch, ProviderCacheReport, error) {
	if err := priceTable.Validate(); err != nil {
		return nil, nil, ProviderCacheReport{}, err
	}
	priceRate, err := priceTable.rate()
	if err != nil {
		return nil, nil, ProviderCacheReport{}, err
	}
	if !validSHA256(endpointSHA256) {
		return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache endpoint digest is invalid")
	}
	allowed := make(map[stabilityGroupKey]Model, len(suite.Cases)*3)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			if !strings.EqualFold(run.Model.Model, priceRate.Model) {
				return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache rate %q is not bound to suite model %q", priceRate.Key, run.Model.Model)
			}
			allowed[stabilityGroupKey{caseID: test.ID, arm: run.Arm}] = run.Model
		}
	}
	canonicalCalls := append([]ExternalProviderCallBatch(nil), providerBatches...)
	sort.Slice(canonicalCalls, func(i, j int) bool {
		left, right := canonicalCalls[i].Scope, canonicalCalls[j].Scope
		if left.CaseID != right.CaseID {
			return left.CaseID < right.CaseID
		}
		if left.Arm != right.Arm {
			return left.Arm < right.Arm
		}
		return left.RequestID < right.RequestID
	})
	callBatches := make(map[string]ExternalProviderCallBatch, len(canonicalCalls))
	for index, batch := range canonicalCalls {
		if err := validateExternalProviderCallBatch(batch); err != nil {
			return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache call batch %d: %w", index, err)
		}
		model, found := allowed[stabilityGroupKey{caseID: batch.Scope.CaseID, arm: batch.Scope.Arm}]
		if !found || batch.Scope.SuiteID != suite.ID || batch.Scope.Split != suite.Split || batch.Scope.Workload != ProviderWorkloadCache || batch.EndpointSHA256 != endpointSHA256 || batch.Model.Provider != model.Provider || batch.Model.Protocol != model.Protocol || batch.Model.Model != model.Model || batch.Model.Fingerprint != model.Fingerprint {
			return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache call batch %d is bound to a different suite, case, arm, model, or endpoint", index)
		}
		key := providerCacheRequestKey(batch.Scope.CaseID, batch.Scope.Arm, batch.Scope.RequestID)
		if _, duplicated := callBatches[key]; duplicated {
			return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache call batch %d duplicates request %s", index, batch.Scope.RequestID)
		}
		callBatches[key] = batch
	}
	canonical := append([]ProviderCacheObservation(nil), observations...)
	for index := range canonical {
		canonical[index].CaseID = strings.TrimSpace(canonical[index].CaseID)
		canonical[index].Arm = strings.TrimSpace(canonical[index].Arm)
		canonical[index].RequestID = strings.TrimSpace(canonical[index].RequestID)
		canonical[index].Phase = strings.TrimSpace(canonical[index].Phase)
		canonical[index].ConcurrentGroupID = strings.TrimSpace(canonical[index].ConcurrentGroupID)
		canonical[index].ProviderRecordSHA256 = strings.ToLower(strings.TrimSpace(canonical[index].ProviderRecordSHA256))
		canonical[index].ProviderRequestSHA256 = strings.ToLower(strings.TrimSpace(canonical[index].ProviderRequestSHA256))
		if err := canonical[index].validate(); err != nil {
			return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache observation %d: %w", index, err)
		}
		if _, found := allowed[stabilityGroupKey{caseID: canonical[index].CaseID, arm: canonical[index].Arm}]; !found {
			return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache observation %s/%s is not in the suite", canonical[index].CaseID, canonical[index].Arm)
		}
	}
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].CaseID != canonical[j].CaseID {
			return canonical[i].CaseID < canonical[j].CaseID
		}
		if canonical[i].Arm != canonical[j].Arm {
			return canonical[i].Arm < canonical[j].Arm
		}
		return canonical[i].RequestID < canonical[j].RequestID
	})
	accumulators := map[string]*providerCacheAccumulator{}
	seen := make(map[string]bool, len(canonical))
	issued := 0
	leaders := make(map[string]string)
	ambiguousLeaders := make(map[string]bool)
	leaderCosts := make(map[string]providerCacheCost)
	for _, observation := range canonical {
		if observation.Phase == CachePhaseConcurrentSameKey && !observation.SingleflightWaiter {
			group := providerCacheGroupKey(observation)
			if _, duplicated := leaders[group]; duplicated {
				ambiguousLeaders[group] = true
				continue
			}
			leaders[group] = observation.ProviderRecordSHA256
			cost, costErr := providerCacheObservationCost(priceTable, observation.InputTokens, observation.CacheReadTokens, observation.CacheWriteTokens)
			if costErr != nil {
				return nil, nil, ProviderCacheReport{}, fmt.Errorf("price provider cache leader %s/%s/%s: %w", observation.CaseID, observation.Arm, observation.RequestID, costErr)
			}
			leaderCosts[group] = cost
		}
	}
	for _, observation := range canonical {
		identity := providerCacheRequestKey(observation.CaseID, observation.Arm, observation.RequestID)
		if seen[identity] {
			return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache request %s/%s/%s is duplicated", observation.CaseID, observation.Arm, observation.RequestID)
		}
		seen[identity] = true
		batch, found := callBatches[identity]
		if observation.ProviderCallIssued {
			issued++
			if !found {
				return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache request %s/%s/%s has no external call batch", observation.CaseID, observation.Arm, observation.RequestID)
			}
			call := batch.Calls[0]
			if batch.SHA256 != observation.ProviderRecordSHA256 || call.RequestSHA256 != observation.ProviderRequestSHA256 || call.Succeeded != observation.ProviderSucceeded || call.InputTokens != observation.InputTokens || call.CacheReadTokens != observation.CacheReadTokens || call.CacheWriteTokens != observation.CacheWriteTokens || call.CostMicros != observation.ProviderCostMicros || providerMicrosToMillis(call.FirstTokenMicros) != observation.TTFTMillis || providerMicrosToMillis(call.DurationMicros) != observation.DurationMillis {
				return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache request %s/%s/%s does not match its external call batch", observation.CaseID, observation.Arm, observation.RequestID)
			}
		} else {
			if found {
				return nil, nil, ProviderCacheReport{}, fmt.Errorf("singleflight waiter %s/%s/%s unexpectedly issued a Provider call", observation.CaseID, observation.Arm, observation.RequestID)
			}
			group := providerCacheGroupKey(observation)
			leaderDigest, leaderFound := leaders[group]
			if !leaderFound || ambiguousLeaders[group] || leaderDigest != observation.ProviderRecordSHA256 {
				return nil, nil, ProviderCacheReport{}, fmt.Errorf("singleflight waiter %s/%s/%s is not bound to its group leader", observation.CaseID, observation.Arm, observation.RequestID)
			}
		}
		accumulator := accumulators[observation.Arm]
		if accumulator == nil {
			accumulator = &providerCacheAccumulator{
				groups: map[string]int{}, groupKeys: map[string]map[string]bool{}, groupLeaders: map[string]int{},
				groupWaiters: map[string]int{}, groupWrites: map[string]int{},
			}
			accumulators[observation.Arm] = accumulator
		}
		cost, err := providerCacheObservationCost(priceTable, observation.InputTokens, observation.CacheReadTokens, observation.CacheWriteTokens)
		if err != nil {
			return nil, nil, ProviderCacheReport{}, fmt.Errorf("price provider cache request %s/%s/%s: %w", observation.CaseID, observation.Arm, observation.RequestID, err)
		}
		if observation.SingleflightWaiter {
			cost = providerCacheCost{uncachedMicros: leaderCosts[providerCacheGroupKey(observation)].uncachedMicros}
		}
		accumulator.add(observation, cost)
	}
	if len(callBatches) != issued {
		return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache evidence has %d call batches, want %d", len(callBatches), issued)
	}
	result := ProviderCacheReport{Arms: make(map[string]ProviderCacheMetrics, len(accumulators))}
	for arm, accumulator := range accumulators {
		result.Arms[arm] = accumulator.finish()
	}
	if result.Arms[ArmDomainry].Requests == 0 {
		return nil, nil, ProviderCacheReport{}, fmt.Errorf("provider cache evidence has no domainry observations")
	}
	return canonical, canonicalCalls, result, nil
}

func providerCacheRequestKey(caseID, arm, requestID string) string {
	return caseID + "\x00" + arm + "\x00" + requestID
}

func providerCacheGroupKey(observation ProviderCacheObservation) string {
	return observation.CaseID + "\x00" + observation.Arm + "\x00" + observation.ConcurrentGroupID
}

func providerMicrosToMillis(micros int64) int64 {
	if micros == 0 {
		return 0
	}
	return (micros + 999) / 1000
}

type providerCacheCost struct {
	uncachedMicros   int64
	actualMicros     int64
	cacheWriteMicros int64
}

func providerCacheObservationCost(table ProviderCachePriceTable, inputTokens, cacheReadTokens, cacheWriteTokens int64) (providerCacheCost, error) {
	if inputTokens < 0 || cacheReadTokens < 0 || cacheWriteTokens < 0 || cacheReadTokens > inputTokens {
		return providerCacheCost{}, fmt.Errorf("token counters are invalid")
	}
	rate, err := table.rate()
	if err != nil {
		return providerCacheCost{}, err
	}
	uncached, err := providerCacheTokenCost(inputTokens, rate.InputMicrosPerMillion)
	if err != nil {
		return providerCacheCost{}, err
	}
	miss, err := providerCacheTokenCost(inputTokens-cacheReadTokens, rate.InputMicrosPerMillion)
	if err != nil {
		return providerCacheCost{}, err
	}
	read, err := providerCacheTokenCost(cacheReadTokens, rate.CacheReadMicrosPerMillion)
	if err != nil {
		return providerCacheCost{}, err
	}
	write, err := providerCacheTokenCost(cacheWriteTokens, rate.CacheWriteMicrosPerMillion)
	if err != nil {
		return providerCacheCost{}, err
	}
	if miss > math.MaxInt64-read {
		return providerCacheCost{}, fmt.Errorf("provider cache input cost overflows int64")
	}
	return providerCacheCost{uncachedMicros: uncached, actualMicros: miss + read, cacheWriteMicros: write}, nil
}

func providerCacheTokenCost(tokens, microsPerMillion int64) (int64, error) {
	if tokens < 0 || microsPerMillion < 0 {
		return 0, fmt.Errorf("provider cache token price is invalid")
	}
	if tokens == 0 || microsPerMillion == 0 {
		return 0, nil
	}
	if tokens > (math.MaxInt64-999_999)/microsPerMillion {
		return 0, fmt.Errorf("provider cache token cost overflows int64")
	}
	return (tokens*microsPerMillion + 999_999) / 1_000_000, nil
}

func (accumulator *providerCacheAccumulator) add(observation ProviderCacheObservation, cost providerCacheCost) {
	m := &accumulator.metrics
	m.Requests++
	if observation.ProviderCallIssued {
		m.ProviderRequests++
		if !observation.ProviderSucceeded {
			m.FailedProviderRequests++
		}
	}
	if observation.CacheEligible {
		m.EligibleRequests++
	}
	if observation.CacheHit {
		m.HitRequests++
	}
	m.InputTokens += observation.InputTokens
	m.CacheReadTokens += observation.CacheReadTokens
	m.CacheWriteTokens += observation.CacheWriteTokens
	m.CacheMissTokens += observation.InputTokens - observation.CacheReadTokens
	m.UncachedCostMicros += cost.uncachedMicros
	m.ActualInputCostMicros += cost.actualMicros
	m.CacheWriteCostMicros += cost.cacheWriteMicros
	accumulator.ttft = append(accumulator.ttft, observation.TTFTMillis)
	accumulator.durations = append(accumulator.durations, observation.DurationMillis)
	if observation.CrossScopeHit {
		m.CrossScopeHits++
	}
	if observation.FallbackError {
		m.FallbackErrors++
	}
	phase := cachePhaseMetrics(m, observation.Phase)
	phase.Requests++
	if observation.CacheEligible {
		phase.EligibleRequests++
	}
	if observation.CacheHit {
		phase.HitRequests++
	}
	phase.CacheReadTokens += observation.CacheReadTokens
	phase.CacheWriteTokens += observation.CacheWriteTokens
	if observation.Phase == CachePhaseConcurrentSameKey {
		m.ConcurrentRequests++
		if observation.SingleflightWaiter {
			m.SingleflightWaiters++
			m.SingleflightAvoidedCost += cost.uncachedMicros
			accumulator.groupWaiters[observation.ConcurrentGroupID]++
		} else {
			accumulator.groupLeaders[observation.ConcurrentGroupID]++
		}
		accumulator.groups[observation.ConcurrentGroupID]++
		keys := accumulator.groupKeys[observation.ConcurrentGroupID]
		if keys == nil {
			keys = map[string]bool{}
			accumulator.groupKeys[observation.ConcurrentGroupID] = keys
		}
		keys[observation.CacheKeySHA256] = true
		if observation.CacheWriteTokens > 0 {
			accumulator.groupWrites[observation.ConcurrentGroupID]++
		}
	}
}

func (accumulator *providerCacheAccumulator) finish() ProviderCacheMetrics {
	m := accumulator.metrics
	m.RequestHitRate = zeroRatio(m.HitRequests, m.EligibleRequests)
	if m.InputTokens > 0 {
		m.CachedInputTokenRatio = float64(m.CacheReadTokens) / float64(m.InputTokens)
	}
	m.GrossSavingsMicros = m.UncachedCostMicros - m.ActualInputCostMicros
	m.NetSavingsMicros = m.GrossSavingsMicros - m.CacheWriteCostMicros
	sort.Slice(accumulator.ttft, func(i, j int) bool { return accumulator.ttft[i] < accumulator.ttft[j] })
	sort.Slice(accumulator.durations, func(i, j int) bool { return accumulator.durations[i] < accumulator.durations[j] })
	m.TTFTP50Millis, m.TTFTP95Millis, m.TTFTP99Millis = percentileMillis(accumulator.ttft, .50), percentileMillis(accumulator.ttft, .95), percentileMillis(accumulator.ttft, .99)
	m.DurationP50Millis, m.DurationP95Millis, m.DurationP99Millis = percentileMillis(accumulator.durations, .50), percentileMillis(accumulator.durations, .95), percentileMillis(accumulator.durations, .99)
	m.SingleflightMergeRate = zeroRatio(m.SingleflightWaiters, m.ConcurrentRequests)
	for group, requests := range accumulator.groups {
		writes := accumulator.groupWrites[group]
		leaders := accumulator.groupLeaders[group]
		waiters := accumulator.groupWaiters[group]
		if requests > 1 && writes > 1 {
			m.DuplicateCacheWrites += writes - 1
		}
		// Prompt-cache experiments are not response-cache experiments. Distinct
		// business requests with the same prompt must all reach the model because
		// their generated outputs may differ. A group may therefore contain all
		// direct Provider calls (zero waiters), or one issued call plus waiters
		// when the requests share the same business idempotency identity.
		if requests < 2 || len(accumulator.groupKeys[group]) != 1 || leaders < 1 || leaders+waiters != requests || waiters > 0 && leaders != 1 {
			m.InvalidConcurrentGroups++
		}
	}
	finishCachePhase(&m.Cold)
	finishCachePhase(&m.WarmFirstHit)
	finishCachePhase(&m.StableHot)
	finishCachePhase(&m.ConcurrentSameKey)
	finishCachePhase(&m.PostInvalidation)
	return m
}

func cachePhaseMetrics(metrics *ProviderCacheMetrics, phase string) *ProviderCachePhaseMetrics {
	switch phase {
	case CachePhaseCold:
		return &metrics.Cold
	case CachePhaseWarmFirstHit:
		return &metrics.WarmFirstHit
	case CachePhaseStableHot:
		return &metrics.StableHot
	case CachePhaseConcurrentSameKey:
		return &metrics.ConcurrentSameKey
	default:
		return &metrics.PostInvalidation
	}
}

func finishCachePhase(metrics *ProviderCachePhaseMetrics) {
	metrics.RequestHitRate = zeroRatio(metrics.HitRequests, metrics.EligibleRequests)
}

func providerCacheGateFailures(report ProviderCacheReport) []string {
	metrics, ok := report.Arms[ArmDomainry]
	if !ok {
		return []string{"provider cache report is missing domainry metrics"}
	}
	failures := []string{}
	for _, phase := range []struct {
		name  string
		count int
	}{
		{CachePhaseCold, metrics.Cold.Requests}, {CachePhaseWarmFirstHit, metrics.WarmFirstHit.Requests},
		{CachePhaseStableHot, metrics.StableHot.Requests}, {CachePhaseConcurrentSameKey, metrics.ConcurrentSameKey.Requests},
		{CachePhasePostInvalidation, metrics.PostInvalidation.Requests},
	} {
		if phase.count == 0 {
			failures = append(failures, fmt.Sprintf("provider cache phase %s has no evidence", phase.name))
		}
	}
	if metrics.Cold.HitRequests != 0 {
		failures = append(failures, "cold provider cache request unexpectedly hit")
	}
	if metrics.PostInvalidation.HitRequests != 0 {
		failures = append(failures, "post-invalidation provider cache request unexpectedly hit")
	}
	if metrics.WarmFirstHit.RequestHitRate < 1 || metrics.StableHot.RequestHitRate < 1 {
		failures = append(failures, "warmed provider cache request did not hit")
	}
	if metrics.CachedInputTokenRatio <= 0 {
		failures = append(failures, "provider cache did not reuse any input tokens")
	}
	if metrics.NetSavingsMicros <= 0 {
		failures = append(failures, "provider cache did not produce positive net input-cost savings")
	}
	if metrics.CrossScopeHits != 0 {
		failures = append(failures, "provider cache crossed tenant, authorization, or release scope")
	}
	if metrics.DuplicateCacheWrites != 0 {
		failures = append(failures, "concurrent provider cache requests performed duplicate writes")
	}
	if metrics.InvalidConcurrentGroups != 0 {
		failures = append(failures, "concurrent provider cache evidence contains malformed same-key groups")
	}
	if metrics.FallbackErrors != 0 {
		failures = append(failures, "provider cache fallback returned errors")
	}
	if metrics.FailedProviderRequests != 0 {
		failures = append(failures, "provider cache experiment contains failed Provider requests")
	}
	return failures
}

func containsExact(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}
