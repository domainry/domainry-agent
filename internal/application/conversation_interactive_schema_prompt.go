package application

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
)

// compactInteractiveOutputSchema renders the validation-relevant JSON Schema
// subset as a deterministic model-facing contract. The complete source schema
// remains in the Agent snapshot and is still compiled for server-side
// validation. Unsupported schemas fall back to canonical JSON rather than
// weakening or guessing their meaning.
func compactInteractiveOutputSchema(schema map[string]any) string {
	if schema == nil {
		return ""
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var normalized any
	if decoder.Decode(&normalized) != nil {
		return "json=" + string(raw)
	}
	var out strings.Builder
	if !renderCompactInteractiveSchema(&out, normalized, 0) || out.Len() >= len(raw) {
		return "json=" + string(raw)
	}
	return out.String()
}

func renderCompactInteractiveSchema(out *strings.Builder, value any, depth int) bool {
	if depth > 32 {
		return false
	}
	node, ok := value.(map[string]any)
	if !ok || !compactInteractiveSchemaKeys(node) {
		return false
	}
	parts := make([]string, 0, 4)
	base, ok := compactInteractiveSchemaBase(node, depth)
	if !ok {
		return false
	}
	if base != "" {
		parts = append(parts, base)
	}
	for _, composition := range []struct {
		key       string
		separator string
	}{{"oneOf", " | "}, {"anyOf", " | "}, {"allOf", " & "}} {
		raw, exists := node[composition.key]
		if !exists {
			continue
		}
		items, ok := raw.([]any)
		if !ok || len(items) == 0 {
			return false
		}
		var group strings.Builder
		group.WriteString(composition.key)
		group.WriteByte('(')
		for index, item := range items {
			if index != 0 {
				group.WriteString(composition.separator)
			}
			if !renderCompactInteractiveSchema(&group, item, depth+1) {
				return false
			}
		}
		group.WriteByte(')')
		parts = append(parts, group.String())
	}
	if len(parts) == 0 {
		return false
	}
	out.WriteString(strings.Join(parts, " & "))
	return true
}

func compactInteractiveSchemaKeys(node map[string]any) bool {
	allowed := map[string]bool{
		"type": true, "const": true, "enum": true,
		"oneOf": true, "anyOf": true, "allOf": true,
		"properties": true, "required": true, "additionalProperties": true,
		"items": true, "minItems": true, "maxItems": true, "uniqueItems": true,
		"minLength": true, "maxLength": true, "pattern": true, "format": true,
		"minimum": true, "maximum": true, "exclusiveMinimum": true, "exclusiveMaximum": true, "multipleOf": true,
	}
	for key := range node {
		if !allowed[key] {
			return false
		}
	}
	return true
}

func compactInteractiveSchemaBase(node map[string]any, depth int) (string, bool) {
	parts := make([]string, 0, 3)
	typeName, _ := node["type"].(string)
	if typeName == "" {
		switch {
		case node["properties"] != nil:
			typeName = "object"
		case node["items"] != nil:
			typeName = "array"
		}
	}
	var typeContract string
	ok := true
	switch typeName {
	case "":
		if compactInteractiveHasScalarConstraints(node) {
			return "", false
		}
	case "object":
		typeContract, ok = compactInteractiveObjectSchema(node, depth)
	case "array":
		typeContract, ok = compactInteractiveArraySchema(node, depth)
	case "string":
		typeContract, ok = compactInteractiveScalarSchema("string", node, []string{"minLength", "maxLength", "pattern", "format"})
	case "integer":
		typeContract, ok = compactInteractiveScalarSchema("integer", node, []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"})
	case "number":
		typeContract, ok = compactInteractiveScalarSchema("number", node, []string{"minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf"})
	case "boolean", "null":
		typeContract, ok = typeName, true
	default:
		return "", false
	}
	if !ok {
		return "", false
	}
	if typeContract != "" {
		parts = append(parts, typeContract)
	}
	if value, exists := node["const"]; exists {
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", false
		}
		parts = append(parts, "const("+string(encoded)+")")
	}
	if raw, exists := node["enum"]; exists {
		values, ok := raw.([]any)
		if !ok || len(values) == 0 {
			return "", false
		}
		encoded := make([]string, 0, len(values))
		for _, value := range values {
			item, err := json.Marshal(value)
			if err != nil {
				return "", false
			}
			encoded = append(encoded, string(item))
		}
		parts = append(parts, "enum("+strings.Join(encoded, "|")+")")
	}
	return strings.Join(parts, " & "), true
}

func compactInteractiveHasScalarConstraints(node map[string]any) bool {
	for _, key := range []string{"minLength", "maxLength", "pattern", "format", "minimum", "maximum", "exclusiveMinimum", "exclusiveMaximum", "multipleOf", "minItems", "maxItems", "uniqueItems"} {
		if _, exists := node[key]; exists {
			return true
		}
	}
	return false
}

func compactInteractiveObjectSchema(node map[string]any, depth int) (string, bool) {
	properties := map[string]any{}
	if raw, exists := node["properties"]; exists {
		var ok bool
		properties, ok = raw.(map[string]any)
		if !ok {
			return "", false
		}
	}
	required := map[string]bool{}
	if raw, exists := node["required"]; exists {
		items, ok := raw.([]any)
		if !ok {
			return "", false
		}
		for _, item := range items {
			name, ok := item.(string)
			if !ok || name == "" {
				return "", false
			}
			required[name] = true
		}
	}
	for name := range required {
		if _, exists := properties[name]; !exists {
			return "", false
		}
	}
	keys := make([]string, 0, len(properties))
	for key := range properties {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var out strings.Builder
	out.WriteByte('{')
	for index, key := range keys {
		if index != 0 {
			out.WriteByte(',')
		}
		encoded, _ := json.Marshal(key)
		out.Write(encoded)
		if !required[key] {
			out.WriteByte('?')
		}
		out.WriteByte(':')
		if !renderCompactInteractiveSchema(&out, properties[key], depth+1) {
			return "", false
		}
	}
	if additional, exists := node["additionalProperties"]; exists {
		switch value := additional.(type) {
		case bool:
			if !value {
				out.WriteString(";no-extra")
			}
		case map[string]any:
			out.WriteString(";extra:")
			if !renderCompactInteractiveSchema(&out, value, depth+1) {
				return "", false
			}
		default:
			return "", false
		}
	}
	out.WriteByte('}')
	return out.String(), true
}

func compactInteractiveArraySchema(node map[string]any, depth int) (string, bool) {
	item, exists := node["items"]
	var out strings.Builder
	if exists {
		out.WriteByte('[')
		if !renderCompactInteractiveSchema(&out, item, depth+1) {
			return "", false
		}
		out.WriteByte(']')
	} else {
		out.WriteString("array")
	}
	constraints, ok := compactInteractiveConstraints(node, []string{"minItems", "maxItems", "uniqueItems"})
	if !ok {
		return "", false
	}
	out.WriteString(constraints)
	return out.String(), true
}

func compactInteractiveScalarSchema(name string, node map[string]any, keys []string) (string, bool) {
	constraints, ok := compactInteractiveConstraints(node, keys)
	if !ok {
		return "", false
	}
	return name + constraints, true
}

func compactInteractiveConstraints(node map[string]any, keys []string) (string, bool) {
	values := make([]string, 0, len(keys))
	for _, key := range keys {
		value, exists := node[key]
		if !exists {
			continue
		}
		encoded, err := json.Marshal(value)
		if err != nil {
			return "", false
		}
		short := map[string]string{
			"minLength": "min", "maxLength": "max", "minimum": "min", "maximum": "max",
			"exclusiveMinimum": ">", "exclusiveMaximum": "<", "multipleOf": "multiple",
			"minItems": "min", "maxItems": "max", "uniqueItems": "unique",
		}[key]
		if short == "" {
			short = key
		}
		values = append(values, short+"="+string(encoded))
	}
	if len(values) == 0 {
		return "", true
	}
	return "(" + strings.Join(values, ",") + ")", true
}
