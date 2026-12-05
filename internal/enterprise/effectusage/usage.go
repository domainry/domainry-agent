package effectusage

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
)

var ErrInvalid = errors.New("enterprise effect usage invalid")

type evidenceWire struct {
	Usage map[string]any `json:"usage"`
}

// FromMap converts provider-specific usage into the common Harness dimensions
// while retaining the exact immutable provider evidence. Unknown evidence keys
// stay cold and never become scheduling or budget facts implicitly.
func FromMap(contract string, values map[string]any) (*harness.EffectUsage, error) {
	return FromMapWithBase(contract, values, harness.EffectUsageSpec{})
}

// FromMapWithBase adds Enterprise-owned dimensions that cannot be trusted to
// provider usage maps. Provider counters may raise a base value (for example a
// Task provider Effect can contain several model calls), but cannot erase the
// server-observed minimum for the Effect that was actually executed.
func FromMapWithBase(contract string, values map[string]any, base harness.EffectUsageSpec) (*harness.EffectUsage, error) {
	if len(values) == 0 {
		usage, err := harness.NewEffectUsage(base)
		if err != nil {
			if base == (harness.EffectUsageSpec{}) {
				return nil, nil
			}
			return nil, errors.Join(ErrInvalid, err)
		}
		return &usage, nil
	}
	evidence, err := harness.FreezeInputSnapshot(strings.TrimSpace(contract), 1, evidenceWire{Usage: values})
	if err != nil {
		return nil, fmt.Errorf("%w: freeze evidence: %w", ErrInvalid, err)
	}
	spec := base
	spec.Evidence = &evidence
	if value, parseErr := aliasedInteger(values, [][]string{{"steps"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.Steps = max(spec.Steps, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"model_attempts"}, {"model_calls"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.ModelAttempts = max(spec.ModelAttempts, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"input_tokens"}, {"prompt_tokens"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.InputTokens = max(spec.InputTokens, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"output_tokens"}, {"completion_tokens"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.OutputTokens = max(spec.OutputTokens, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"cache_read_input_tokens"}, {"prompt_tokens_details", "cached_tokens"}, {"input_tokens_details", "cached_tokens"}, {"cached_tokens"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.CacheReadTokens = max(spec.CacheReadTokens, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"cache_creation_input_tokens"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.CacheWriteTokens = max(spec.CacheWriteTokens, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"cost_micros"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.CostMicros = max(spec.CostMicros, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"tool_calls"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.ToolCalls = max(spec.ToolCalls, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"cost_units"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.CostUnits = max(spec.CostUnits, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"duration_milliseconds"}, {"duration_ms"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.DurationMilliseconds = max(spec.DurationMilliseconds, value)
	}
	if value, parseErr := aliasedInteger(values, [][]string{{"delegated_cost_units"}}); parseErr != nil {
		return nil, parseErr
	} else {
		spec.DelegatedCostUnits = max(spec.DelegatedCostUnits, value)
	}
	usage, err := harness.NewEffectUsage(spec)
	if err != nil {
		return nil, errors.Join(ErrInvalid, err)
	}
	return &usage, nil
}

func DecodeMap(usage *harness.EffectUsage, contract string) (map[string]any, error) {
	if usage == nil || !usage.Valid() {
		return nil, ErrInvalid
	}
	evidence := usage.Evidence()
	if evidence == nil {
		return map[string]any{}, nil
	}
	if evidence.Contract() != strings.TrimSpace(contract) || evidence.Version() != 1 {
		return nil, ErrInvalid
	}
	var wire evidenceWire
	if err := json.Unmarshal(evidence.Payload(), &wire); err != nil {
		return nil, fmt.Errorf("%w: decode evidence: %w", ErrInvalid, err)
	}
	if len(wire.Usage) == 0 {
		return nil, ErrInvalid
	}
	return wire.Usage, nil
}

func aliasedInteger(values map[string]any, paths [][]string) (int64, error) {
	var selected int64
	found := false
	for _, path := range paths {
		value, exists := nestedValue(values, path)
		if !exists || value == nil {
			continue
		}
		parsed, err := nonNegativeInteger(value)
		if err != nil {
			return 0, fmt.Errorf("%w: field %s: %w", ErrInvalid, strings.Join(path, "."), err)
		}
		if found && selected != parsed {
			return 0, fmt.Errorf("%w: conflicting aliases for %s", ErrInvalid, strings.Join(paths[0], "."))
		}
		selected, found = parsed, true
	}
	return selected, nil
}

func nestedValue(values map[string]any, path []string) (any, bool) {
	var current any = values
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[key]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

func nonNegativeInteger(value any) (int64, error) {
	switch typed := value.(type) {
	case int:
		return checkedSigned(int64(typed))
	case int8:
		return checkedSigned(int64(typed))
	case int16:
		return checkedSigned(int64(typed))
	case int32:
		return checkedSigned(int64(typed))
	case int64:
		return checkedSigned(typed)
	case uint:
		return checkedUnsigned(uint64(typed))
	case uint8:
		return int64(typed), nil
	case uint16:
		return int64(typed), nil
	case uint32:
		return int64(typed), nil
	case uint64:
		return checkedUnsigned(typed)
	case float32:
		return checkedFloat(float64(typed))
	case float64:
		return checkedFloat(typed)
	case json.Number:
		parsed, err := typed.Int64()
		if err != nil {
			return 0, err
		}
		return checkedSigned(parsed)
	default:
		return 0, fmt.Errorf("unsupported numeric type %T", value)
	}
}

func checkedSigned(value int64) (int64, error) {
	if value < 0 {
		return 0, fmt.Errorf("negative value")
	}
	return value, nil
}

func checkedUnsigned(value uint64) (int64, error) {
	if value > math.MaxInt64 {
		return 0, fmt.Errorf("value exceeds int64")
	}
	return int64(value), nil
}

func checkedFloat(value float64) (int64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > math.MaxInt64 || math.Trunc(value) != value {
		return 0, fmt.Errorf("value is not a non-negative integer")
	}
	return int64(value), nil
}
