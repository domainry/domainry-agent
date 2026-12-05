package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrEffectFailureInvalid = errors.New("effect failure invalid")

type FailureClass string

const (
	FailureClassInvalidContract FailureClass = "invalid_contract"
	FailureClassAuthorization   FailureClass = "authorization"
	FailureClassRetryable       FailureClass = "retryable"
	FailureClassTerminal        FailureClass = "terminal"
	FailureClassUncertain       FailureClass = "uncertain"
	FailureClassCanceled        FailureClass = "canceled"
	FailureClassDeadline        FailureClass = "deadline"
	FailureClassInternal        FailureClass = "internal"
)

func (class FailureClass) Valid() bool {
	switch class {
	case FailureClassInvalidContract, FailureClassAuthorization, FailureClassRetryable, FailureClassTerminal,
		FailureClassUncertain, FailureClassCanceled, FailureClassDeadline, FailureClassInternal:
		return true
	default:
		return false
	}
}

type effectFailureWire struct {
	Class FailureClass `json:"class"`
	Code  string       `json:"code"`
}

// EffectFailure is the bounded failure fact consumed by Kernel. It never
// carries Provider text, request bodies, prompts, SQL, stacks, or credentials.
type EffectFailure struct {
	class FailureClass
	code  string
}

func NewEffectFailure(class FailureClass, code string) (EffectFailure, error) {
	value := EffectFailure{class: class, code: strings.TrimSpace(code)}
	if !value.Valid() {
		return EffectFailure{}, ErrEffectFailureInvalid
	}
	return value, nil
}

func (failure EffectFailure) Class() FailureClass { return failure.class }
func (failure EffectFailure) Code() string        { return failure.code }

func (failure EffectFailure) Valid() bool {
	return failure.class.Valid() && sanitizedErrorCode(failure.code)
}

func (failure EffectFailure) Equal(other EffectFailure) bool {
	return failure.class == other.class && failure.code == other.code
}

func (failure EffectFailure) MarshalJSON() ([]byte, error) {
	if !failure.Valid() {
		return nil, ErrEffectFailureInvalid
	}
	return json.Marshal(effectFailureWire{Class: failure.class, Code: failure.code})
}

func (failure *EffectFailure) UnmarshalJSON(raw []byte) error {
	if failure == nil {
		return ErrEffectFailureInvalid
	}
	var wire effectFailureWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectFailureInvalid, err)
	}
	value, err := NewEffectFailure(wire.Class, wire.Code)
	if err != nil {
		return err
	}
	*failure = value
	return nil
}

func cloneEffectFailure(value *EffectFailure) *EffectFailure {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func validFailureForOutcome(outcome EffectOutcome, failure *EffectFailure) bool {
	if outcome == EffectOutcomeSucceeded {
		return failure == nil
	}
	if failure == nil || !failure.Valid() {
		return false
	}
	switch outcome {
	case EffectOutcomeUncertain:
		return failure.class == FailureClassUncertain
	case EffectOutcomeCancelled:
		return failure.class == FailureClassCanceled || failure.class == FailureClassDeadline
	case EffectOutcomeFailed:
		return failure.class == FailureClassInvalidContract || failure.class == FailureClassAuthorization || failure.class == FailureClassRetryable || failure.class == FailureClassTerminal || failure.class == FailureClassInternal
	default:
		return false
	}
}

func validFailureForRunState(state RunState, failure *EffectFailure) bool {
	if failure == nil || !failure.Valid() {
		return false
	}
	switch state {
	case RunStateFailed:
		return failure.class == FailureClassInvalidContract || failure.class == FailureClassAuthorization ||
			failure.class == FailureClassRetryable || failure.class == FailureClassTerminal ||
			failure.class == FailureClassDeadline || failure.class == FailureClassInternal
	case RunStateCancelled:
		return failure.class == FailureClassCanceled
	default:
		return false
	}
}
