package execution

import "testing"

func TestInteractiveEvidenceBindingsRequireTypedBoundedRules(t *testing.T) {
	config := map[string]any{InteractiveEvidenceBindingsConfigKey: map[string]any{
		"version": 1,
		"bindings": []any{
			map[string]any{"target_field": "evidence_ref", "object_key": "quota_snapshot", "parts": []any{map[string]any{"field": "reference"}}},
			map[string]any{"target_field": "evidence_ref", "object_key": "change_request", "parts": []any{map[string]any{"field": "reference"}, map[string]any{"literal": "audit"}, map[string]any{"field": "evidence_id"}}},
		},
	}}
	bindings, err := InteractiveEvidenceBindings(config)
	if err != nil || len(bindings) != 2 || bindings[1].Parts[1].Literal != "audit" {
		t.Fatalf("bindings=%+v err=%v", bindings, err)
	}
	for _, invalid := range []map[string]any{
		{InteractiveEvidenceBindingsConfigKey: map[string]any{
			"version": 2, "bindings": []any{},
		}},
		{InteractiveEvidenceBindingsConfigKey: map[string]any{
			"version": 1, "unknown": true,
			"bindings": []any{map[string]any{"target_field": "evidence_ref", "object_key": "change_request", "parts": []any{map[string]any{"field": "reference"}}}},
		}},
		{InteractiveEvidenceBindingsConfigKey: map[string]any{
			"version":  1,
			"bindings": []any{map[string]any{"target_field": "evidence-ref", "object_key": "change_request", "parts": []any{map[string]any{"field": "reference"}}}},
		}},
		{InteractiveEvidenceBindingsConfigKey: map[string]any{
			"version":  1,
			"bindings": []any{map[string]any{"target_field": "evidence_ref", "object_key": "change_request", "parts": []any{map[string]any{"field": "reference", "literal": "audit"}}}},
		}},
	} {
		if _, err := InteractiveEvidenceBindings(invalid); err == nil {
			t.Fatalf("invalid bindings accepted: %#v", invalid)
		}
	}
}
