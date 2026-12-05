package harness

import (
	"encoding/json"
	"errors"
	"fmt"
)

var ErrEffectUsageInvalid = errors.New("effect usage invalid")

// EffectUsageSpec contains the provider-neutral dimensions used by budget,
// scheduling and observability. Evidence retains the provider's immutable
// usage payload for product read models; it is not the query/CAS source.
type EffectUsageSpec struct {
	Steps                int64
	ModelAttempts        int64
	InputTokens          int64
	OutputTokens         int64
	CacheReadTokens      int64
	CacheWriteTokens     int64
	CostMicros           int64
	ToolCalls            int64
	CostUnits            int64
	DurationMilliseconds int64
	DelegatedCostUnits   int64
	Evidence             *InputSnapshot
}

type EffectUsage struct {
	steps                int64
	modelAttempts        int64
	inputTokens          int64
	outputTokens         int64
	cacheReadTokens      int64
	cacheWriteTokens     int64
	costMicros           int64
	toolCalls            int64
	costUnits            int64
	durationMilliseconds int64
	delegatedCostUnits   int64
	evidence             *InputSnapshot
}

type effectUsageWire struct {
	Steps                int64          `json:"steps"`
	ModelAttempts        int64          `json:"model_attempts"`
	InputTokens          int64          `json:"input_tokens"`
	OutputTokens         int64          `json:"output_tokens"`
	CacheReadTokens      int64          `json:"cache_read_tokens"`
	CacheWriteTokens     int64          `json:"cache_write_tokens"`
	CostMicros           int64          `json:"cost_micros"`
	ToolCalls            int64          `json:"tool_calls"`
	CostUnits            int64          `json:"cost_units"`
	DurationMilliseconds int64          `json:"duration_milliseconds"`
	DelegatedCostUnits   int64          `json:"delegated_cost_units"`
	Evidence             *InputSnapshot `json:"evidence,omitempty"`
}

func NewEffectUsage(spec EffectUsageSpec) (EffectUsage, error) {
	value := EffectUsage{
		steps: spec.Steps, modelAttempts: spec.ModelAttempts,
		inputTokens: spec.InputTokens, outputTokens: spec.OutputTokens,
		cacheReadTokens: spec.CacheReadTokens, cacheWriteTokens: spec.CacheWriteTokens,
		costMicros: spec.CostMicros, toolCalls: spec.ToolCalls, costUnits: spec.CostUnits,
		durationMilliseconds: spec.DurationMilliseconds, delegatedCostUnits: spec.DelegatedCostUnits,
		evidence: cloneOptionalSnapshot(spec.Evidence),
	}
	if !value.Valid() {
		return EffectUsage{}, ErrEffectUsageInvalid
	}
	return value, nil
}

func (usage EffectUsage) Steps() int64                { return usage.steps }
func (usage EffectUsage) ModelAttempts() int64        { return usage.modelAttempts }
func (usage EffectUsage) InputTokens() int64          { return usage.inputTokens }
func (usage EffectUsage) OutputTokens() int64         { return usage.outputTokens }
func (usage EffectUsage) CacheReadTokens() int64      { return usage.cacheReadTokens }
func (usage EffectUsage) CacheWriteTokens() int64     { return usage.cacheWriteTokens }
func (usage EffectUsage) CostMicros() int64           { return usage.costMicros }
func (usage EffectUsage) ToolCalls() int64            { return usage.toolCalls }
func (usage EffectUsage) CostUnits() int64            { return usage.costUnits }
func (usage EffectUsage) DurationMilliseconds() int64 { return usage.durationMilliseconds }
func (usage EffectUsage) DelegatedCostUnits() int64   { return usage.delegatedCostUnits }
func (usage EffectUsage) Evidence() *InputSnapshot    { return cloneOptionalSnapshot(usage.evidence) }

func (usage EffectUsage) Valid() bool {
	if usage.steps < 0 || usage.modelAttempts < 0 || usage.inputTokens < 0 || usage.outputTokens < 0 || usage.cacheReadTokens < 0 || usage.cacheWriteTokens < 0 ||
		usage.costMicros < 0 || usage.toolCalls < 0 || usage.costUnits < 0 || usage.durationMilliseconds < 0 {
		return false
	}
	if usage.delegatedCostUnits < 0 {
		return false
	}
	return usage.steps > 0 || usage.modelAttempts > 0 || usage.inputTokens > 0 || usage.outputTokens > 0 || usage.cacheReadTokens > 0 || usage.cacheWriteTokens > 0 ||
		usage.costMicros > 0 || usage.toolCalls > 0 || usage.costUnits > 0 || usage.durationMilliseconds > 0 ||
		usage.delegatedCostUnits > 0 ||
		usage.evidence != nil && usage.evidence.Valid()
}

func (usage EffectUsage) Clone() EffectUsage {
	usage.evidence = cloneOptionalSnapshot(usage.evidence)
	return usage
}

func (usage EffectUsage) Equal(other EffectUsage) bool {
	if !usage.Valid() || !other.Valid() || usage.steps != other.steps || usage.modelAttempts != other.modelAttempts || usage.inputTokens != other.inputTokens || usage.outputTokens != other.outputTokens ||
		usage.cacheReadTokens != other.cacheReadTokens || usage.cacheWriteTokens != other.cacheWriteTokens ||
		usage.costMicros != other.costMicros || usage.toolCalls != other.toolCalls || usage.costUnits != other.costUnits ||
		usage.durationMilliseconds != other.durationMilliseconds || usage.delegatedCostUnits != other.delegatedCostUnits {
		return false
	}
	if usage.evidence == nil || other.evidence == nil {
		return usage.evidence == nil && other.evidence == nil
	}
	return usage.evidence.Contract() == other.evidence.Contract() && usage.evidence.Version() == other.evidence.Version() && usage.evidence.Digest() == other.evidence.Digest()
}

func (usage EffectUsage) MarshalJSON() ([]byte, error) {
	if !usage.Valid() {
		return nil, ErrEffectUsageInvalid
	}
	return json.Marshal(effectUsageWire{
		Steps: usage.steps, ModelAttempts: usage.modelAttempts,
		InputTokens: usage.inputTokens, OutputTokens: usage.outputTokens,
		CacheReadTokens: usage.cacheReadTokens, CacheWriteTokens: usage.cacheWriteTokens,
		CostMicros: usage.costMicros, ToolCalls: usage.toolCalls, CostUnits: usage.costUnits,
		DurationMilliseconds: usage.durationMilliseconds, DelegatedCostUnits: usage.delegatedCostUnits, Evidence: usage.Evidence(),
	})
}

func (usage *EffectUsage) UnmarshalJSON(raw []byte) error {
	if usage == nil {
		return ErrEffectUsageInvalid
	}
	var wire effectUsageWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectUsageInvalid, err)
	}
	value, err := NewEffectUsage(EffectUsageSpec{
		Steps: wire.Steps, ModelAttempts: wire.ModelAttempts,
		InputTokens: wire.InputTokens, OutputTokens: wire.OutputTokens,
		CacheReadTokens: wire.CacheReadTokens, CacheWriteTokens: wire.CacheWriteTokens,
		CostMicros: wire.CostMicros, ToolCalls: wire.ToolCalls, CostUnits: wire.CostUnits,
		DurationMilliseconds: wire.DurationMilliseconds, DelegatedCostUnits: wire.DelegatedCostUnits, Evidence: wire.Evidence,
	})
	if err != nil {
		return err
	}
	*usage = value
	return nil
}

func cloneOptionalEffectUsage(usage *EffectUsage) *EffectUsage {
	if usage == nil {
		return nil
	}
	cloned := usage.Clone()
	return &cloned
}
