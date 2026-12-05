package harness

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	ErrRetryPolicyInvalid      = errors.New("retry policy invalid")
	ErrRetryObservationInvalid = errors.New("retry observation invalid")
)

type RetryPolicySpec struct {
	MaxAttempts       uint32 `json:"max_attempts"`
	BaseDelayMillis   int64  `json:"base_delay_ms"`
	MaxDelayMillis    int64  `json:"max_delay_ms"`
	JitterBasisPoints uint32 `json:"jitter_basis_points"`
	MaxElapsedMillis  int64  `json:"max_elapsed_ms"`
}

// RetryPolicy is an immutable, provider-neutral schedule policy. Jitter is
// derived from a stable execution key so replay computes the same ready time;
// no process-local random source can change recovery behavior.
type RetryPolicy struct {
	maxAttempts       uint32
	baseDelayMillis   int64
	maxDelayMillis    int64
	jitterBasisPoints uint32
	maxElapsedMillis  int64
}

func NewRetryPolicy(spec RetryPolicySpec) (RetryPolicy, error) {
	policy := RetryPolicy{
		maxAttempts: spec.MaxAttempts, baseDelayMillis: spec.BaseDelayMillis, maxDelayMillis: spec.MaxDelayMillis,
		jitterBasisPoints: spec.JitterBasisPoints, maxElapsedMillis: spec.MaxElapsedMillis,
	}
	if !policy.Valid() {
		return RetryPolicy{}, ErrRetryPolicyInvalid
	}
	return policy, nil
}

func NoRetryPolicy() RetryPolicy {
	return RetryPolicy{maxAttempts: 1}
}

func (policy RetryPolicy) MaxAttempts() uint32       { return policy.maxAttempts }
func (policy RetryPolicy) BaseDelayMillis() int64    { return policy.baseDelayMillis }
func (policy RetryPolicy) MaxDelayMillis() int64     { return policy.maxDelayMillis }
func (policy RetryPolicy) JitterBasisPoints() uint32 { return policy.jitterBasisPoints }
func (policy RetryPolicy) MaxElapsedMillis() int64   { return policy.maxElapsedMillis }

func (policy RetryPolicy) Valid() bool {
	if policy.maxAttempts < 1 || policy.maxAttempts > 10_000 || policy.jitterBasisPoints > 10_000 {
		return false
	}
	if policy.maxAttempts == 1 {
		return policy.baseDelayMillis == 0 && policy.maxDelayMillis == 0 && policy.jitterBasisPoints == 0 && policy.maxElapsedMillis == 0
	}
	return policy.baseDelayMillis >= 1 && policy.baseDelayMillis <= 3_600_000 &&
		policy.maxDelayMillis >= policy.baseDelayMillis && policy.maxDelayMillis <= 86_400_000 &&
		policy.maxElapsedMillis >= policy.baseDelayMillis && policy.maxElapsedMillis <= 2_592_000_000
}

func (policy RetryPolicy) MarshalJSON() ([]byte, error) {
	if !policy.Valid() {
		return nil, ErrRetryPolicyInvalid
	}
	return json.Marshal(RetryPolicySpec{
		MaxAttempts: policy.maxAttempts, BaseDelayMillis: policy.baseDelayMillis, MaxDelayMillis: policy.maxDelayMillis,
		JitterBasisPoints: policy.jitterBasisPoints, MaxElapsedMillis: policy.maxElapsedMillis,
	})
}

func (policy *RetryPolicy) UnmarshalJSON(raw []byte) error {
	if policy == nil {
		return ErrRetryPolicyInvalid
	}
	var spec RetryPolicySpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrRetryPolicyInvalid, err)
	}
	value, err := NewRetryPolicy(spec)
	if err != nil {
		return err
	}
	*policy = value
	return nil
}

type RetryObservation struct {
	Attempt                  uint32
	StartedAtUnixMilli       int64
	ObservedAtUnixMilli      int64
	RetryAfterMilliseconds   int64
	MinimumDelayMilliseconds int64
	AttemptLimit             uint32
	JitterKey                string
	Retryable                bool
}

type RetryDecision struct {
	scheduled bool
	delay     int64
	readyAt   int64
	reason    string
}

func (decision RetryDecision) Scheduled() bool          { return decision.scheduled }
func (decision RetryDecision) DelayMilliseconds() int64 { return decision.delay }
func (decision RetryDecision) ReadyAtUnixMilli() int64  { return decision.readyAt }
func (decision RetryDecision) Reason() string           { return decision.reason }

func (policy RetryPolicy) Decide(observation RetryObservation) (RetryDecision, error) {
	if !policy.Valid() || observation.Attempt < 1 || observation.StartedAtUnixMilli <= 0 ||
		observation.ObservedAtUnixMilli < observation.StartedAtUnixMilli || observation.RetryAfterMilliseconds < 0 ||
		observation.MinimumDelayMilliseconds < 0 || observation.AttemptLimit > policy.maxAttempts ||
		(policy.jitterBasisPoints > 0 && !stableSnapshotText(observation.JitterKey, 255)) {
		return RetryDecision{}, ErrRetryObservationInvalid
	}
	if !observation.Retryable {
		return RetryDecision{reason: "not_retryable"}, nil
	}
	limit := policy.maxAttempts
	if observation.AttemptLimit > 0 {
		limit = observation.AttemptLimit
	}
	if observation.Attempt >= limit || limit <= 1 {
		return RetryDecision{reason: "attempt_limit"}, nil
	}

	delay := policy.baseDelayMillis
	for current := uint32(1); current < observation.Attempt && delay < policy.maxDelayMillis; current++ {
		if delay > policy.maxDelayMillis/2 {
			delay = policy.maxDelayMillis
			break
		}
		delay *= 2
	}
	if delay > policy.maxDelayMillis {
		delay = policy.maxDelayMillis
	}
	delay = deterministicRetryJitter(delay, policy.jitterBasisPoints, observation.JitterKey, observation.Attempt)
	if observation.RetryAfterMilliseconds > delay {
		delay = observation.RetryAfterMilliseconds
	}
	if observation.MinimumDelayMilliseconds > delay {
		delay = observation.MinimumDelayMilliseconds
	}
	if delay > policy.maxDelayMillis {
		delay = policy.maxDelayMillis
	}
	if delay <= 0 || observation.ObservedAtUnixMilli > maxInt64-delay {
		return RetryDecision{}, ErrRetryObservationInvalid
	}
	readyAt := observation.ObservedAtUnixMilli + delay
	if policy.maxElapsedMillis > 0 {
		if observation.StartedAtUnixMilli > maxInt64-policy.maxElapsedMillis || readyAt > observation.StartedAtUnixMilli+policy.maxElapsedMillis {
			return RetryDecision{reason: "elapsed_limit"}, nil
		}
	}
	return RetryDecision{scheduled: true, delay: delay, readyAt: readyAt, reason: "scheduled"}, nil
}

const maxInt64 = int64(^uint64(0) >> 1)

func deterministicRetryJitter(delay int64, basisPoints uint32, key string, attempt uint32) int64 {
	if delay <= 0 || basisPoints == 0 {
		return delay
	}
	window := delay * int64(basisPoints) / 10_000
	if window <= 0 {
		return delay
	}
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d", key, attempt)))
	span := uint64(window)*2 + 1
	offset := int64(binary.BigEndian.Uint64(hash[:8])%span) - window
	return delay + offset
}
