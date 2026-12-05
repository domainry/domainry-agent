// Package harness owns the protocol-independent run model and deterministic
// execution rules shared by every Enterprise entrypoint.
package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

const (
	DefaultMaxToolCalls       = 20
	UnlimitedBudget     int64 = -1
)

var (
	ErrBudgetPolicyInvalid = errors.New("budget policy invalid")
	ErrBudgetUsageInvalid  = errors.New("budget usage invalid")
	ErrBudgetExceeded      = errors.New("budget exceeded")
)

type BudgetDimension string

const (
	BudgetDimensionSteps              BudgetDimension = "steps"
	BudgetDimensionModelAttempts      BudgetDimension = "model_attempts"
	BudgetDimensionToolCalls          BudgetDimension = "tool_calls"
	BudgetDimensionInputTokens        BudgetDimension = "input_tokens"
	BudgetDimensionOutputTokens       BudgetDimension = "output_tokens"
	BudgetDimensionCostMicros         BudgetDimension = "cost_micros"
	BudgetDimensionCostUnits          BudgetDimension = "cost_units"
	BudgetDimensionDurationMillis     BudgetDimension = "duration_milliseconds"
	BudgetDimensionDelegatedCostUnits BudgetDimension = "delegated_cost_units"
)

type BudgetPolicySpec struct {
	MaxSteps                int64 `json:"max_steps"`
	MaxModelAttempts        int64 `json:"max_model_attempts"`
	MaxToolCalls            int64 `json:"max_tool_calls"`
	MaxInputTokens          int64 `json:"max_input_tokens"`
	MaxOutputTokens         int64 `json:"max_output_tokens"`
	MaxCostMicros           int64 `json:"max_cost_micros"`
	MaxCostUnits            int64 `json:"max_cost_units"`
	MaxDurationMilliseconds int64 `json:"max_duration_milliseconds"`
	MaxDelegatedCostUnits   int64 `json:"max_delegated_cost_units"`
}

// BudgetPolicy is immutable. -1 is the only unlimited value; zero explicitly
// prohibits consumption of a dimension.
type BudgetPolicy struct{ spec BudgetPolicySpec }

// BudgetAdaptation is an immutable execution decision derived from the frozen
// quota and current physical usage. It may reduce optional work and parallelism
// but has no switch capable of weakening authorization, isolation or result
// validation.
type BudgetAdaptation struct {
	maxConcurrency         int
	includeOptionalContext bool
	includeOptionalRecall  bool
	preferLowCostModel     bool
}

func (value BudgetAdaptation) MaxConcurrency() int          { return value.maxConcurrency }
func (value BudgetAdaptation) IncludeOptionalContext() bool { return value.includeOptionalContext }
func (value BudgetAdaptation) IncludeOptionalRecall() bool  { return value.includeOptionalRecall }
func (value BudgetAdaptation) PreferLowCostModel() bool     { return value.preferLowCostModel }
func (value BudgetAdaptation) Valid() bool                  { return value.maxConcurrency > 0 }

func NewBudgetPolicy(spec BudgetPolicySpec) (BudgetPolicy, error) {
	policy := BudgetPolicy{spec: spec}
	if !policy.Valid() {
		return BudgetPolicy{}, ErrBudgetPolicyInvalid
	}
	return policy, nil
}

func UnlimitedBudgetPolicy() BudgetPolicy {
	return BudgetPolicy{spec: BudgetPolicySpec{
		MaxSteps: UnlimitedBudget, MaxModelAttempts: UnlimitedBudget, MaxToolCalls: UnlimitedBudget,
		MaxInputTokens: UnlimitedBudget, MaxOutputTokens: UnlimitedBudget, MaxCostMicros: UnlimitedBudget,
		MaxCostUnits: UnlimitedBudget, MaxDurationMilliseconds: UnlimitedBudget, MaxDelegatedCostUnits: UnlimitedBudget,
	}}
}

func NewToolBudgetPolicy(maxToolCalls, maxCostUnits int64) (BudgetPolicy, error) {
	spec := UnlimitedBudgetPolicy().Spec()
	spec.MaxToolCalls, spec.MaxCostUnits = maxToolCalls, maxCostUnits
	return NewBudgetPolicy(spec)
}

func (policy BudgetPolicy) Valid() bool {
	for _, limit := range policy.limits() {
		if limit < UnlimitedBudget {
			return false
		}
	}
	return true
}

func (policy BudgetPolicy) Spec() BudgetPolicySpec  { return policy.spec }
func (policy BudgetPolicy) MaxSteps() int64         { return policy.spec.MaxSteps }
func (policy BudgetPolicy) MaxModelAttempts() int64 { return policy.spec.MaxModelAttempts }
func (policy BudgetPolicy) MaxToolCalls() int64     { return policy.spec.MaxToolCalls }
func (policy BudgetPolicy) MaxInputTokens() int64   { return policy.spec.MaxInputTokens }
func (policy BudgetPolicy) MaxOutputTokens() int64  { return policy.spec.MaxOutputTokens }
func (policy BudgetPolicy) MaxCostMicros() int64    { return policy.spec.MaxCostMicros }
func (policy BudgetPolicy) MaxCostUnits() int64     { return policy.spec.MaxCostUnits }
func (policy BudgetPolicy) MaxDurationMilliseconds() int64 {
	return policy.spec.MaxDurationMilliseconds
}
func (policy BudgetPolicy) MaxDelegatedCostUnits() int64 { return policy.spec.MaxDelegatedCostUnits }

func (policy BudgetPolicy) limits() [9]int64 {
	s := policy.spec
	return [9]int64{s.MaxSteps, s.MaxModelAttempts, s.MaxToolCalls, s.MaxInputTokens, s.MaxOutputTokens, s.MaxCostMicros, s.MaxCostUnits, s.MaxDurationMilliseconds, s.MaxDelegatedCostUnits}
}

func (policy BudgetPolicy) MarshalJSON() ([]byte, error) {
	if !policy.Valid() {
		return nil, ErrBudgetPolicyInvalid
	}
	return json.Marshal(policy.spec)
}

func (policy *BudgetPolicy) UnmarshalJSON(raw []byte) error {
	if policy == nil {
		return ErrBudgetPolicyInvalid
	}
	var spec BudgetPolicySpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrBudgetPolicyInvalid, err)
	}
	value, err := NewBudgetPolicy(spec)
	if err != nil {
		return err
	}
	*policy = value
	return nil
}

type BudgetUsageSpec struct {
	Steps                int64 `json:"steps"`
	ModelAttempts        int64 `json:"model_attempts"`
	ToolCalls            int64 `json:"tool_calls"`
	InputTokens          int64 `json:"input_tokens"`
	OutputTokens         int64 `json:"output_tokens"`
	CostMicros           int64 `json:"cost_micros"`
	CostUnits            int64 `json:"cost_units"`
	DurationMilliseconds int64 `json:"duration_milliseconds"`
	DelegatedCostUnits   int64 `json:"delegated_cost_units"`
}

type BudgetUsage struct{ spec BudgetUsageSpec }

func NewBudgetUsage(spec BudgetUsageSpec) (BudgetUsage, error) {
	usage := BudgetUsage{spec: spec}
	if !usage.Valid() {
		return BudgetUsage{}, ErrBudgetUsageInvalid
	}
	return usage, nil
}

func NewToolBudgetUsage(toolCalls, costUnits int64) (BudgetUsage, error) {
	return NewBudgetUsage(BudgetUsageSpec{ToolCalls: toolCalls, CostUnits: costUnits})
}

func (usage BudgetUsage) Valid() bool {
	for _, value := range usage.values() {
		if value < 0 {
			return false
		}
	}
	return true
}

func (usage BudgetUsage) Spec() BudgetUsageSpec       { return usage.spec }
func (usage BudgetUsage) Steps() int64                { return usage.spec.Steps }
func (usage BudgetUsage) ModelAttempts() int64        { return usage.spec.ModelAttempts }
func (usage BudgetUsage) ToolCalls() int64            { return usage.spec.ToolCalls }
func (usage BudgetUsage) InputTokens() int64          { return usage.spec.InputTokens }
func (usage BudgetUsage) OutputTokens() int64         { return usage.spec.OutputTokens }
func (usage BudgetUsage) CostMicros() int64           { return usage.spec.CostMicros }
func (usage BudgetUsage) CostUnits() int64            { return usage.spec.CostUnits }
func (usage BudgetUsage) DurationMilliseconds() int64 { return usage.spec.DurationMilliseconds }
func (usage BudgetUsage) DelegatedCostUnits() int64   { return usage.spec.DelegatedCostUnits }

func (usage BudgetUsage) values() [9]int64 {
	s := usage.spec
	return [9]int64{s.Steps, s.ModelAttempts, s.ToolCalls, s.InputTokens, s.OutputTokens, s.CostMicros, s.CostUnits, s.DurationMilliseconds, s.DelegatedCostUnits}
}

func (usage BudgetUsage) MarshalJSON() ([]byte, error) {
	if !usage.Valid() {
		return nil, ErrBudgetUsageInvalid
	}
	return json.Marshal(usage.spec)
}

func (usage *BudgetUsage) UnmarshalJSON(raw []byte) error {
	if usage == nil {
		return ErrBudgetUsageInvalid
	}
	var spec BudgetUsageSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrBudgetUsageInvalid, err)
	}
	value, err := NewBudgetUsage(spec)
	if err != nil {
		return err
	}
	*usage = value
	return nil
}

type BudgetExceededError struct {
	Dimension BudgetDimension
	Limit     int64
	Used      int64
	Charge    int64
}

func (err *BudgetExceededError) Error() string {
	if err == nil {
		return ErrBudgetExceeded.Error()
	}
	return fmt.Sprintf("%s: dimension=%s limit=%d used=%d charge=%d", ErrBudgetExceeded, err.Dimension, err.Limit, err.Used, err.Charge)
}

func (err *BudgetExceededError) Unwrap() error { return ErrBudgetExceeded }

func (policy BudgetPolicy) Reserve(used, charge BudgetUsage) (BudgetUsage, error) {
	if !policy.Valid() || !used.Valid() || !charge.Valid() {
		return used, ErrBudgetUsageInvalid
	}
	dimensions := [...]BudgetDimension{
		BudgetDimensionSteps, BudgetDimensionModelAttempts, BudgetDimensionToolCalls, BudgetDimensionInputTokens,
		BudgetDimensionOutputTokens, BudgetDimensionCostMicros, BudgetDimensionCostUnits, BudgetDimensionDurationMillis,
		BudgetDimensionDelegatedCostUnits,
	}
	limits, usedValues, charges := policy.limits(), used.values(), charge.values()
	next := [9]int64{}
	for index := range next {
		if usedValues[index] > math.MaxInt64-charges[index] {
			return used, &BudgetExceededError{Dimension: dimensions[index], Limit: limits[index], Used: usedValues[index], Charge: charges[index]}
		}
		next[index] = usedValues[index] + charges[index]
		if limits[index] != UnlimitedBudget && next[index] > limits[index] {
			return used, &BudgetExceededError{Dimension: dimensions[index], Limit: limits[index], Used: usedValues[index], Charge: charges[index]}
		}
	}
	return NewBudgetUsage(BudgetUsageSpec{
		Steps: next[0], ModelAttempts: next[1], ToolCalls: next[2], InputTokens: next[3], OutputTokens: next[4],
		CostMicros: next[5], CostUnits: next[6], DurationMilliseconds: next[7], DelegatedCostUnits: next[8],
	})
}

// AdaptExecution converts quota pressure into an explicit degradation plan.
// Exceeded budgets return ErrBudgetExceeded; callers must terminate rather
// than silently removing safety checks or changing the output contract.
func (policy BudgetPolicy) AdaptExecution(used, reserved BudgetUsage, requestedConcurrency int) (BudgetAdaptation, error) {
	if requestedConcurrency < 1 || !policy.Valid() || !used.Valid() || !reserved.Valid() {
		return BudgetAdaptation{}, ErrBudgetUsageInvalid
	}
	combined, err := policy.Reserve(used, reserved)
	if err != nil {
		return BudgetAdaptation{}, err
	}
	pressure := policy.pressureBasisPoints(combined)
	value := BudgetAdaptation{
		maxConcurrency: requestedConcurrency, includeOptionalContext: true, includeOptionalRecall: true,
	}
	switch {
	case pressure >= 9000:
		value.maxConcurrency = 1
		value.includeOptionalContext = false
		value.includeOptionalRecall = false
		value.preferLowCostModel = true
	case pressure >= 7500:
		value.maxConcurrency = max(1, requestedConcurrency/2)
		value.includeOptionalRecall = false
		value.preferLowCostModel = true
	}
	return value, nil
}

func (policy BudgetPolicy) pressureBasisPoints(usage BudgetUsage) int64 {
	limits, values := policy.limits(), usage.values()
	var pressure int64
	for index, limit := range limits {
		if limit <= 0 {
			continue
		}
		value := values[index]
		if value >= limit {
			return 10_000
		}
		candidate := value * 10_000 / limit
		if candidate > pressure {
			pressure = candidate
		}
	}
	return pressure
}

func AddBudgetValue(used, charge int64, dimension BudgetDimension) (int64, error) {
	if used < 0 || charge < 0 || used > math.MaxInt64-charge {
		return 0, &BudgetExceededError{Dimension: dimension, Limit: UnlimitedBudget, Used: used, Charge: charge}
	}
	return used + charge, nil
}
