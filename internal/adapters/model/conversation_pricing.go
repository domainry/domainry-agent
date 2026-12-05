package model

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
)

// ConversationUsagePricing is one immutable rate selected from a separately
// frozen model-price catalog. Rates are integer micro-USD per one million
// tokens, avoiding floating-point drift in durable usage and release evidence.
type ConversationUsagePricing struct {
	CatalogSHA256              string `json:"catalog_sha256"`
	RateKey                    string `json:"rate_key"`
	Currency                   string `json:"currency"`
	InputMicrosPerMillion      int64  `json:"input_micros_per_million"`
	CacheReadMicrosPerMillion  int64  `json:"cache_read_micros_per_million"`
	CacheWriteMicrosPerMillion int64  `json:"cache_write_micros_per_million"`
	OutputMicrosPerMillion     int64  `json:"output_micros_per_million"`
}

func (pricing ConversationUsagePricing) Validate() error {
	digest, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(pricing.CatalogSHA256)))
	if err != nil || len(digest) != 32 || strings.TrimSpace(pricing.RateKey) == "" || pricing.Currency != "USD" ||
		pricing.InputMicrosPerMillion <= 0 || pricing.CacheReadMicrosPerMillion < 0 || pricing.CacheReadMicrosPerMillion > pricing.InputMicrosPerMillion ||
		pricing.CacheWriteMicrosPerMillion < 0 || pricing.OutputMicrosPerMillion <= 0 {
		return fmt.Errorf("model price rate is invalid")
	}
	return nil
}

func (m *ConversationModel) ConversationModelPriceCatalogSHA256() string {
	if m == nil || m.config.UsagePricing == nil {
		return ""
	}
	return m.config.UsagePricing.CatalogSHA256
}

func (m *ConversationModel) ConversationModelPriceRateKey() string {
	if m == nil || m.config.UsagePricing == nil {
		return ""
	}
	return m.config.UsagePricing.RateKey
}

func (m *ConversationModel) priceUsage(usage map[string]any, requireComplete bool) error {
	if m == nil || m.config.UsagePricing == nil || len(usage) == 0 && !requireComplete {
		return nil
	}
	if usage == nil {
		return fmt.Errorf("Provider usage is missing")
	}
	input, inputFound, err := conversationUsageCount(usage, "input_tokens", "prompt_tokens")
	if err != nil {
		return fmt.Errorf("input tokens: %w", err)
	}
	output, outputFound, err := conversationUsageCount(usage, "output_tokens", "completion_tokens")
	if err != nil {
		return fmt.Errorf("output tokens: %w", err)
	}
	if requireComplete && (!inputFound || !outputFound) {
		return fmt.Errorf("successful Provider usage is incomplete")
	}
	cacheRead, _, err := conversationCacheUsageCount(usage, false)
	if err != nil {
		return fmt.Errorf("cache-read tokens: %w", err)
	}
	cacheWrite, _, err := conversationCacheUsageCount(usage, true)
	if err != nil {
		return fmt.Errorf("cache-write tokens: %w", err)
	}
	if cacheRead > input {
		return fmt.Errorf("cache-read tokens exceed input tokens")
	}
	rates := *m.config.UsagePricing
	parts := [4]struct {
		tokens int64
		rate   int64
	}{
		{tokens: input - cacheRead, rate: rates.InputMicrosPerMillion},
		{tokens: cacheRead, rate: rates.CacheReadMicrosPerMillion},
		{tokens: cacheWrite, rate: rates.CacheWriteMicrosPerMillion},
		{tokens: output, rate: rates.OutputMicrosPerMillion},
	}
	var cost int64
	for _, part := range parts {
		value, priceErr := conversationTokenCostMicros(part.tokens, part.rate)
		if priceErr != nil {
			return priceErr
		}
		if value > math.MaxInt64-cost {
			return fmt.Errorf("model usage cost overflows int64")
		}
		cost += value
	}
	usage["cost_micros"] = cost
	return nil
}

func conversationUsageCount(usage map[string]any, keys ...string) (int64, bool, error) {
	var value int64
	found := false
	for _, key := range keys {
		raw, exists := usage[key]
		if !exists {
			continue
		}
		count, err := conversationUsageInteger(raw)
		if err != nil {
			return 0, false, fmt.Errorf("%s: %w", key, err)
		}
		if found && count != value {
			return 0, false, fmt.Errorf("conflicting token aliases")
		}
		value, found = count, true
	}
	return value, found, nil
}

func conversationCacheUsageCount(usage map[string]any, write bool) (int64, bool, error) {
	keys := []string{"cache_read_input_tokens", "cache_read_tokens"}
	detailKeys := []string{"cached_tokens", "cache_read_tokens"}
	if write {
		keys = []string{"cache_creation_input_tokens", "cache_write_input_tokens", "cache_write_tokens"}
		detailKeys = []string{"cache_creation_tokens", "cache_write_tokens"}
	}
	values := make(map[string]any, len(keys)+4)
	for _, key := range keys {
		if raw, exists := usage[key]; exists {
			values[key] = raw
		}
	}
	for _, detailsKey := range []string{"prompt_tokens_details", "input_tokens_details"} {
		details, exists := usage[detailsKey].(map[string]any)
		if !exists {
			continue
		}
		for _, key := range detailKeys {
			if raw, present := details[key]; present {
				values[detailsKey+"."+key] = raw
			}
		}
	}
	ordered := make([]string, 0, len(values))
	for key := range values {
		ordered = append(ordered, key)
	}
	// Map iteration must not influence which diagnostic or alias wins.
	sort.Strings(ordered)
	var value int64
	found := false
	for _, key := range ordered {
		count, err := conversationUsageInteger(values[key])
		if err != nil {
			return 0, false, fmt.Errorf("%s: %w", key, err)
		}
		if found && count != value {
			return 0, false, fmt.Errorf("conflicting token aliases")
		}
		value, found = count, true
	}
	return value, found, nil
}

func conversationUsageInteger(value any) (int64, error) {
	switch typed := value.(type) {
	case int:
		if typed < 0 {
			return 0, fmt.Errorf("negative value")
		}
		return int64(typed), nil
	case int64:
		if typed < 0 {
			return 0, fmt.Errorf("negative value")
		}
		return typed, nil
	case float64:
		if typed < 0 || typed > math.MaxInt64 || math.Trunc(typed) != typed {
			return 0, fmt.Errorf("non-integer value")
		}
		return int64(typed), nil
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil || parsed < 0 {
			return 0, fmt.Errorf("non-integer value")
		}
		return parsed, nil
	default:
		return 0, fmt.Errorf("unsupported numeric value")
	}
}

func conversationTokenCostMicros(tokens, rate int64) (int64, error) {
	if tokens < 0 || rate < 0 {
		return 0, fmt.Errorf("model token count or price is invalid")
	}
	if tokens == 0 || rate == 0 {
		return 0, nil
	}
	if tokens > (math.MaxInt64-999_999)/rate {
		return 0, fmt.Errorf("model usage cost overflows int64")
	}
	return (tokens*rate + 999_999) / 1_000_000, nil
}
