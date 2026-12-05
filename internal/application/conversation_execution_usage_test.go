package application

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestExecutionUsageAddRejectsInvalidValuesWithoutPartialMutation(t *testing.T) {
	total := map[string]any{"input_tokens": int64(2), "cost": 1.25}
	if err := executionUsageAdd(total, map[string]any{"input_tokens": json.Number("3"), "output_tokens": uint32(4)}); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"input_tokens": float64(5), "output_tokens": float64(4), "cost": 1.25}
	if !reflect.DeepEqual(total, want) {
		t.Fatalf("usage=%#v want=%#v", total, want)
	}

	before := map[string]any{}
	for key, value := range total {
		before[key] = value
	}
	if err := executionUsageAdd(total, map[string]any{"cached_tokens": 8, "invalid": map[string]any{"secret": 1}}); err == nil {
		t.Fatal("non-numeric usage was accepted")
	}
	if !reflect.DeepEqual(total, before) {
		t.Fatalf("invalid batch partially mutated usage: before=%#v after=%#v", before, total)
	}
	if err := executionUsageAdd(total, map[string]any{"negative": -1}); err == nil {
		t.Fatal("negative usage was accepted")
	}
}

func TestExecutionUsageAddAggregatesKnownProviderDetailMaps(t *testing.T) {
	total := map[string]any{
		"prompt_tokens":         float64(10),
		"prompt_tokens_details": map[string]any{"cached_tokens": float64(3)},
	}
	err := executionUsageAdd(total, map[string]any{
		"prompt_tokens":             float64(20),
		"prompt_tokens_details":     map[string]any{"cached_tokens": float64(7)},
		"completion_tokens_details": map[string]any{"reasoning_tokens": float64(5)},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"prompt_tokens":             float64(30),
		"prompt_tokens_details":     map[string]any{"cached_tokens": float64(10)},
		"completion_tokens_details": map[string]any{"reasoning_tokens": float64(5)},
	}
	if !reflect.DeepEqual(total, want) {
		t.Fatalf("usage=%#v want=%#v", total, want)
	}
}

func TestExecutionUsageAddRejectsInvalidExistingLedgerValue(t *testing.T) {
	total := map[string]any{"input_tokens": "two"}
	if err := executionUsageAdd(total, map[string]any{"input_tokens": 1}); err == nil {
		t.Fatal("invalid existing usage value was silently replaced")
	}
	if total["input_tokens"] != "two" {
		t.Fatalf("invalid existing value changed: %#v", total)
	}
}
