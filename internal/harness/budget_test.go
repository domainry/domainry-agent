package harness

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
)

func TestBudgetPolicyReservesEveryDimensionAndReportsExactLimit(t *testing.T) {
	policy, err := NewBudgetPolicy(BudgetPolicySpec{
		MaxSteps: 2, MaxModelAttempts: 3, MaxToolCalls: 4, MaxInputTokens: 5, MaxOutputTokens: 6,
		MaxCostMicros: 7, MaxCostUnits: 8, MaxDurationMilliseconds: 9, MaxDelegatedCostUnits: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	used, _ := NewBudgetUsage(BudgetUsageSpec{Steps: 1, ModelAttempts: 1, ToolCalls: 1, InputTokens: 1, OutputTokens: 1, CostMicros: 1, CostUnits: 1, DurationMilliseconds: 1, DelegatedCostUnits: 1})
	charge, _ := NewBudgetUsage(BudgetUsageSpec{Steps: 1, ModelAttempts: 2, ToolCalls: 3, InputTokens: 4, OutputTokens: 5, CostMicros: 6, CostUnits: 7, DurationMilliseconds: 8, DelegatedCostUnits: 9})
	next, err := policy.Reserve(used, charge)
	want := BudgetUsageSpec{Steps: 2, ModelAttempts: 3, ToolCalls: 4, InputTokens: 5, OutputTokens: 6, CostMicros: 7, CostUnits: 8, DurationMilliseconds: 9, DelegatedCostUnits: 10}
	if err != nil || next.Spec() != want {
		t.Fatalf("next=%+v err=%v", next.Spec(), err)
	}
	over, _ := NewBudgetUsage(BudgetUsageSpec{ToolCalls: 1})
	_, err = policy.Reserve(next, over)
	var exceeded *BudgetExceededError
	if !errors.As(err, &exceeded) || exceeded.Dimension != BudgetDimensionToolCalls || !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func TestBudgetPolicyIsImmutableSerializableAndUsesExplicitUnlimited(t *testing.T) {
	policy := UnlimitedBudgetPolicy()
	used, _ := NewBudgetUsage(BudgetUsageSpec{InputTokens: math.MaxInt64 - 1})
	charge, _ := NewBudgetUsage(BudgetUsageSpec{InputTokens: 1})
	if _, err := policy.Reserve(used, charge); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	var restored BudgetPolicy
	if err = json.Unmarshal(raw, &restored); err != nil || restored.Spec() != policy.Spec() {
		t.Fatalf("restored=%+v err=%v", restored.Spec(), err)
	}
	if _, err = NewBudgetPolicy(BudgetPolicySpec{MaxSteps: -2}); !errors.Is(err, ErrBudgetPolicyInvalid) {
		t.Fatalf("invalid policy err=%v", err)
	}
}

func TestAddBudgetValueRejectsNegativeAndOverflow(t *testing.T) {
	for _, sample := range [][2]int64{{-1, 1}, {1, -1}, {math.MaxInt64, 1}} {
		if _, err := AddBudgetValue(sample[0], sample[1], BudgetDimensionCostUnits); !errors.Is(err, ErrBudgetExceeded) {
			t.Fatalf("sample=%v err=%v", sample, err)
		}
	}
}

func TestBudgetPolicyAdaptationReducesOnlyOptionalWorkAndConcurrency(t *testing.T) {
	spec := UnlimitedBudgetPolicy().Spec()
	spec.MaxToolCalls = 100
	policy, err := NewBudgetPolicy(spec)
	if err != nil {
		t.Fatal(err)
	}
	used, _ := NewBudgetUsage(BudgetUsageSpec{ToolCalls: 75})
	adaptation, err := policy.AdaptExecution(used, BudgetUsage{}, 8)
	if err != nil || adaptation.MaxConcurrency() != 4 || !adaptation.IncludeOptionalContext() || adaptation.IncludeOptionalRecall() || !adaptation.PreferLowCostModel() {
		t.Fatalf("constrained adaptation=%+v err=%v", adaptation, err)
	}
	used, _ = NewBudgetUsage(BudgetUsageSpec{ToolCalls: 90})
	adaptation, err = policy.AdaptExecution(used, BudgetUsage{}, 8)
	if err != nil || adaptation.MaxConcurrency() != 1 || adaptation.IncludeOptionalContext() || adaptation.IncludeOptionalRecall() || !adaptation.PreferLowCostModel() {
		t.Fatalf("critical adaptation=%+v err=%v", adaptation, err)
	}
	reserved, _ := NewBudgetUsage(BudgetUsageSpec{ToolCalls: 11})
	if _, err = policy.AdaptExecution(used, reserved, 8); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("over-budget adaptation did not terminate explicitly: %v", err)
	}
}
