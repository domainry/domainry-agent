package harness

import (
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrSupervisionPolicyInvalid = errors.New("supervision policy invalid")
	ErrChildSetInvalid          = errors.New("child result set invalid")
)

type JoinPolicy string

const (
	JoinPolicyFailFast       JoinPolicy = "fail_fast"
	JoinPolicyCollectAll     JoinPolicy = "collect_all"
	JoinPolicyPartialSuccess JoinPolicy = "partial_success"
)

func (policy JoinPolicy) Valid() bool {
	switch policy {
	case JoinPolicyFailFast, JoinPolicyCollectAll, JoinPolicyPartialSuccess:
		return true
	default:
		return false
	}
}

type supervisionPolicyWire struct {
	JoinPolicy          JoinPolicy `json:"join_policy"`
	MaxDepth            int        `json:"max_depth"`
	MaxFanOut           int        `json:"max_fan_out"`
	MaxParallelChildren int        `json:"max_parallel_children"`
	MaxDelegatedCost    int64      `json:"max_delegated_cost_units"`
}

// SupervisionPolicy is the immutable generic child-run admission and join
// contract frozen into the child envelope. Enterprise chooses these limits;
// persistence enforces them before making a child runnable.
type SupervisionPolicy struct {
	joinPolicy          JoinPolicy
	maxDepth            int
	maxFanOut           int
	maxParallelChildren int
	maxDelegatedCost    int64
}

func NewSupervisionPolicy(join JoinPolicy, maxDepth, maxFanOut, maxParallelChildren int, maxDelegatedCost int64) (SupervisionPolicy, error) {
	policy := SupervisionPolicy{
		joinPolicy: join, maxDepth: maxDepth, maxFanOut: maxFanOut, maxParallelChildren: maxParallelChildren, maxDelegatedCost: maxDelegatedCost,
	}
	if !policy.Valid() {
		return SupervisionPolicy{}, ErrSupervisionPolicyInvalid
	}
	return policy, nil
}

func (policy SupervisionPolicy) Valid() bool {
	return policy.joinPolicy.Valid() && policy.maxDepth >= 1 && policy.maxDepth <= 32 &&
		policy.maxFanOut >= 1 && policy.maxFanOut <= 1024 &&
		policy.maxParallelChildren >= 1 && policy.maxParallelChildren <= policy.maxFanOut && policy.maxDelegatedCost >= 1
}

func (policy SupervisionPolicy) JoinPolicy() JoinPolicy { return policy.joinPolicy }
func (policy SupervisionPolicy) MaxDepth() int          { return policy.maxDepth }
func (policy SupervisionPolicy) MaxFanOut() int         { return policy.maxFanOut }
func (policy SupervisionPolicy) MaxParallelChildren() int {
	return policy.maxParallelChildren
}
func (policy SupervisionPolicy) MaxDelegatedCostUnits() int64 { return policy.maxDelegatedCost }

func (policy SupervisionPolicy) MarshalJSON() ([]byte, error) {
	if !policy.Valid() {
		return nil, ErrSupervisionPolicyInvalid
	}
	return json.Marshal(supervisionPolicyWire{
		JoinPolicy: policy.joinPolicy, MaxDepth: policy.maxDepth, MaxFanOut: policy.maxFanOut, MaxParallelChildren: policy.maxParallelChildren,
		MaxDelegatedCost: policy.maxDelegatedCost,
	})
}

func (policy *SupervisionPolicy) UnmarshalJSON(raw []byte) error {
	if policy == nil {
		return ErrSupervisionPolicyInvalid
	}
	var wire supervisionPolicyWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrSupervisionPolicyInvalid, err)
	}
	value, err := NewSupervisionPolicy(wire.JoinPolicy, wire.MaxDepth, wire.MaxFanOut, wire.MaxParallelChildren, wire.MaxDelegatedCost)
	if err != nil {
		return err
	}
	*policy = value
	return nil
}

type ChildTerminalState string

const (
	ChildTerminalSucceeded ChildTerminalState = "succeeded"
	ChildTerminalFailed    ChildTerminalState = "failed"
	ChildTerminalCancelled ChildTerminalState = "cancelled"
)

func (state ChildTerminalState) Valid() bool {
	switch state {
	case ChildTerminalSucceeded, ChildTerminalFailed, ChildTerminalCancelled:
		return true
	default:
		return false
	}
}

func ChildTerminalStateFromRunProjection(value string) (ChildTerminalState, bool) {
	switch RunState(value) {
	case RunStateCompleted:
		return ChildTerminalSucceeded, true
	case RunStateFailed:
		return ChildTerminalFailed, true
	case RunStateCancelled:
		return ChildTerminalCancelled, true
	default:
		return "", false
	}
}

type ChildResult struct {
	RunID RunID
	State ChildTerminalState
}

type JoinDecision struct {
	Wait     bool
	Complete bool
	Failed   bool
}

type ChildJoinProgress struct {
	Expected  int
	Settled   int
	Succeeded int
	Failed    int
}

const (
	ChildDeliveryProjectionHandlerKey = "harness.child-results.deliver"
	ChildDeliveryProjectionContract   = "harness.child-results.delivery-settlement"
)

// ChildDelivery is the bounded terminal fact delivered to a parent. The full
// Enterprise result remains in its owning projection; supervision needs only
// stable identities, the terminal classification and the committed digest.
type ChildDelivery struct {
	Namespace    string             `json:"namespace"`
	ScopeKey     string             `json:"scope_key"`
	RunID        RunID              `json:"run_id"`
	State        ChildTerminalState `json:"state"`
	Failure      *EffectFailure     `json:"failure,omitempty"`
	Revision     uint64             `json:"revision"`
	CommitDigest Digest             `json:"commit_digest"`
	SettledAt    int64              `json:"settled_at"`
}

func (delivery ChildDelivery) Valid() bool {
	if !stableSnapshotText(delivery.Namespace, 64) || !stableSnapshotText(delivery.ScopeKey, 255) ||
		!stableSnapshotText(string(delivery.RunID), 255) || !delivery.State.Valid() || delivery.Revision == 0 ||
		!delivery.CommitDigest.Valid() || delivery.SettledAt <= 0 {
		return false
	}
	if delivery.State == ChildTerminalSucceeded {
		return delivery.Failure == nil
	}
	return delivery.Failure != nil && delivery.Failure.Valid()
}

func (delivery ChildDelivery) Clone() ChildDelivery {
	delivery.Failure = cloneEffectFailure(delivery.Failure)
	return delivery
}

// ChildJoinBatch is one durable parent group. Expected includes every child
// admitted before the physical admission gate was closed; Deliveries contains
// only terminal rows not yet acknowledged by a parent Kernel decision.
type ChildJoinBatch struct {
	ParentNamespace string            `json:"parent_namespace"`
	ParentScopeKey  string            `json:"parent_scope_key"`
	ParentRunID     RunID             `json:"parent_run_id"`
	Policy          SupervisionPolicy `json:"policy"`
	Progress        ChildJoinProgress `json:"progress"`
	Deliveries      []ChildDelivery   `json:"deliveries"`
}

func (batch ChildJoinBatch) Valid() bool {
	if !stableSnapshotText(batch.ParentNamespace, 64) || !stableSnapshotText(batch.ParentScopeKey, 255) ||
		!stableSnapshotText(string(batch.ParentRunID), 255) || !batch.Policy.Valid() || !batch.Progress.Valid(batch.Policy.MaxFanOut()) ||
		len(batch.Deliveries) == 0 || len(batch.Deliveries) > batch.Progress.Settled {
		return false
	}
	seen := make(map[string]bool, len(batch.Deliveries))
	for _, delivery := range batch.Deliveries {
		key := delivery.Namespace + "\x00" + delivery.ScopeKey + "\x00" + string(delivery.RunID)
		if !delivery.Valid() || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func (batch ChildJoinBatch) Clone() ChildJoinBatch {
	batch.Deliveries = append([]ChildDelivery(nil), batch.Deliveries...)
	for index := range batch.Deliveries {
		batch.Deliveries[index] = batch.Deliveries[index].Clone()
	}
	return batch
}

// ChildDeliverySettlement is applied in the same SQL transaction as the
// parent ChildJoinSignal. It acknowledges a set by stable child identity and
// exact terminal commit digest; no delivery is marked from an in-memory event.
type ChildDeliverySettlement struct {
	ParentNamespace string          `json:"parent_namespace"`
	ParentScopeKey  string          `json:"parent_scope_key"`
	ParentRunID     RunID           `json:"parent_run_id"`
	ParentRevision  uint64          `json:"parent_revision"`
	DeliveredAt     int64           `json:"delivered_at"`
	Deliveries      []ChildDelivery `json:"deliveries"`
}

func (settlement ChildDeliverySettlement) Valid() bool {
	if !stableSnapshotText(settlement.ParentNamespace, 64) || !stableSnapshotText(settlement.ParentScopeKey, 255) ||
		!stableSnapshotText(string(settlement.ParentRunID), 255) || settlement.ParentRevision == 0 || settlement.DeliveredAt <= 0 || len(settlement.Deliveries) == 0 || len(settlement.Deliveries) > 1024 {
		return false
	}
	seen := make(map[string]bool, len(settlement.Deliveries))
	for _, delivery := range settlement.Deliveries {
		key := delivery.Namespace + "\x00" + delivery.ScopeKey + "\x00" + string(delivery.RunID)
		if !delivery.Valid() || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func (progress ChildJoinProgress) Valid(maxFanOut int) bool {
	return progress.Expected >= 1 && progress.Expected <= maxFanOut && progress.Settled >= 0 && progress.Settled <= progress.Expected &&
		progress.Succeeded >= 0 && progress.Failed >= 0 && progress.Succeeded+progress.Failed == progress.Settled
}

func (policy SupervisionPolicy) DecideJoinProgress(progress ChildJoinProgress) (JoinDecision, error) {
	if !policy.Valid() || !progress.Valid(policy.maxFanOut) {
		return JoinDecision{}, ErrChildSetInvalid
	}
	if policy.joinPolicy == JoinPolicyFailFast && progress.Failed > 0 {
		return JoinDecision{Failed: true}, nil
	}
	if progress.Settled < progress.Expected {
		return JoinDecision{Wait: true}, nil
	}
	switch policy.joinPolicy {
	case JoinPolicyCollectAll:
		return JoinDecision{Complete: progress.Failed == 0, Failed: progress.Failed > 0}, nil
	case JoinPolicyPartialSuccess:
		return JoinDecision{Complete: progress.Succeeded > 0, Failed: progress.Succeeded == 0}, nil
	case JoinPolicyFailFast:
		return JoinDecision{Complete: true}, nil
	default:
		return JoinDecision{}, ErrChildSetInvalid
	}
}

// DecideJoin is pure and deterministic. Callers pass the complete child set in
// stable admission order; no repository, clock or Provider is read here.
func (policy SupervisionPolicy) DecideJoin(children []ChildResult, expected int) (JoinDecision, error) {
	if !policy.Valid() || expected < 1 || expected > policy.maxFanOut || len(children) > expected {
		return JoinDecision{}, ErrChildSetInvalid
	}
	seen := make(map[RunID]struct{}, len(children))
	failed := false
	for _, child := range children {
		if !stableSnapshotText(string(child.RunID), 255) {
			return JoinDecision{}, ErrChildSetInvalid
		}
		if _, exists := seen[child.RunID]; exists {
			return JoinDecision{}, ErrChildSetInvalid
		}
		seen[child.RunID] = struct{}{}
		switch child.State {
		case ChildTerminalSucceeded:
		case ChildTerminalFailed, ChildTerminalCancelled:
			failed = true
		default:
			return JoinDecision{}, ErrChildSetInvalid
		}
	}
	succeeded := len(children)
	if failed {
		succeeded = 0
		for _, child := range children {
			if child.State == ChildTerminalSucceeded {
				succeeded++
			}
		}
	}
	return policy.DecideJoinProgress(ChildJoinProgress{Expected: expected, Settled: len(children), Succeeded: succeeded, Failed: len(children) - succeeded})
}
