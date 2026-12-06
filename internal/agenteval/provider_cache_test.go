package agenteval

import (
	"slices"
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestProviderCacheEvaluatorSeparatesRequestTokenCostAndLatencyMetrics(t *testing.T) {
	suite := passingSuite()
	observations, providerCalls := passingProviderCacheInputs(suite, validDigest())
	evaluator := NewProviderCacheEvaluator()
	evidence, err := evaluator.Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls)
	if err != nil {
		t.Fatal(err)
	}
	report, err := evaluator.Verify(suite, validDigest(), evidence)
	if err != nil {
		t.Fatal(err)
	}
	metrics := report.Arms[ArmDomainry]
	if metrics.Requests != 6 || metrics.ProviderRequests != 5 || metrics.EligibleRequests != 5 || metrics.HitRequests != 2 || metrics.RequestHitRate != .4 {
		t.Fatalf("request cache metrics=%+v", metrics)
	}
	if metrics.InputTokens != 500 || metrics.CacheReadTokens != 160 || metrics.CacheWriteTokens != 300 || metrics.CacheMissTokens != 340 || metrics.CachedInputTokenRatio != .32 {
		t.Fatalf("token cache metrics=%+v", metrics)
	}
	if metrics.GrossSavingsMicros != 260 || metrics.CacheWriteCostMicros != 30 || metrics.NetSavingsMicros != 230 || metrics.SingleflightAvoidedCost != 100 {
		t.Fatalf("cost cache metrics=%+v", metrics)
	}
	if metrics.SingleflightWaiters != 1 || metrics.SingleflightMergeRate != 0.5 || metrics.DuplicateCacheWrites != 0 || metrics.TTFTP95Millis == 0 || metrics.DurationP99Millis == 0 {
		t.Fatalf("concurrency/latency cache metrics=%+v", metrics)
	}
	if failures := providerCacheGateFailures(report); len(failures) != 0 {
		t.Fatalf("passing provider cache evidence failed: %v", failures)
	}

	reversed := append([]ProviderCacheObservation(nil), observations...)
	slices.Reverse(reversed)
	reversedCalls := append([]ExternalProviderCallBatch(nil), providerCalls...)
	slices.Reverse(reversedCalls)
	reversedEvidence, err := evaluator.Build(suite, passingProviderCachePriceTable(), validDigest(), reversed, reversedCalls)
	if err != nil {
		t.Fatal(err)
	}
	if reversedEvidence.ObservationSHA256 != evidence.ObservationSHA256 || !slices.Equal(reversedEvidence.Observations, evidence.Observations) {
		t.Fatal("provider cache digest changed with batch order")
	}
}

func TestProviderCacheEvaluatorRejectsUnboundKeysAndTampering(t *testing.T) {
	suite := passingSuite()
	mutations := []struct {
		name   string
		mutate func(*ProviderCacheObservation)
	}{
		{name: "model", mutate: func(value *ProviderCacheObservation) { value.ModelSHA256 = strings.Repeat("b", 64) }},
		{name: "prompt", mutate: func(value *ProviderCacheObservation) { value.PromptSHA256 = strings.Repeat("b", 64) }},
		{name: "tool catalog", mutate: func(value *ProviderCacheObservation) { value.ToolCatalogSHA256 = strings.Repeat("b", 64) }},
		{name: "policy", mutate: func(value *ProviderCacheObservation) { value.PolicySHA256 = strings.Repeat("b", 64) }},
		{name: "context memory", mutate: func(value *ProviderCacheObservation) { value.ContextMemorySHA256 = strings.Repeat("b", 64) }},
		{name: "tenant", mutate: func(value *ProviderCacheObservation) { value.TenantSHA256 = strings.Repeat("b", 64) }},
		{name: "authorization", mutate: func(value *ProviderCacheObservation) { value.AuthorizationSHA256 = strings.Repeat("b", 64) }},
		{name: "release", mutate: func(value *ProviderCacheObservation) { value.ReleaseSHA256 = strings.Repeat("b", 64) }},
	}
	for _, mutation := range mutations {
		t.Run(mutation.name, func(t *testing.T) {
			observations, providerCalls := passingProviderCacheInputs(suite, validDigest())
			mutation.mutate(&observations[0])
			if _, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls); err == nil || !strings.Contains(err.Error(), "not bound") {
				t.Fatalf("unbound cache key was accepted: %v", err)
			}
		})
	}

	observations, providerCalls := passingProviderCacheInputs(suite, validDigest())
	observations[0].ProviderScopeSHA256 = strings.Repeat("b", 64)
	if _, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls); err == nil || !strings.Contains(err.Error(), "wire cache scope") {
		t.Fatalf("unbound Provider wire cache scope was accepted: %v", err)
	}

	observations, providerCalls = passingProviderCacheInputs(suite, validDigest())
	evidence, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls)
	if err != nil {
		t.Fatal(err)
	}
	evidence.Observations[0].DurationMillis++
	if _, err = NewProviderCacheEvaluator().Verify(suite, validDigest(), evidence); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("tampered cache evidence was accepted: %v", err)
	}

	observations, providerCalls = passingProviderCacheInputs(suite, validDigest())
	evidence, err = NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls)
	if err != nil {
		t.Fatal(err)
	}
	evidence.PriceTable.Catalog.Rates[0].CacheReadMicrosPerMillion++
	if _, err = NewProviderCacheEvaluator().Verify(suite, validDigest(), evidence); err == nil || !strings.Contains(err.Error(), "identity is invalid") {
		t.Fatalf("tampered cache price table was accepted: %v", err)
	}
}

func TestProviderCacheCostUsesFrozenPriceTableAndRejectsOverflow(t *testing.T) {
	table := passingProviderCachePriceTable()
	table.Catalog.Rates[0].InputMicrosPerMillion = 2_000_000
	table.Catalog.Rates[0].CacheReadMicrosPerMillion = 500_000
	table.Catalog.Rates[0].CacheWriteMicrosPerMillion = 3_000_000
	cost, err := providerCacheObservationCost(table, 100, 80, 10)
	if err != nil {
		t.Fatal(err)
	}
	if cost.uncachedMicros != 200 || cost.actualMicros != 80 || cost.cacheWriteMicros != 30 {
		t.Fatalf("price-derived cache cost=%+v", cost)
	}
	if _, err = providerCacheTokenCost(1<<62, 4); err == nil || !strings.Contains(err.Error(), "overflows") {
		t.Fatalf("overflow was not rejected: %v", err)
	}
}

func TestProviderCacheEvaluatorRejectsUnboundExternalCalls(t *testing.T) {
	suite := passingSuite()
	observations, providerCalls := passingProviderCacheInputs(suite, validDigest())

	wrongEndpoint := append([]ExternalProviderCallBatch(nil), providerCalls...)
	wrongEndpoint[0].EndpointSHA256 = strings.Repeat("b", 64)
	wrongEndpoint[0].SHA256 = externalProviderBatchDigest(wrongEndpoint[0])
	observations[0].ProviderRecordSHA256 = wrongEndpoint[0].SHA256
	if _, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, wrongEndpoint); err == nil || !strings.Contains(err.Error(), "different suite, case, arm, model, or endpoint") {
		t.Fatalf("wrong cache Provider endpoint was accepted: %v", err)
	}

	observations, providerCalls = passingProviderCacheInputs(suite, validDigest())
	providerCalls = providerCalls[1:]
	if _, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls); err == nil || !strings.Contains(err.Error(), "has no external call batch") {
		t.Fatalf("missing cache Provider call was accepted: %v", err)
	}

	observations, providerCalls = passingProviderCacheInputs(suite, validDigest())
	observations[0].CacheReadTokens++
	observations[0].CacheHit = true
	if _, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls); err == nil || !strings.Contains(err.Error(), "does not match its external call batch") {
		t.Fatalf("cache token drift was accepted: %v", err)
	}

	observations, providerCalls = passingProviderCacheInputs(suite, validDigest())
	evidence, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls)
	if err != nil {
		t.Fatal(err)
	}
	evidence.ProviderCalls[0].Calls[0].DurationMicros++
	if _, err = NewProviderCacheEvaluator().Verify(suite, validDigest(), evidence); err == nil || !strings.Contains(err.Error(), "digest is invalid") {
		t.Fatalf("tampered cache Provider call was accepted: %v", err)
	}
}

func TestProviderCacheGateFailsClosedOnScopeInvalidationAndDuplicateWrites(t *testing.T) {
	suite := passingSuite()
	observations := passingProviderCacheObservations(suite)
	for index := range observations {
		switch observations[index].Phase {
		case CachePhaseCold:
			observations[index].CrossScopeHit = true
		case CachePhaseConcurrentSameKey:
			observations[index].ProviderCallIssued = true
			observations[index].ProviderSucceeded = true
			observations[index].CacheEligible = true
			observations[index].InputTokens = 100
			observations[index].CacheWriteTokens = 100
			observations[index].SingleflightWaiter = false
			observations[index].ProviderCostMicros = 110
		case CachePhasePostInvalidation:
			observations[index].CacheHit = true
			observations[index].CacheReadTokens = 80
			observations[index].FallbackError = true
		}
	}
	providerCalls := bindProviderCacheCallBatches(suite, validDigest(), observations)
	evidence, err := NewProviderCacheEvaluator().Build(suite, passingProviderCachePriceTable(), validDigest(), observations, providerCalls)
	if err != nil {
		t.Fatal(err)
	}
	report, err := NewProviderCacheEvaluator().Verify(suite, validDigest(), evidence)
	if err != nil {
		t.Fatal(err)
	}
	failures := providerCacheGateFailures(report)
	for _, want := range []string{"post-invalidation", "crossed tenant", "duplicate writes", "fallback returned errors"} {
		if !containsString(failures, want) {
			t.Fatalf("provider cache gate did not report %q: %v", want, failures)
		}
	}
}

func TestProviderCacheGateRejectsHitsWithoutPositiveEconomicBenefit(t *testing.T) {
	suite := passingSuite()
	observations, providerCalls := passingProviderCacheInputs(suite, validDigest())
	prices := passingProviderCachePriceTable()
	prices.Catalog.Rates[0].CacheWriteMicrosPerMillion = 10_000_000
	evidence, err := NewProviderCacheEvaluator().Build(suite, prices, validDigest(), observations, providerCalls)
	if err != nil {
		t.Fatal(err)
	}
	report, err := NewProviderCacheEvaluator().Verify(suite, validDigest(), evidence)
	if err != nil {
		t.Fatal(err)
	}
	metrics := report.Arms[ArmDomainry]
	if metrics.RequestHitRate <= 0 || metrics.NetSavingsMicros >= 0 {
		t.Fatalf("test did not create hit-but-more-expensive cache evidence: %+v", metrics)
	}
	if failures := providerCacheGateFailures(report); !containsString(failures, "positive net input-cost savings") {
		t.Fatalf("economically negative cache passed the release gate: %v", failures)
	}
}

func passingProviderCacheObservations(suite Suite) []ProviderCacheObservation {
	caseID := suite.Cases[0].ID
	type spec struct {
		id, phase, group string
		hit, waiter      bool
		write            int64
	}
	specs := []spec{
		{"cold", CachePhaseCold, "", false, false, 100},
		{"warm", CachePhaseWarmFirstHit, "", true, false, 0},
		{"hot", CachePhaseStableHot, "", true, false, 0},
		{"concurrent-leader", CachePhaseConcurrentSameKey, "group-1", false, false, 100},
		{"concurrent-waiter", CachePhaseConcurrentSameKey, "group-1", true, true, 0},
		{"invalidated", CachePhasePostInvalidation, "", false, false, 100},
	}
	observations := make([]ProviderCacheObservation, 0, len(specs))
	for index, item := range specs {
		read := int64(0)
		actual := int64(100)
		if item.hit {
			read, actual = 80, 20
		}
		issued := !item.waiter
		eligible := true
		if !issued {
			read, actual, item.write, item.hit, eligible = 0, 0, 0, false, false
		}
		observation := ProviderCacheObservation{
			CaseID: caseID, Arm: ArmDomainry, RequestID: item.id, Phase: item.phase,
			ProviderCallIssued: issued, ProviderSucceeded: issued, ProviderCostMicros: actual + item.write/10,
			ConcurrentGroupID: item.group, SingleflightWaiter: item.waiter, CacheEligible: eligible, CacheHit: item.hit,
			InputTokens: 100, CacheReadTokens: read, CacheWriteTokens: item.write,
			TTFTMillis: int64(10 + index), DurationMillis: int64(20 + index),
			ModelSHA256: validDigest(), PromptSHA256: validDigest(), ToolCatalogSHA256: validDigest(), PolicySHA256: validDigest(),
			ContextMemorySHA256: validDigest(), TenantSHA256: validDigest(), AuthorizationSHA256: validDigest(), ReleaseSHA256: validDigest(),
		}
		providerScope, err := ProviderCacheScopeSHA256(observation)
		if err != nil {
			panic(err)
		}
		observation.ProviderScopeSHA256 = providerScope
		if !issued {
			observation.InputTokens = 0
		}
		key, err := ProviderCacheKeySHA256(observation)
		if err != nil {
			panic(err)
		}
		observation.CacheKeySHA256 = key
		observations = append(observations, observation)
	}
	return observations
}

func passingProviderCachePriceTable(models ...string) ProviderCachePriceTable {
	selected := "frontier"
	if len(models) > 0 {
		selected = models[0]
	}
	catalog := OfficialModelPriceCatalog{Version: OfficialModelPriceCatalogVersion, Currency: "USD", RetrievedOn: "2026-12-05"}
	for _, model := range []string{"frontier", "family-a", "family-b", "cache-live"} {
		catalog.Rates = append(catalog.Rates, ModelPriceRate{
			Key: "fixture/" + model + "/standard", UpstreamProvider: "fixture", Model: model, Tier: "standard", Currency: "USD",
			InputMicrosPerMillion: 1_000_000, CacheReadMicrosPerMillion: 0, CacheWriteMicrosPerMillion: 100_000, OutputMicrosPerMillion: 1_000_000,
			SourceURL: "https://example.test/pricing",
		})
	}
	return ProviderCachePriceTable{Version: ProviderCachePriceTableVersion, Catalog: catalog, RateKey: "fixture/" + selected + "/standard"}
}

func passingProviderCacheInputs(suite Suite, endpointSHA256 string) ([]ProviderCacheObservation, []ExternalProviderCallBatch) {
	observations := passingProviderCacheObservations(suite)
	return observations, bindProviderCacheCallBatches(suite, endpointSHA256, observations)
}

func bindProviderCacheCallBatches(suite Suite, endpointSHA256 string, observations []ProviderCacheObservation) []ExternalProviderCallBatch {
	models := make(map[stabilityGroupKey]Model, len(suite.Cases)*3)
	for _, test := range suite.Cases {
		for _, run := range test.Runs {
			models[stabilityGroupKey{caseID: test.ID, arm: run.Arm}] = run.Model
		}
	}
	batches := make([]ExternalProviderCallBatch, 0, len(observations))
	leaders := make(map[string]string)
	for index := range observations {
		observation := &observations[index]
		if !observation.ProviderCallIssued {
			continue
		}
		model := models[stabilityGroupKey{caseID: observation.CaseID, arm: observation.Arm}]
		call := ExternalProviderCallRecord{
			Sequence: 1, Kind: fixtureCallStep, Purpose: "provider_cache", RequestSHA256: validDigest(),
			ReasoningEffort: model.ReasoningEffort, MaxOutputTokens: 4096,
			ResponseSHA256: validDigest(), UsageSHA256: validDigest(), ServedModel: model.Model, InputTokens: observation.InputTokens,
			OutputTokens: 1, CacheReadTokens: observation.CacheReadTokens, CacheWriteTokens: observation.CacheWriteTokens,
			CostMicros: observation.ProviderCostMicros, Succeeded: observation.ProviderSucceeded,
			DurationMicros: observation.DurationMillis * 1000, FirstTokenMicros: observation.TTFTMillis * 1000,
		}
		if !observation.ProviderSucceeded {
			call.ResponseSHA256 = ""
			call.ServedModel = ""
			call.ErrorCode = "provider_failure"
		}
		batch := ExternalProviderCallBatch{
			Version: ExternalProviderCallBatchVersion,
			Scope: ExternalProviderCallScope{
				SuiteID: suite.ID, Split: suite.Split, CaseID: observation.CaseID, Arm: observation.Arm,
				Workload: ProviderWorkloadCache, RequestID: observation.RequestID,
			},
			FactoryVersion: "provider-cache-test.v1", EndpointSHA256: endpointSHA256,
			ChatMaxOutputTokensField: testChatMaxOutputTokensField(model.Protocol),
			Model:                    agentsdk.ConversationModelIdentity{Provider: model.Provider, Protocol: model.Protocol, Model: model.Model, Fingerprint: model.Fingerprint}, ServedModel: call.ServedModel,
			Calls: []ExternalProviderCallRecord{call},
		}
		digest, err := providerRecordDigest(batch)
		if err != nil {
			panic(err)
		}
		batch.SHA256 = digest
		observation.ProviderRecordSHA256 = digest
		observation.ProviderRequestSHA256 = call.RequestSHA256
		if observation.Phase == CachePhaseConcurrentSameKey && !observation.SingleflightWaiter {
			leaders[providerCacheGroupKey(*observation)] = digest
		}
		batches = append(batches, batch)
	}
	for index := range observations {
		observation := &observations[index]
		if observation.SingleflightWaiter {
			observation.ProviderRecordSHA256 = leaders[providerCacheGroupKey(*observation)]
		}
	}
	return batches
}
