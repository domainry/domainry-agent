package harness

import (
	"encoding/json"
	"errors"
	"testing"
)

func TestSupervisionPolicyIsImmutableSerializableAndDeterministic(t *testing.T) {
	policy, err := NewSupervisionPolicy(JoinPolicyCollectAll, 8, 32, 4, 320)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	var restored SupervisionPolicy
	if err = json.Unmarshal(raw, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.JoinPolicy() != JoinPolicyCollectAll || restored.MaxDepth() != 8 || restored.MaxFanOut() != 32 || restored.MaxParallelChildren() != 4 || restored.MaxDelegatedCostUnits() != 320 {
		t.Fatalf("restored policy=%+v", restored)
	}
	decision, err := restored.DecideJoin([]ChildResult{{RunID: "one", State: ChildTerminalSucceeded}}, 2)
	if err != nil || !decision.Wait {
		t.Fatalf("pending decision=%+v error=%v", decision, err)
	}
	decision, err = restored.DecideJoin([]ChildResult{{RunID: "one", State: ChildTerminalSucceeded}, {RunID: "two", State: ChildTerminalFailed}}, 2)
	if err != nil || !decision.Failed || decision.Complete {
		t.Fatalf("terminal decision=%+v error=%v", decision, err)
	}
}

func TestSupervisionPolicyRejectsInvalidLimitsAndChildSets(t *testing.T) {
	if _, err := NewSupervisionPolicy(JoinPolicyCollectAll, 0, 1, 1, 1); !errors.Is(err, ErrSupervisionPolicyInvalid) {
		t.Fatalf("invalid limit error=%v", err)
	}
	if _, err := NewSupervisionPolicy(JoinPolicyCollectAll, 1, 1, 1, 0); !errors.Is(err, ErrSupervisionPolicyInvalid) {
		t.Fatalf("zero delegated budget error=%v", err)
	}
	policy, _ := NewSupervisionPolicy(JoinPolicyFailFast, 2, 2, 1, 20)
	if _, err := policy.DecideJoin([]ChildResult{{RunID: "same", State: ChildTerminalSucceeded}, {RunID: "same", State: ChildTerminalFailed}}, 2); !errors.Is(err, ErrChildSetInvalid) {
		t.Fatalf("duplicate child error=%v", err)
	}
	decision, err := policy.DecideJoin([]ChildResult{{RunID: "one", State: ChildTerminalFailed}}, 2)
	if err != nil || !decision.Failed || decision.Wait {
		t.Fatalf("fail-fast decision=%+v error=%v", decision, err)
	}
}
