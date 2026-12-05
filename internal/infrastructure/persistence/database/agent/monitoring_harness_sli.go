package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"

	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-agent/internal/monitoringmodel"
	"github.com/domainry/domainry-orm/query"
)

const monitoringEffectSampleLimit = 10000

type monitoringEffectSample struct {
	kind, provider, status, mutability, idempotencyKey string
	providerOperation                                  sql.NullString
	preparedAt, startedAt, uncertainAt, settledAt      int64
}

type monitoringLatencySamples struct {
	queue, execution, reconciliation, settlement []float64
}

type monitoringProviderAccumulator struct {
	snapshot  monitoringmodel.ProviderSLI
	execution []float64
}

// monitoringHarnessEffectSLI reads only physical lifecycle, identity and
// usage columns. The immutable input/result/authorization/usage JSON snapshots
// are deliberately absent from this query.
func (s *ConversationStore) monitoringHarnessEffectSLI(ctx context.Context, cutoff int64, snapshot *monitoringmodel.PersistenceSnapshot) (returnErr error) {
	if snapshot == nil {
		return fmt.Errorf("Agent monitoring Effect SLI target is required")
	}
	uncertain, err := s.monitoringCount(ctx, harnessRunEffectTable, query.Equal("status", string(harness.EffectStateUncertain)))
	if err != nil {
		return fmt.Errorf("count uncertain Effect backlog: %w", err)
	}
	snapshot.Effect.UncertainBacklog = uncertain
	providers, err := s.monitoringHarnessEffectTotals(ctx, cutoff, snapshot)
	if err != nil {
		return err
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectTable).
		Columns(
			"effect_kind", "handler_key", "status", "effect_mutability", "idempotency_key", "provider_operation_id",
			"prepared_at", "started_at", "uncertain_at", "settled_at",
		).
		Where(query.GreaterThanOrEqual("updated_at", cutoff)).
		OrderBy(query.Descending("updated_at")).Limit(monitoringEffectSampleLimit).Build()
	if err != nil {
		return fmt.Errorf("build Effect SLI sample query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Effect SLI samples: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	latencies := monitoringLatencySamples{}
	modelExecution := make([]float64, 0)
	toolExecution := make([]float64, 0)
	memoryExecution := make([]float64, 0)
	writeOperations := map[string]map[string]struct{}{}
	for rows.Next() {
		var sample monitoringEffectSample
		if err = rows.Scan(
			&sample.kind, &sample.provider, &sample.status, &sample.mutability, &sample.idempotencyKey, &sample.providerOperation,
			&sample.preparedAt, &sample.startedAt, &sample.uncertainAt, &sample.settledAt,
		); err != nil {
			return fmt.Errorf("scan Effect SLI sample: %w", err)
		}
		if _, valid := harness.ParseEffectStateProjection(sample.status); !harness.EffectKind(sample.kind).Valid() || !valid {
			return fmt.Errorf("Effect SLI sample kind/status %q/%q is invalid", sample.kind, sample.status)
		}
		providerKey := monitoringProviderAccumulatorKey(sample.kind, sample.provider)
		provider := providers[providerKey]
		if provider == nil {
			if len(providers) >= monitoringmodel.EffectHandlerCardinalityLimit {
				return fmt.Errorf("Effect SLI handler cardinality exceeds collection bound")
			}
			provider = &monitoringProviderAccumulator{snapshot: monitoringmodel.ProviderSLI{Kind: sample.kind, Key: monitoringProviderKey(sample.provider)}}
			providers[providerKey] = provider
		}
		good, _ := monitoringEffectOutcome(sample.status)
		appendEffectLatencySamples(sample, &latencies, &provider.execution)
		if latency, available := effectExecutionLatency(sample); available {
			switch harness.EffectKind(sample.kind) {
			case harness.EffectKindModel:
				modelExecution = append(modelExecution, latency)
			case harness.EffectKindTool:
				toolExecution = append(toolExecution, latency)
			}
		}
		if isMemorySnapshotHandler(sample.provider) {
			if latency, available := effectExecutionLatency(sample); available {
				memoryExecution = append(memoryExecution, latency)
			}
		}
		if good && sample.mutability == "write" && sample.providerOperation.Valid && sample.providerOperation.String != "" {
			operations := writeOperations[sample.idempotencyKey]
			if operations == nil {
				operations = map[string]struct{}{}
				writeOperations[sample.idempotencyKey] = operations
			}
			operations[sample.providerOperation.String] = struct{}{}
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Effect SLI samples: %w", err)
	}
	for _, operations := range writeOperations {
		if len(operations) > 1 {
			snapshot.Effect.DuplicateWrites++
		}
	}
	snapshot.Effect.QueueWait = percentileLatency(latencies.queue)
	snapshot.Effect.Execution = percentileLatency(latencies.execution)
	snapshot.Effect.Reconciliation = percentileLatency(latencies.reconciliation)
	snapshot.Effect.Settlement = percentileLatency(latencies.settlement)
	snapshot.Model.Execution = percentileLatency(modelExecution)
	snapshot.Tool.Execution = percentileLatency(toolExecution)
	snapshot.Memory.Retrieval = percentileLatency(memoryExecution)
	keys := make([]string, 0, len(providers))
	for key := range providers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	snapshot.Provider = make([]monitoringmodel.ProviderSLI, 0, len(keys))
	for _, key := range keys {
		provider := providers[key]
		provider.snapshot.Execution = percentileLatency(provider.execution)
		snapshot.Provider = append(snapshot.Provider, provider.snapshot)
	}
	return nil
}

func (s *ConversationStore) monitoringHarnessEffectTotals(ctx context.Context, cutoff int64, snapshot *monitoringmodel.PersistenceSnapshot) (providers map[string]*monitoringProviderAccumulator, returnErr error) {
	retryCount := query.Count(query.CaseWhen(query.GreaterThan("operation_attempt", int64(1)), query.Column("operation_attempt")))
	modelUsage := query.And(query.Equal("effect_kind", string(harness.EffectKindModel)), query.Equal("usage_present", true), query.GreaterThan("usage_input_tokens", int64(0)))
	cacheHit := query.And(modelUsage, query.GreaterThan("usage_cache_read_tokens", int64(0)))
	cacheCostKnown := query.And(modelUsage, query.Equal("usage_cache_cost_present", true))
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectTable).
		Projections(
			query.Project(query.Column("effect_kind")), query.Project(query.Column("handler_key")), query.Project(query.Column("status")), query.Project(query.Column("price_currency")), query.Project(query.CountAll()),
			query.Project(query.Coalesce(query.Sum(query.Column("usage_input_tokens")), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.Column("usage_output_tokens")), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.Column("usage_cost_micros")), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.Column("usage_cost_units")), query.Value(0))),
			query.Project(retryCount),
			query.Project(query.Count(query.CaseWhen(modelUsage, query.Column("id")))),
			query.Project(query.Count(query.CaseWhen(cacheHit, query.Column("id")))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(modelUsage, query.Column("usage_input_tokens")).Else(0)), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(modelUsage, query.Column("usage_cache_read_tokens")).Else(0)), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(modelUsage, query.Column("usage_cache_write_tokens")).Else(0)), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(modelUsage, query.Column("usage_cost_micros")).Else(0)), query.Value(0))),
			query.Project(query.Count(query.CaseWhen(cacheCostKnown, query.Column("id")))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(cacheCostKnown, query.Column("usage_uncached_input_cost_micros")).Else(0)), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(cacheCostKnown, query.Column("usage_actual_input_cost_micros")).Else(0)), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(cacheCostKnown, query.Column("usage_cache_write_cost_micros")).Else(0)), query.Value(0))),
			query.Project(query.Coalesce(query.Sum(query.CaseWhen(cacheCostKnown, query.Column("usage_cache_net_savings_micros")).Else(0)), query.Value(0))),
		).
		Where(query.GreaterThanOrEqual("updated_at", cutoff)).
		GroupBy(query.Column("effect_kind"), query.Column("handler_key"), query.Column("status"), query.Column("price_currency")).Build()
	if err != nil {
		return nil, fmt.Errorf("build Effect SLI aggregate query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query Effect SLI aggregates: %w", err)
	}
	defer func() { returnErr = errors.Join(returnErr, rows.Close()) }()
	providers = map[string]*monitoringProviderAccumulator{}
	for rows.Next() {
		var effectKind, handlerKey, status string
		var priceCurrency sql.NullString
		var count int
		var inputTokens, outputTokens, costMicros, costUnits, retries int64
		var cacheEligible, cacheHits, cachePriced int
		var cacheInput, cacheRead, cacheWrite, cacheCost int64
		var uncachedInputCost, actualInputCost, cacheWriteCost, cacheNetSavings int64
		if err = rows.Scan(&effectKind, &handlerKey, &status, &priceCurrency, &count, &inputTokens, &outputTokens, &costMicros, &costUnits, &retries, &cacheEligible, &cacheHits, &cacheInput, &cacheRead, &cacheWrite, &cacheCost, &cachePriced, &uncachedInputCost, &actualInputCost, &cacheWriteCost, &cacheNetSavings); err != nil {
			return nil, fmt.Errorf("scan Effect SLI aggregate: %w", err)
		}
		_, validState := harness.ParseEffectStateProjection(status)
		if !harness.EffectKind(effectKind).Valid() || !validState || count < 0 || inputTokens < 0 || outputTokens < 0 || costMicros < 0 || costUnits < 0 || retries < 0 || cacheEligible < 0 || cacheHits < 0 || cacheHits > cacheEligible || cachePriced < 0 || cachePriced > cacheEligible || cacheInput < 0 || cacheRead < 0 || cacheRead > cacheInput || cacheWrite < 0 || cacheCost < 0 || uncachedInputCost < 0 || actualInputCost < 0 || cacheWriteCost < 0 {
			return nil, fmt.Errorf("Effect SLI aggregate for handler %q is invalid", handlerKey)
		}
		if cachePriced > 0 {
			currency := strings.ToUpper(strings.TrimSpace(priceCurrency.String))
			if !priceCurrency.Valid || currency == "" || len(currency) > 16 || currency != priceCurrency.String || snapshot.Cache.Currency != "" && snapshot.Cache.Currency != currency {
				return nil, fmt.Errorf("Provider Cache SLI contains invalid or mixed price currencies")
			}
			snapshot.Cache.Currency = currency
		}
		providerKey := monitoringProviderAccumulatorKey(effectKind, handlerKey)
		provider := providers[providerKey]
		if provider == nil {
			if len(providers) >= monitoringmodel.EffectHandlerCardinalityLimit {
				return nil, fmt.Errorf("Effect SLI handler cardinality exceeds collection bound")
			}
			provider = &monitoringProviderAccumulator{snapshot: monitoringmodel.ProviderSLI{Kind: effectKind, Key: monitoringProviderKey(handlerKey)}}
			providers[providerKey] = provider
		}
		provider.snapshot.Total += count
		provider.snapshot.InputTokens += inputTokens
		provider.snapshot.OutputTokens += outputTokens
		provider.snapshot.CostMicros += costMicros
		provider.snapshot.CostUnits += costUnits
		snapshot.Effect.Total += count
		snapshot.Effect.Retries += int(retries)
		snapshot.Effect.InputTokens += inputTokens
		snapshot.Effect.OutputTokens += outputTokens
		snapshot.Effect.CostMicros += costMicros
		snapshot.Effect.CostUnits += costUnits
		snapshot.Cache.EligibleRequests += cacheEligible
		snapshot.Cache.HitRequests += cacheHits
		snapshot.Cache.InputTokens += cacheInput
		snapshot.Cache.ReadTokens += cacheRead
		snapshot.Cache.WriteTokens += cacheWrite
		snapshot.Cache.CostMicros += cacheCost
		snapshot.Cache.PricedRequests += cachePriced
		snapshot.Cache.UncachedInputCostMicros += uncachedInputCost
		snapshot.Cache.ActualInputCostMicros += actualInputCost
		snapshot.Cache.CacheWriteCostMicros += cacheWriteCost
		snapshot.Cache.NetSavingsMicros += cacheNetSavings
		kindSLI := monitoringEffectKindSLI(snapshot, harness.EffectKind(effectKind))
		if kindSLI != nil {
			kindSLI.Total += count
			kindSLI.InputTokens += inputTokens
			kindSLI.OutputTokens += outputTokens
			kindSLI.CostMicros += costMicros
			kindSLI.CostUnits += costUnits
		}
		good, bad := monitoringEffectOutcome(status)
		if good {
			provider.snapshot.Good += count
			snapshot.Effect.Good += count
			if kindSLI != nil {
				kindSLI.Good += count
			}
		} else if bad {
			provider.snapshot.Bad += count
			snapshot.Effect.Bad += count
			if kindSLI != nil {
				kindSLI.Bad += count
			}
		}
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate Effect SLI aggregates: %w", err)
	}
	snapshot.Cache.SavingsKnown = snapshot.Cache.EligibleRequests > 0 && snapshot.Cache.PricedRequests == snapshot.Cache.EligibleRequests
	return providers, nil
}

func monitoringEffectKindSLI(snapshot *monitoringmodel.PersistenceSnapshot, kind harness.EffectKind) *monitoringmodel.EffectKindSLI {
	if snapshot == nil {
		return nil
	}
	switch kind {
	case harness.EffectKindModel:
		return &snapshot.Model
	case harness.EffectKindTool:
		return &snapshot.Tool
	default:
		return nil
	}
}

func monitoringEffectOutcome(status string) (good, bad bool) {
	state, valid := harness.ParseEffectStateProjection(status)
	if !valid {
		return false, false
	}
	switch state {
	case harness.EffectStateSucceeded, harness.EffectStateCompensated:
		return true, false
	case harness.EffectStateFailed, harness.EffectStateCancelled, harness.EffectStateCompensationFailed:
		return false, true
	default:
		return false, false
	}
}

func monitoringProviderAccumulatorKey(kind, handler string) string {
	return kind + "\x00" + monitoringProviderKey(handler)
}

func monitoringProviderKey(value string) string {
	if value != "" && len(value) <= 128 {
		safe := true
		for _, char := range value {
			if char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '.' || char == '_' || char == ':' || char == '-' {
				continue
			}
			safe = false
			break
		}
		if safe {
			return value
		}
	}
	return monitoringmodel.ContentReference("provider", value)
}

func appendEffectLatencySamples(sample monitoringEffectSample, all *monitoringLatencySamples, providerExecution *[]float64) {
	if sample.startedAt >= sample.preparedAt && sample.startedAt > 0 {
		all.queue = append(all.queue, float64(sample.startedAt-sample.preparedAt))
	}
	if value, available := effectExecutionLatency(sample); available {
		all.execution = append(all.execution, value)
		*providerExecution = append(*providerExecution, value)
	}
	if sample.uncertainAt > 0 && sample.settledAt >= sample.uncertainAt {
		all.reconciliation = append(all.reconciliation, float64(sample.settledAt-sample.uncertainAt))
	}
	if sample.settledAt >= sample.preparedAt && sample.settledAt > 0 {
		all.settlement = append(all.settlement, float64(sample.settledAt-sample.preparedAt))
	}
}

func effectExecutionLatency(sample monitoringEffectSample) (float64, bool) {
	executionEnd := sample.settledAt
	if sample.uncertainAt > 0 {
		executionEnd = sample.uncertainAt
	}
	if sample.startedAt <= 0 || executionEnd < sample.startedAt {
		return 0, false
	}
	return float64(executionEnd - sample.startedAt), true
}

func isMemorySnapshotHandler(handler string) bool {
	return handler == enterpriseconversation.MemorySnapshotEffectHandlerKey || handler == enterprisetask.MemorySnapshotEffectHandlerKey
}

func percentileLatency(values []float64) monitoringmodel.LatencySLI {
	if len(values) == 0 {
		return monitoringmodel.LatencySLI{}
	}
	sort.Float64s(values)
	return monitoringmodel.LatencySLI{
		Samples: len(values), P50Milliseconds: percentileValue(values, .50),
		P95Milliseconds: percentileValue(values, .95), P99Milliseconds: percentileValue(values, .99),
	}
}

func percentileValue(sorted []float64, quantile float64) float64 {
	index := int(float64(len(sorted))*quantile+.999999999) - 1
	if index < 0 {
		index = 0
	}
	if index >= len(sorted) {
		index = len(sorted) - 1
	}
	return sorted[index]
}
