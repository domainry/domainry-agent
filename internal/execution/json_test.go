package execution

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestJSONContractCanonicalProfile(t *testing.T) {
	first, err := CompileJSONContract(json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`))
	if err != nil {
		t.Fatal(err)
	}
	second, err := CompileJSONContract(json.RawMessage(`{"required":["id"],"properties":{"id":{"type":"string"}},"type":"object"}`))
	if err != nil {
		t.Fatal(err)
	}
	if first.Digest() != second.Digest() || string(first.CanonicalSchema()) != string(second.CanonicalSchema()) {
		t.Fatal("semantically identical schemas did not share a canonical contract")
	}
	if err = first.Validate([]byte(`{"id":"one"}`), 1024); err != nil {
		t.Fatal(err)
	}
	if err = first.Validate([]byte(`{"id":"one","unexpected":true}`), 1024); err == nil {
		t.Fatal("object without additionalProperties accepted an unknown field")
	}
	if err = first.Validate([]byte(`{"id":"one"} trailing explanation`), 1024); err == nil {
		t.Fatal("JSON followed by model prose was accepted")
	}
}

func TestJSONContractRejectsUnboundedOrRemoteSchemas(t *testing.T) {
	tests := []string{
		`{}`,
		`true`,
		`{"type":"any"}`,
		`{"type":"object","additionalProperties":true}`,
		`{"$ref":"https://example.invalid/schema.json"}`,
	}
	for _, raw := range tests {
		if _, err := CompileJSONContract(json.RawMessage(raw)); err == nil {
			t.Fatalf("unsafe schema accepted: %s", raw)
		}
	}
}

func TestJSONContractBoundsRecursiveLocalSchemaAtRuntime(t *testing.T) {
	contract, err := CompileJSONContract(json.RawMessage(`{"$ref":"#/$defs/node","$defs":{"node":{"type":"object","properties":{"next":{"$ref":"#/$defs/node"}},"additionalProperties":false}}}`))
	if err != nil {
		t.Fatal(err)
	}
	value := any(map[string]any{})
	for range maxContractValueDepth + 2 {
		value = map[string]any{"next": value}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err = contract.Validate(raw, maxContractValueBytes); !errors.Is(err, ErrJSONValueTooLarge) {
		t.Fatalf("recursive instance error=%v", err)
	}
}

func TestJSONContractAllowsBoundedOpaqueValue(t *testing.T) {
	raw := json.RawMessage(`{"type":"object","properties":{"payload":{"x-domainry-opaque":{"max_bytes":64,"max_depth":3,"max_keys":4,"max_items":4}}},"required":["payload"],"additionalProperties":false}`)
	contract, err := CompileJSONContract(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err = contract.Validate([]byte(`{"payload":{"a":[1,2]}}`), 1024); err != nil {
		t.Fatal(err)
	}
	if err = contract.Validate([]byte(`{"payload":{"a":{"b":{"c":{"d":1}}}}}`), 1024); !errors.Is(err, ErrJSONValueTooLarge) {
		t.Fatalf("deep opaque value error=%v", err)
	}
	if err = contract.Validate([]byte(`{"payload":{"a":1,"b":2,"c":3,"d":4,"e":5}}`), 1024); !errors.Is(err, ErrJSONValueTooLarge) {
		t.Fatalf("wide opaque value error=%v", err)
	}
}

func TestHandlerOutputContractExplicitlyBoundsLegacyOpenValues(t *testing.T) {
	contract, err := CompileHandlerOutputJSONContract(json.RawMessage(`{"type":"object","properties":{"value":{}},"required":["value"]}`), 128)
	if err != nil {
		t.Fatal(err)
	}
	canonical := string(contract.CanonicalSchema())
	if !strings.Contains(canonical, `"x-domainry-opaque"`) || !strings.Contains(canonical, `"additionalProperties":false`) {
		t.Fatalf("output contract did not freeze explicit opaque bounds: %s", canonical)
	}
	if err = contract.Validate([]byte(`{"value":{"ok":true}}`), 128); err != nil {
		t.Fatal(err)
	}
}

func TestJSONContractRejectsDeepAndLargeInstances(t *testing.T) {
	contract, err := CompileJSONContract(json.RawMessage(`{"type":"object","properties":{"values":{"type":"array","items":{"type":"integer"}}},"required":["values"]}`))
	if err != nil {
		t.Fatal(err)
	}
	values := make([]int, maxContractArrayItems+1)
	raw, err := json.Marshal(map[string]any{"values": values})
	if err != nil {
		t.Fatal(err)
	}
	if err = contract.Validate(raw, maxContractValueBytes); !errors.Is(err, ErrJSONValueTooLarge) {
		t.Fatalf("large array error=%v", err)
	}
}

func TestJSONContractRejectsWrongUnionBranch(t *testing.T) {
	contract, err := CompileJSONContract(json.RawMessage(`{"oneOf":[{"type":"object","properties":{"kind":{"const":"count"},"value":{"type":"integer"}},"required":["kind","value"],"additionalProperties":false},{"type":"object","properties":{"kind":{"const":"name"},"value":{"type":"string"}},"required":["kind","value"],"additionalProperties":false}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = contract.Validate([]byte(`{"kind":"count","value":"not-a-number"}`), 1024); err == nil {
		t.Fatal("value from the wrong union branch was accepted")
	}
}
