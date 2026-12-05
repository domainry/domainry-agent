package execution

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func ValidateCompletionRules(brief sdk.ConversationTaskBrief) error {
	if len(brief.VerificationRules) > len(brief.CompletionConditions) {
		return fmt.Errorf("completion_rules_invalid")
	}
	seen := map[int]bool{}
	for _, rule := range brief.VerificationRules {
		if rule.Condition < 0 || rule.Condition >= len(brief.CompletionConditions) || seen[rule.Condition] {
			return fmt.Errorf("completion_rules_invalid")
		}
		seen[rule.Condition] = true
		switch rule.Kind {
		case "data":
			if len(rule.Schema) == 0 || rule.Tool != "" || len(rule.ArgumentsSchema) != 0 || len(rule.ResultSchema) != 0 || rule.MinReceipts != 0 || rule.Completion != "" {
				return fmt.Errorf("completion_rules_invalid")
			}
			if err := validateCompletionDataModelSchema(rule.Schema); err != nil {
				return fmt.Errorf("completion_rules_invalid: %w", err)
			}
		case "receipt":
			if !regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`).MatchString(rule.Tool) || len(rule.Schema) != 0 || rule.MinReceipts < 0 || rule.MinReceipts > 16 || rule.Completion != "" && rule.Completion != "completed" && rule.Completion != "accepted" {
				return fmt.Errorf("completion_rules_invalid")
			}
		default:
			return fmt.Errorf("completion_rules_invalid")
		}
		for _, raw := range []json.RawMessage{rule.Schema, rule.ArgumentsSchema, rule.ResultSchema} {
			if len(raw) == 0 {
				continue
			}
			if len(raw) > 8192 {
				return fmt.Errorf("completion_rules_invalid")
			}
			if _, err := CompileSchema(raw); err != nil {
				return fmt.Errorf("completion_rules_invalid: %w", err)
			}
		}
	}
	return nil
}

// validateCompletionDataModelSchema rejects schemas that the verifier could
// evaluate but that do not give a model a concrete value shape. Completion
// data is embedded inside a tool definition, so references are also forbidden:
// a local reference would otherwise resolve against the outer tool schema.
func validateCompletionDataModelSchema(raw json.RawMessage) error {
	var schema any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&schema); err != nil {
		return fmt.Errorf("completion_data_schema_invalid: %w", err)
	}
	if err := validateConcreteModelSchema(schema); err != nil {
		return fmt.Errorf("completion_data_schema_invalid: %w", err)
	}
	return nil
}

func validateConcreteModelSchema(schema any) error {
	object, ok := schema.(map[string]any)
	if !ok || len(object) == 0 {
		return fmt.Errorf("schema must be a non-empty object")
	}
	if _, exists := object["$ref"]; exists {
		return fmt.Errorf("schema references are not supported")
	}
	if _, exists := object["$dynamicRef"]; exists {
		return fmt.Errorf("dynamic schema references are not supported")
	}
	concrete := false
	if _, exists := object["const"]; exists {
		concrete = true
	}
	if enum, exists := object["enum"]; exists {
		values, valid := enum.([]any)
		if !valid || len(values) == 0 {
			return fmt.Errorf("enum must contain values")
		}
		concrete = true
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		branches, exists := object[keyword]
		if !exists {
			continue
		}
		values, valid := branches.([]any)
		if !valid || len(values) == 0 {
			return fmt.Errorf("%s must contain schemas", keyword)
		}
		for _, branch := range values {
			if err := validateConcreteModelSchema(branch); err != nil {
				return err
			}
		}
		concrete = true
	}
	if rawType, exists := object["type"]; exists {
		typeName, valid := rawType.(string)
		if !valid {
			return fmt.Errorf("type must name one JSON type")
		}
		switch typeName {
		case "null", "boolean", "number", "integer", "string":
		case "array":
			items, exists := object["items"]
			if !exists {
				return fmt.Errorf("array items schema is required")
			}
			if err := validateConcreteModelSchema(items); err != nil {
				return err
			}
		case "object":
			properties, hasProperties := object["properties"]
			var fields map[string]any
			if hasProperties {
				var valid bool
				fields, valid = properties.(map[string]any)
				if !valid {
					return fmt.Errorf("object properties must be schemas")
				}
				for _, field := range fields {
					if err := validateConcreteModelSchema(field); err != nil {
						return err
					}
				}
			}
			additional, hasAdditional := object["additionalProperties"]
			if hasAdditional {
				switch value := additional.(type) {
				case bool:
					if value {
						return fmt.Errorf("untyped additional properties are not supported")
					}
				case map[string]any:
					if err := validateConcreteModelSchema(value); err != nil {
						return err
					}
				default:
					return fmt.Errorf("additional properties must be false or a schema")
				}
			}
			if required, exists := object["required"]; exists {
				names, valid := required.([]any)
				if !valid {
					return fmt.Errorf("required must contain property names")
				}
				for _, value := range names {
					name, valid := value.(string)
					if !valid || fields[name] == nil {
						return fmt.Errorf("required property must have a concrete schema")
					}
				}
			}
			if len(fields) == 0 && !hasAdditional {
				return fmt.Errorf("object must declare properties")
			}
		default:
			return fmt.Errorf("unsupported JSON type %q", typeName)
		}
		concrete = true
	}
	if !concrete {
		return fmt.Errorf("schema does not declare a JSON type")
	}
	return nil
}

// TaskCompletionDataSchema returns the single model-facing data contract that
// is equivalent to every program data rule on the task. EvaluateCompletion
// applies each rule to the same submitted value, so multiple rules compose as
// allOf. No data rule means completion_submit must not expose a data member.
func TaskCompletionDataSchema(brief sdk.ConversationTaskBrief) (json.RawMessage, error) {
	if err := ValidateCompletionRules(brief); err != nil {
		return nil, err
	}
	schemas := make([]json.RawMessage, 0, len(brief.VerificationRules))
	for _, rule := range brief.VerificationRules {
		if rule.Kind == "data" {
			schemas = append(schemas, append(json.RawMessage(nil), rule.Schema...))
		}
	}
	switch len(schemas) {
	case 0:
		return nil, nil
	}
	if schema, ok, err := closedCompletionObjectSchema(schemas); err != nil {
		return nil, fmt.Errorf("completion_rules_invalid: %w", err)
	} else if ok {
		return schema, nil
	}
	closed := make([]any, 0, len(schemas))
	for _, raw := range schemas {
		var schema any
		if err := json.Unmarshal(raw, &schema); err != nil {
			return nil, fmt.Errorf("completion_rules_invalid: %w", err)
		}
		closeModelObjects(schema)
		closed = append(closed, schema)
	}
	if len(closed) == 1 {
		return json.Marshal(closed[0])
	}
	return json.Marshal(map[string]any{"allOf": closed})
}

// closedCompletionObjectSchema merges partial object verification rules into
// one closed model-facing value. Each program rule still verifies the original
// delivery independently; the model contract permits only the union of fields
// those rules actually describe.
func closedCompletionObjectSchema(schemas []json.RawMessage) (json.RawMessage, bool, error) {
	clauses := make([]any, 0, len(schemas))
	properties := map[string]any{}
	required := []string{}
	requiredSet := map[string]bool{}
	for _, raw := range schemas {
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			return nil, false, err
		}
		if schema["type"] != "object" {
			return nil, false, nil
		}
		for _, unsupported := range []string{"anyOf", "oneOf", "if", "then", "else", "patternProperties", "dependentSchemas"} {
			if _, exists := schema[unsupported]; exists {
				return nil, false, nil
			}
		}
		additional, hasAdditional := schema["additionalProperties"]
		if hasAdditional && additional != false {
			return nil, false, nil
		}
		if len(schemas) > 1 && hasAdditional {
			return nil, false, fmt.Errorf("multiple data rules must be partial object schemas")
		}
		fields, ok := schema["properties"].(map[string]any)
		if !ok {
			return nil, false, nil
		}
		for key, field := range fields {
			closeModelObjects(field)
			if existing, exists := properties[key]; exists {
				properties[key] = map[string]any{"allOf": []any{existing, field}}
			} else {
				properties[key] = field
			}
		}
		if names, ok := schema["required"].([]any); ok {
			for _, value := range names {
				name, valid := value.(string)
				if valid && !requiredSet[name] {
					requiredSet[name] = true
					required = append(required, name)
				}
			}
		}
		// Field schemas and required names are already merged into the closed
		// root above. Keeping another partial object shape in allOf would make
		// the restricted profile close each branch independently, causing one
		// rule to reject fields declared by another rule. Preserve only the
		// remaining cross-field/object constraints in the branch.
		delete(schema, "type")
		delete(schema, "properties")
		delete(schema, "required")
		delete(schema, "additionalProperties")
		if len(schema) > 0 {
			clauses = append(clauses, schema)
		}
	}
	result := map[string]any{"type": "object", "properties": properties, "additionalProperties": false}
	if len(clauses) > 0 {
		result["allOf"] = clauses
	}
	if len(required) > 0 {
		result["required"] = required
	}
	raw, err := json.Marshal(result)
	return raw, true, err
}

func closeModelObjects(schema any) {
	object, ok := schema.(map[string]any)
	if !ok {
		return
	}
	if properties, ok := object["properties"].(map[string]any); ok {
		for _, field := range properties {
			closeModelObjects(field)
		}
		if object["type"] == "object" {
			if _, exists := object["additionalProperties"]; !exists {
				object["additionalProperties"] = false
			}
		}
	}
	if items, exists := object["items"]; exists {
		closeModelObjects(items)
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		if branches, ok := object[keyword].([]any); ok {
			for _, branch := range branches {
				closeModelObjects(branch)
			}
		}
	}
}

func ValidateConditionAssessments(brief sdk.ConversationTaskBrief, entries []sdk.ConversationConditionAssessment) error {
	if len(entries) > len(brief.CompletionConditions) {
		return fmt.Errorf("completion_assessment_invalid")
	}
	seen := map[int]bool{}
	for _, entry := range entries {
		if entry.Condition < 0 || entry.Condition >= len(brief.CompletionConditions) || seen[entry.Condition] || entry.Verdict != "met" && entry.Verdict != "unmet" && entry.Verdict != "unknown" || !utf8.ValidString(entry.Basis) || strings.ContainsRune(entry.Basis, 0) || len(entry.Basis) > 4096 || entry.Verdict != "unknown" && strings.TrimSpace(entry.Basis) == "" || len(entry.Receipts) > 16 {
			return fmt.Errorf("completion_assessment_invalid")
		}
		seen[entry.Condition] = true
		refs := map[sdk.ConversationResultReference]bool{}
		for _, ref := range entry.Receipts {
			if ref.ConversationID == "" || ref.RunID == "" || ref.CallID == "" || ref.Step < 0 || ref.Step > 255 || len(ref.SHA256) != 64 || refs[ref] {
				return fmt.Errorf("completion_evidence_invalid")
			}
			refs[ref] = true
		}
	}
	return nil
}

// ReceiptLookup supplies server-read, currently authorized immutable receipts.
// Missing/changed references are errors; unknown outcomes remain unknown.
type ReceiptLookup func(sdk.ConversationResultReference) (persistence.ConversationToolExecution, error)

func EvaluateCompletion(brief sdk.ConversationTaskBrief, delivery sdk.ConversationDelegationDelivery, review *sdk.ConversationDeliveryReview, method string, lookup ReceiptLookup) ([]sdk.ConversationCompletionCheck, bool, error) {
	if err := ValidateCompletionRules(brief); err != nil {
		return nil, false, err
	}
	if err := ValidateConditionAssessments(brief, delivery.Conditions); err != nil {
		return nil, false, err
	}
	if review != nil {
		if err := ValidateConditionAssessments(brief, review.Conditions); err != nil {
			return nil, false, err
		}
	}
	claims, judgments := map[int]sdk.ConversationConditionAssessment{}, map[int]sdk.ConversationConditionAssessment{}
	for _, entry := range delivery.Conditions {
		claims[entry.Condition] = entry
	}
	if review != nil {
		for _, entry := range review.Conditions {
			judgments[entry.Condition] = entry
		}
	}
	rules := map[int]sdk.ConversationCompletionRule{}
	for _, rule := range brief.VerificationRules {
		rules[rule.Condition] = rule
	}
	checks := []sdk.ConversationCompletionCheck{}
	ready := len(brief.CompletionConditions) > 0 && len(delivery.Unresolved) == 0
	validate := func(raw json.RawMessage, value json.RawMessage) bool {
		if len(raw) == 0 {
			return true
		}
		schema, err := CompileSchema(raw)
		return err == nil && ValidateJSON(schema, value) == nil
	}
	for i, requirement := range brief.CompletionConditions {
		entry, supplied := claims[i]
		check := sdk.ConversationCompletionCheck{Condition: i, Requirement: requirement, Verdict: "unknown", Method: "pending", Basis: "等待逐项核对"}
		if judgment, ok := judgments[i]; ok {
			entry, supplied = judgment, true
		}
		if supplied {
			check.Basis, check.Receipts = entry.Basis, entry.Receipts
		}
		records := []persistence.ConversationToolExecution{}
		for _, ref := range check.Receipts {
			record, err := lookup(ref)
			if err != nil {
				return nil, false, err
			}
			records = append(records, record)
		}
		if rule, ok := rules[i]; ok {
			check.Method = "program"
			switch rule.Kind {
			case "data":
				check.Verdict, check.Basis = "unmet", "交付数据不符合该项约定检查"
				if len(delivery.Data) > 0 && validate(rule.Schema, delivery.Data) {
					check.Verdict, check.Basis = "met", "交付数据通过该项约定检查；实际业务事实以证据核对为准"
				}
			case "receipt":
				check.Verdict, check.Basis = "met", "原操作回执及参数／结果符合该项约定"
				if len(records) < max(1, rule.MinReceipts) {
					check.Verdict, check.Basis = "unknown", "尚未提供足够的原操作回执"
				}
				origins := map[string]bool{}
				for _, record := range records {
					// Reused copies cannot count as separate business effects.
					key := record.IdempotencyKey
					if key == "" {
						return nil, false, fmt.Errorf("completion_evidence_invalid")
					}
					if origins[key] {
						check.Verdict, check.Basis = "unmet", "同一原操作的回执不能重复计数"
						break
					}
					origins[key] = true
					if record.Call.Name != rule.Tool || !validate(rule.ArgumentsSchema, json.RawMessage(record.Call.Arguments)) {
						check.Verdict, check.Basis = "unmet", "原操作工具或参数与约定不符"
						break
					}
					if record.State != "completed" || record.Result == nil || record.Result.Status == "uncertain" {
						if check.Verdict != "unmet" {
							check.Verdict, check.Basis = "unknown", "原操作结果尚未明确"
						}
						continue
					}
					if record.Result.Status != "completed" || record.Result.Completion == "accepted" && rule.Completion != "accepted" || !validate(rule.ResultSchema, record.Result.Content) {
						check.Verdict, check.Basis = "unmet", "原回执尚未达到约定的完成状态或结果"
						break
					}
				}
			}
		} else if supplied {
			check.Verdict = entry.Verdict
			check.Method = "recipient"
			if _, reviewed := judgments[i]; reviewed {
				check.Method = method
			}
		}
		if check.Verdict != "met" || check.Method == "recipient" || check.Method == "pending" {
			ready = false
		}
		checks = append(checks, check)
	}
	return checks, ready, nil
}
