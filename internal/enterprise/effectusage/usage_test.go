package effectusage

import (
	"errors"
	"testing"

	"github.com/domainry/domainry-agent/internal/harness"
)

func TestUsageNormalizesHotDimensionsAndPreservesEvidence(t *testing.T) {
	usage, err := FromMap("test.provider-usage", map[string]any{
		"prompt_tokens": 12, "completion_tokens": 3, "prompt_tokens_details": map[string]any{"cached_tokens": 4},
		"steps": 2, "model_calls": 3, "cost_micros": 19, "tool_calls": 2, "delegated_cost_units": 7, "provider_note": "cold",
	})
	if err != nil {
		t.Fatal(err)
	}
	if usage.Steps() != 2 || usage.ModelAttempts() != 3 || usage.InputTokens() != 12 || usage.OutputTokens() != 3 || usage.CacheReadTokens() != 4 || usage.CostMicros() != 19 || usage.ToolCalls() != 2 || usage.DelegatedCostUnits() != 7 {
		t.Fatalf("normalized usage=%+v", usage)
	}
	restored, err := DecodeMap(usage, "test.provider-usage")
	if err != nil || restored["provider_note"] != "cold" {
		t.Fatalf("restored=%#v err=%v", restored, err)
	}
}

func TestUsagePreservesEnterpriseObservedMinimumWithoutProviderEvidence(t *testing.T) {
	usage, err := FromMapWithBase("test.provider-usage", nil, harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1})
	if err != nil || usage == nil || usage.Steps() != 1 || usage.ModelAttempts() != 1 {
		t.Fatalf("usage=%+v err=%v", usage, err)
	}
	values, err := DecodeMap(usage, "test.provider-usage")
	if err != nil || len(values) != 0 {
		t.Fatalf("values=%#v err=%v", values, err)
	}
}

func TestUsageProviderEvidenceCannotEraseEnterpriseObservedMinimums(t *testing.T) {
	base := harness.EffectUsageSpec{
		Steps: 1, ModelAttempts: 1, InputTokens: 2, OutputTokens: 3, CacheReadTokens: 4, CacheWriteTokens: 5,
		CostMicros: 6, ToolCalls: 7, CostUnits: 8, DurationMilliseconds: 9, DelegatedCostUnits: 10,
	}
	usage, err := FromMapWithBase("test.provider-usage", map[string]any{"input_tokens": 1, "duration_ms": 1}, base)
	if err != nil {
		t.Fatal(err)
	}
	if usage.Steps() != 1 || usage.ModelAttempts() != 1 || usage.InputTokens() != 2 || usage.OutputTokens() != 3 ||
		usage.CacheReadTokens() != 4 || usage.CacheWriteTokens() != 5 || usage.CostMicros() != 6 || usage.ToolCalls() != 7 ||
		usage.CostUnits() != 8 || usage.DurationMilliseconds() != 9 || usage.DelegatedCostUnits() != 10 {
		t.Fatalf("provider evidence erased server observations: %+v", usage)
	}
}

func TestUsageRejectsAmbiguousOrMalformedHotDimensions(t *testing.T) {
	for _, values := range []map[string]any{
		{"input_tokens": 2, "prompt_tokens": 3},
		{"output_tokens": -1},
		{"cost_micros": 1.5},
		{"tool_calls": "secret"},
	} {
		if _, err := FromMap("test.provider-usage", values); !errors.Is(err, ErrInvalid) {
			t.Fatalf("usage %#v err=%v", values, err)
		}
	}
	if _, err := harness.NewEffectUsage(harness.EffectUsageSpec{}); !errors.Is(err, harness.ErrEffectUsageInvalid) {
		t.Fatalf("empty usage err=%v", err)
	}
}
