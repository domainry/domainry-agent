package execution

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	shared "github.com/domainry/domainry-tools-sdk/schema"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	maxContractSchemaBytes = 64 << 10
	maxContractSchemaDepth = 32
	maxContractSchemaNodes = 4096
	maxContractBranches    = 64
	maxContractValueBytes  = 1 << 20
	maxContractValueDepth  = 32
	maxContractValueKeys   = 4096
	maxContractArrayItems  = 1024
	opaqueContractKeyword  = "x-domainry-opaque"
)

var (
	ErrJSONContractInvalid = errors.New("JSON contract invalid")
	ErrJSONValueTooLarge   = errors.New("JSON value exceeds contract limits")
)

// JSONContract is an immutable, server-side JSON Schema contract. Callers get
// copies of canonical bytes and the digest; the compiled schema pointer never
// escapes, so a cache entry cannot be mutated by a later catalog evaluation.
type JSONContract struct {
	canonical []byte
	digest    string
	compiled  *jsonschema.Schema
	opaque    []opaqueValueContract
}

type opaqueValueContract struct {
	path                        []contractPathSegment
	maxBytes, maxDepth, maxKeys int
	maxItems                    int
}

type contractPathSegment struct {
	property string
	wildcard bool
}

type schemaContractMode uint8

const (
	strictSchemaContract schemaContractMode = iota
	handlerOutputSchemaContract
)

type opaqueValueBounds struct {
	MaxBytes int `json:"max_bytes"`
	MaxDepth int `json:"max_depth"`
	MaxKeys  int `json:"max_keys"`
	MaxItems int `json:"max_items"`
}

// CompileJSONContract compiles the shared restricted profile used for Tool
// input, Interaction, Terminal Result and other model-facing JSON contracts.
func CompileJSONContract(raw json.RawMessage) (*JSONContract, error) {
	return compileJSONContract(raw, strictSchemaContract, 0)
}

// CompileHandlerOutputJSONContract applies the same profile after explicitly
// bounding open values in a trusted Handler-owned output schema. Historical
// SDK output definitions use {"type":"object"} (and occasionally {}) to mean
// an opaque returned value; the frozen runtime contract makes that intent and
// its limits explicit instead of treating the entire Tool input as arbitrary.
func CompileHandlerOutputJSONContract(raw json.RawMessage, maxBytes int) (*JSONContract, error) {
	if maxBytes < 1 || maxBytes > maxContractValueBytes {
		return nil, fmt.Errorf("%w: invalid Handler output byte limit", ErrJSONContractInvalid)
	}
	return compileJSONContract(raw, handlerOutputSchemaContract, maxBytes)
}

// CanonicalJSONContract returns an owned canonical schema and digest without
// exposing the compiled validator. It is used to build semantic cache keys.
func CanonicalJSONContract(raw json.RawMessage) ([]byte, string, error) {
	canonical, _, err := prepareJSONContract(raw, strictSchemaContract, 0)
	if err != nil {
		return nil, "", err
	}
	digest := sha256.Sum256(canonical)
	return canonical, hex.EncodeToString(digest[:]), nil
}

func CanonicalHandlerOutputJSONContract(raw json.RawMessage, maxBytes int) ([]byte, string, error) {
	if maxBytes < 1 || maxBytes > maxContractValueBytes {
		return nil, "", fmt.Errorf("%w: invalid Handler output byte limit", ErrJSONContractInvalid)
	}
	canonical, _, err := prepareJSONContract(raw, handlerOutputSchemaContract, maxBytes)
	if err != nil {
		return nil, "", err
	}
	digest := sha256.Sum256(canonical)
	return canonical, hex.EncodeToString(digest[:]), nil
}

func (c *JSONContract) CanonicalSchema() json.RawMessage {
	if c == nil {
		return nil
	}
	return append(json.RawMessage(nil), c.canonical...)
}

func (c *JSONContract) Digest() string {
	if c == nil {
		return ""
	}
	return c.digest
}

func (c *JSONContract) HasOpaqueValues() bool {
	return c != nil && len(c.opaque) > 0
}

// Validate performs bounded JSON decoding before schema validation. This
// rejects oversized/deep values even when a schema keyword alone would allow
// them, and applies tighter limits at every explicitly opaque value boundary.
func (c *JSONContract) Validate(raw []byte, maxBytes int) error {
	if c == nil || c.compiled == nil {
		return fmt.Errorf("%w: missing compiled schema", ErrJSONContractInvalid)
	}
	if maxBytes <= 0 || maxBytes > maxContractValueBytes {
		maxBytes = maxContractValueBytes
	}
	if len(raw) == 0 || len(raw) > maxBytes {
		return ErrJSONValueTooLarge
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if err = validateBoundedJSONValue(value, maxContractValueDepth, maxContractValueKeys, maxContractArrayItems); err != nil {
		return err
	}
	for _, opaque := range c.opaque {
		values := valuesAtContractPath(value, opaque.path)
		for _, candidate := range values {
			encoded, marshalErr := json.Marshal(candidate)
			if marshalErr != nil {
				return fmt.Errorf("encode opaque JSON value: %w", marshalErr)
			}
			if len(encoded) > opaque.maxBytes {
				return ErrJSONValueTooLarge
			}
			if valueErr := validateBoundedJSONValue(candidate, opaque.maxDepth, opaque.maxKeys, opaque.maxItems); valueErr != nil {
				return valueErr
			}
		}
	}
	return c.compiled.Validate(value)
}

// CompileSchema remains the legacy general-purpose adapter for non-Harness
// schemas. Security-sensitive Tool/Interaction/Terminal paths must use
// JSONContract explicitly so they cannot accidentally opt out of the profile.
func CompileSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	return shared.CompileSchema(raw)
}

func ValidateJSON(schema *jsonschema.Schema, raw []byte) error {
	if len(raw) == 0 || len(raw) > maxContractValueBytes {
		return ErrJSONValueTooLarge
	}
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	if err = validateBoundedJSONValue(value, maxContractValueDepth, maxContractValueKeys, maxContractArrayItems); err != nil {
		return err
	}
	if schema == nil {
		return fmt.Errorf("%w: missing compiled schema", ErrJSONContractInvalid)
	}
	return schema.Validate(value)
}

func compileJSONContract(raw json.RawMessage, mode schemaContractMode, outputBytes int) (*JSONContract, error) {
	canonical, opaque, err := prepareJSONContract(raw, mode, outputBytes)
	if err != nil {
		return nil, err
	}
	compiled, err := shared.CompileSchema(canonical)
	if err != nil {
		return nil, fmt.Errorf("%w: compile canonical schema: %w", ErrJSONContractInvalid, err)
	}
	digest := sha256.Sum256(canonical)
	return &JSONContract{
		canonical: append([]byte(nil), canonical...),
		digest:    hex.EncodeToString(digest[:]),
		compiled:  compiled,
		opaque:    append([]opaqueValueContract(nil), opaque...),
	}, nil
}

func prepareJSONContract(raw json.RawMessage, mode schemaContractMode, outputBytes int) ([]byte, []opaqueValueContract, error) {
	if len(raw) == 0 || len(raw) > maxContractSchemaBytes {
		return nil, nil, fmt.Errorf("%w: invalid schema size", ErrJSONContractInvalid)
	}
	decoded, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, nil, fmt.Errorf("%w: decode schema: %w", ErrJSONContractInvalid, err)
	}
	root, ok := decoded.(map[string]any)
	if !ok {
		return nil, nil, fmt.Errorf("%w: schema root must be an object", ErrJSONContractInvalid)
	}
	state := schemaProfileState{root: root, mode: mode, outputBytes: outputBytes}
	normalized, err := state.normalize(root, 0)
	if err != nil {
		return nil, nil, err
	}
	root = normalized.(map[string]any)
	state.root = root
	if err = state.validateReferenceGraph(root, nil); err != nil {
		return nil, nil, err
	}
	canonical, err := json.Marshal(root)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: encode canonical schema: %w", ErrJSONContractInvalid, err)
	}
	collector := opaqueContractCollector{root: root}
	if err = collector.collect(root, nil, nil, 0); err != nil {
		return nil, nil, err
	}
	if mode == strictSchemaContract {
		for _, opaque := range collector.values {
			if len(opaque.path) == 0 {
				return nil, nil, fmt.Errorf("%w: the whole input/result cannot be opaque", ErrJSONContractInvalid)
			}
		}
	}
	return canonical, collector.values, nil
}

type schemaProfileState struct {
	root        map[string]any
	mode        schemaContractMode
	outputBytes int
	nodes       int
	branches    int
}

func (s *schemaProfileState) normalize(value any, depth int) (any, error) {
	if depth > maxContractSchemaDepth {
		return nil, fmt.Errorf("%w: schema exceeds depth %d", ErrJSONContractInvalid, maxContractSchemaDepth)
	}
	s.nodes++
	if s.nodes > maxContractSchemaNodes {
		return nil, fmt.Errorf("%w: schema exceeds %d nodes", ErrJSONContractInvalid, maxContractSchemaNodes)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: boolean and non-object schemas are not supported", ErrJSONContractInvalid)
	}
	if len(object) == 0 {
		if s.mode != handlerOutputSchemaContract {
			return nil, fmt.Errorf("%w: empty schema", ErrJSONContractInvalid)
		}
		return explicitOpaqueSchema(s.outputBytes, false), nil
	}
	if raw, exists := object["$dynamicRef"]; exists && raw != nil {
		return nil, fmt.Errorf("%w: dynamic references are not supported", ErrJSONContractInvalid)
	}
	if raw, exists := object["$recursiveRef"]; exists && raw != nil {
		return nil, fmt.Errorf("%w: recursive references are not supported", ErrJSONContractInvalid)
	}
	if raw, exists := object["$ref"]; exists {
		reference, valid := raw.(string)
		if !valid || !strings.HasPrefix(reference, "#/") {
			return nil, fmt.Errorf("%w: only local JSON Pointer references are supported", ErrJSONContractInvalid)
		}
	}
	if rawType, exists := object["type"]; exists {
		if err := validateContractTypes(rawType); err != nil {
			return nil, err
		}
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		rawBranches, exists := object[keyword]
		if !exists {
			continue
		}
		branches, valid := rawBranches.([]any)
		if !valid || len(branches) == 0 {
			return nil, fmt.Errorf("%w: %s requires branches", ErrJSONContractInvalid, keyword)
		}
		s.branches += len(branches)
		if s.branches > maxContractBranches {
			return nil, fmt.Errorf("%w: schema exceeds %d union branches", ErrJSONContractInvalid, maxContractBranches)
		}
		for index := range branches {
			normalized, err := s.normalize(branches[index], depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s[%d]: %w", keyword, index, err)
			}
			branches[index] = normalized
		}
	}
	for _, keyword := range []string{"not", "if", "then", "else", "contains", "propertyNames", "unevaluatedProperties"} {
		child, exists := object[keyword]
		if !exists {
			continue
		}
		if boolean, isBoolean := child.(bool); isBoolean {
			if keyword == "unevaluatedProperties" && !boolean {
				continue
			}
			return nil, fmt.Errorf("%w: boolean subschema at %s is not supported", ErrJSONContractInvalid, keyword)
		}
		normalized, err := s.normalize(child, depth+1)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", keyword, err)
		}
		object[keyword] = normalized
	}
	if child, exists := object["items"]; exists {
		normalized, err := s.normalize(child, depth+1)
		if err != nil {
			return nil, fmt.Errorf("items: %w", err)
		}
		object["items"] = normalized
	}
	for _, keyword := range []string{"properties", "patternProperties", "$defs", "dependentSchemas"} {
		rawChildren, exists := object[keyword]
		if !exists {
			continue
		}
		children, valid := rawChildren.(map[string]any)
		if !valid {
			return nil, fmt.Errorf("%w: %s must be an object", ErrJSONContractInvalid, keyword)
		}
		for key, child := range children {
			normalized, err := s.normalize(child, depth+1)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", keyword, key, err)
			}
			children[key] = normalized
		}
	}
	objectType := contractTypeContains(object["type"], "object")
	if objectType {
		additional, exists := object["additionalProperties"]
		properties, _ := object["properties"].(map[string]any)
		if rawRequired, hasRequired := object["required"]; hasRequired {
			required, valid := rawRequired.([]any)
			if !valid {
				return nil, fmt.Errorf("%w: required must be an array", ErrJSONContractInvalid)
			}
			seen := make(map[string]struct{}, len(required))
			for _, rawName := range required {
				name, valid := rawName.(string)
				if !valid || name == "" || properties[name] == nil {
					return nil, fmt.Errorf("%w: required property is not declared", ErrJSONContractInvalid)
				}
				if _, duplicate := seen[name]; duplicate {
					return nil, fmt.Errorf("%w: required property is duplicated", ErrJSONContractInvalid)
				}
				seen[name] = struct{}{}
			}
		}
		if !exists && s.mode == handlerOutputSchemaContract && len(properties) == 0 {
			return explicitOpaqueSchema(s.outputBytes, true), nil
		}
		if !exists {
			object["additionalProperties"] = false
		} else if allowed, boolean := additional.(bool); boolean {
			if allowed {
				if _, err := parseOpaqueBounds(object[opaqueContractKeyword]); err != nil {
					return nil, err
				}
			}
		} else {
			normalized, err := s.normalize(additional, depth+1)
			if err != nil {
				return nil, fmt.Errorf("additionalProperties: %w", err)
			}
			object["additionalProperties"] = normalized
		}
	}
	if rawOpaque, exists := object[opaqueContractKeyword]; exists {
		if _, err := parseOpaqueBounds(rawOpaque); err != nil {
			return nil, err
		}
		if objectType {
			if allowed, _ := object["additionalProperties"].(bool); !allowed {
				return nil, fmt.Errorf("%w: opaque object must allow its bounded properties", ErrJSONContractInvalid)
			}
		}
	}
	return object, nil
}

func validateContractTypes(raw any) error {
	validType := func(value string) bool {
		switch value {
		case "null", "boolean", "object", "array", "number", "integer", "string":
			return true
		default:
			return false
		}
	}
	switch value := raw.(type) {
	case string:
		if value == "any" || !validType(value) {
			return fmt.Errorf("%w: unsupported type %q", ErrJSONContractInvalid, value)
		}
	case []any:
		if len(value) == 0 || len(value) > 4 {
			return fmt.Errorf("%w: type union is invalid", ErrJSONContractInvalid)
		}
		seen := make(map[string]struct{}, len(value))
		for _, rawType := range value {
			typeName, ok := rawType.(string)
			if !ok || typeName == "any" || !validType(typeName) {
				return fmt.Errorf("%w: type union contains an unsupported type", ErrJSONContractInvalid)
			}
			if _, duplicate := seen[typeName]; duplicate {
				return fmt.Errorf("%w: type union contains a duplicate", ErrJSONContractInvalid)
			}
			seen[typeName] = struct{}{}
		}
	default:
		return fmt.Errorf("%w: type must be a string or bounded union", ErrJSONContractInvalid)
	}
	return nil
}

func contractTypeContains(raw any, expected string) bool {
	if value, ok := raw.(string); ok {
		return value == expected
	}
	values, _ := raw.([]any)
	for _, value := range values {
		if value == expected {
			return true
		}
	}
	return false
}

func explicitOpaqueSchema(maxBytes int, objectOnly bool) map[string]any {
	value := map[string]any{
		opaqueContractKeyword: map[string]any{
			"max_bytes": maxBytes,
			"max_depth": min(16, maxContractValueDepth),
			"max_keys":  min(512, maxContractValueKeys),
			"max_items": min(1024, maxContractArrayItems),
		},
	}
	if objectOnly {
		value["type"] = "object"
		value["additionalProperties"] = true
	}
	return value
}

func parseOpaqueBounds(raw any) (opaqueValueBounds, error) {
	object, ok := raw.(map[string]any)
	if !ok || len(object) != 4 {
		return opaqueValueBounds{}, fmt.Errorf("%w: opaque value requires max_bytes, max_depth, max_keys and max_items", ErrJSONContractInvalid)
	}
	read := func(key string, maximum int) (int, bool) {
		value, exists := object[key]
		if !exists {
			return 0, false
		}
		switch number := value.(type) {
		case json.Number:
			parsed, err := strconv.Atoi(string(number))
			return parsed, err == nil && parsed >= 1 && parsed <= maximum
		case float64:
			parsed := int(number)
			return parsed, number == float64(parsed) && parsed >= 1 && parsed <= maximum
		case int:
			return number, number >= 1 && number <= maximum
		default:
			return 0, false
		}
	}
	bounds := opaqueValueBounds{}
	var valid bool
	if bounds.MaxBytes, valid = read("max_bytes", maxContractValueBytes); !valid {
		return opaqueValueBounds{}, fmt.Errorf("%w: invalid opaque max_bytes", ErrJSONContractInvalid)
	}
	if bounds.MaxDepth, valid = read("max_depth", maxContractValueDepth); !valid {
		return opaqueValueBounds{}, fmt.Errorf("%w: invalid opaque max_depth", ErrJSONContractInvalid)
	}
	if bounds.MaxKeys, valid = read("max_keys", maxContractValueKeys); !valid {
		return opaqueValueBounds{}, fmt.Errorf("%w: invalid opaque max_keys", ErrJSONContractInvalid)
	}
	if bounds.MaxItems, valid = read("max_items", maxContractArrayItems); !valid {
		return opaqueValueBounds{}, fmt.Errorf("%w: invalid opaque max_items", ErrJSONContractInvalid)
	}
	return bounds, nil
}

func (s *schemaProfileState) validateReferenceGraph(schema map[string]any, stack []string) error {
	return walkSchemaReferences(schema, s.root, stack, 0)
}

func walkSchemaReferences(schema map[string]any, root map[string]any, stack []string, depth int) error {
	if depth > maxContractSchemaDepth {
		return fmt.Errorf("%w: reference graph exceeds depth %d", ErrJSONContractInvalid, maxContractSchemaDepth)
	}
	if raw, exists := schema["$ref"]; exists {
		reference := raw.(string)
		for _, active := range stack {
			if active == reference {
				// Instance validation has a profile-wide depth bound, so a local
				// recursive value graph remains finite even when the schema reuses
				// the same definition. Only recursion without that runtime bound
				// would be unbounded.
				return nil
			}
		}
		target, err := resolveLocalSchemaReference(root, reference)
		if err != nil {
			return err
		}
		return walkSchemaReferences(target, root, append(stack, reference), depth+1)
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		branches, _ := schema[keyword].([]any)
		for _, branch := range branches {
			if err := walkSchemaReferences(branch.(map[string]any), root, stack, depth+1); err != nil {
				return err
			}
		}
	}
	for _, keyword := range []string{"not", "if", "then", "else", "contains", "propertyNames", "items"} {
		if child, ok := schema[keyword].(map[string]any); ok {
			if err := walkSchemaReferences(child, root, stack, depth+1); err != nil {
				return err
			}
		}
	}
	for _, keyword := range []string{"properties", "patternProperties", "dependentSchemas"} {
		children, _ := schema[keyword].(map[string]any)
		for _, child := range children {
			if err := walkSchemaReferences(child.(map[string]any), root, stack, depth+1); err != nil {
				return err
			}
		}
	}
	if child, ok := schema["additionalProperties"].(map[string]any); ok {
		return walkSchemaReferences(child, root, stack, depth+1)
	}
	return nil
}

func resolveLocalSchemaReference(root map[string]any, reference string) (map[string]any, error) {
	if !strings.HasPrefix(reference, "#/") {
		return nil, fmt.Errorf("%w: unsupported reference %q", ErrJSONContractInvalid, reference)
	}
	var current any = root
	for _, encoded := range strings.Split(strings.TrimPrefix(reference, "#/"), "/") {
		part := strings.ReplaceAll(strings.ReplaceAll(encoded, "~1", "/"), "~0", "~")
		object, ok := current.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: reference %q does not resolve to a schema", ErrJSONContractInvalid, reference)
		}
		current, ok = object[part]
		if !ok {
			return nil, fmt.Errorf("%w: reference %q is missing", ErrJSONContractInvalid, reference)
		}
	}
	target, ok := current.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: reference %q does not resolve to an object schema", ErrJSONContractInvalid, reference)
	}
	return target, nil
}

type opaqueContractCollector struct {
	root   map[string]any
	values []opaqueValueContract
}

func (c *opaqueContractCollector) collect(schema map[string]any, path []contractPathSegment, refs []string, depth int) error {
	if depth > maxContractSchemaDepth {
		return fmt.Errorf("%w: opaque contract graph exceeds maximum depth", ErrJSONContractInvalid)
	}
	if raw, exists := schema["$ref"]; exists {
		reference := raw.(string)
		for _, active := range refs {
			if active == reference {
				return nil
			}
		}
		target, err := resolveLocalSchemaReference(c.root, reference)
		if err != nil {
			return err
		}
		return c.collect(target, path, append(refs, reference), depth+1)
	}
	if raw, exists := schema[opaqueContractKeyword]; exists {
		bounds, err := parseOpaqueBounds(raw)
		if err != nil {
			return err
		}
		copiedPath := append([]contractPathSegment(nil), path...)
		c.values = append(c.values, opaqueValueContract{path: copiedPath, maxBytes: bounds.MaxBytes, maxDepth: bounds.MaxDepth, maxKeys: bounds.MaxKeys, maxItems: bounds.MaxItems})
	}
	properties, _ := schema["properties"].(map[string]any)
	for name, child := range properties {
		next := append(append([]contractPathSegment(nil), path...), contractPathSegment{property: name})
		if err := c.collect(child.(map[string]any), next, refs, depth+1); err != nil {
			return err
		}
	}
	if child, ok := schema["items"].(map[string]any); ok {
		next := append(append([]contractPathSegment(nil), path...), contractPathSegment{wildcard: true})
		if err := c.collect(child, next, refs, depth+1); err != nil {
			return err
		}
	}
	for _, keyword := range []string{"allOf", "anyOf", "oneOf"} {
		branches, _ := schema[keyword].([]any)
		for _, branch := range branches {
			if err := c.collect(branch.(map[string]any), path, refs, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

func valuesAtContractPath(root any, path []contractPathSegment) []any {
	current := []any{root}
	for _, segment := range path {
		next := make([]any, 0, len(current))
		for _, value := range current {
			if segment.wildcard {
				if values, ok := value.([]any); ok {
					next = append(next, values...)
				}
				continue
			}
			if object, ok := value.(map[string]any); ok {
				if child, exists := object[segment.property]; exists {
					next = append(next, child)
				}
			}
		}
		current = next
	}
	return current
}

func validateBoundedJSONValue(value any, maxDepth, maxKeys, maxItems int) error {
	keys, items := 0, 0
	var walk func(any, int) error
	walk = func(current any, depth int) error {
		if depth > maxDepth {
			return ErrJSONValueTooLarge
		}
		switch typed := current.(type) {
		case map[string]any:
			keys += len(typed)
			if keys > maxKeys {
				return ErrJSONValueTooLarge
			}
			for _, child := range typed {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		case []any:
			items += len(typed)
			if len(typed) > maxItems || items > maxItems {
				return ErrJSONValueTooLarge
			}
			for _, child := range typed {
				if err := walk(child, depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(value, 0)
}
