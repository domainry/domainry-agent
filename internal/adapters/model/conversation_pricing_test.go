package model

import (
	"strings"
	"testing"
)

func TestConversationUsagePricingRecomputesInputCacheAndOutputCost(t *testing.T) {
	pricing := ConversationUsagePricing{
		CatalogSHA256: strings.Repeat("a", 64), RateKey: "zai/glm-5.3/standard", Currency: "USD",
		InputMicrosPerMillion: 1_400_000, CacheReadMicrosPerMillion: 260_000, OutputMicrosPerMillion: 4_400_000,
	}
	model := &ConversationModel{config: ConversationModelConfig{UsagePricing: &pricing}}
	usage := map[string]any{
		"prompt_tokens": 1_000_000, "completion_tokens": 100_000,
		"prompt_tokens_details": map[string]any{"cached_tokens": 200_000},
		"cost_micros":           1,
	}
	if err := model.priceUsage(usage, true); err != nil {
		t.Fatal(err)
	}
	if got := usage["cost_micros"]; got != int64(1_612_000) {
		t.Fatalf("recomputed cost=%v want=1612000", got)
	}
}

func TestConversationUsagePricingRejectsConflictingProviderAliases(t *testing.T) {
	pricing := ConversationUsagePricing{
		CatalogSHA256: strings.Repeat("b", 64), RateKey: "deepseek/deepseek-v4-pro/off_peak", Currency: "USD",
		InputMicrosPerMillion: 660_000, CacheReadMicrosPerMillion: 22_000, OutputMicrosPerMillion: 1_980_000,
	}
	model := &ConversationModel{config: ConversationModelConfig{UsagePricing: &pricing}}
	err := model.priceUsage(map[string]any{"input_tokens": 10, "prompt_tokens": 11, "output_tokens": 1}, true)
	if err == nil || !strings.Contains(err.Error(), "conflicting token aliases") {
		t.Fatalf("conflicting aliases were accepted: %v", err)
	}
}
