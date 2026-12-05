package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrEffectOperationInvalid = errors.New("effect operation invalid")

// EffectOperationSpec identifies one product operation attempt without making
// Kernel interpret product semantics. EffectID is the stable attempt ID; this
// coordinate groups retries of the same operation and keeps recovery/query
// fields out of the opaque Effect input snapshot.
type EffectOperationSpec struct {
	Scope      string
	Kind       string
	RunAttempt uint32
	Step       int32
	Attempt    uint32
}

// EffectOperation is an immutable, provider-neutral operation coordinate.
// Scope and Kind are registered product vocabulary; Kernel only validates and
// persists them. RunAttempt/Step/Attempt remain separately queryable columns.
type EffectOperation struct {
	scope      string
	kind       string
	runAttempt uint32
	step       int32
	attempt    uint32
}

type effectOperationWire struct {
	Scope      string `json:"scope"`
	Kind       string `json:"kind"`
	RunAttempt uint32 `json:"run_attempt"`
	Step       int32  `json:"step"`
	Attempt    uint32 `json:"attempt"`
}

func NewEffectOperation(spec EffectOperationSpec) (EffectOperation, error) {
	value := EffectOperation{
		scope: strings.TrimSpace(spec.Scope), kind: strings.TrimSpace(spec.Kind),
		runAttempt: spec.RunAttempt, step: spec.Step, attempt: spec.Attempt,
	}
	if !value.Valid() {
		return EffectOperation{}, ErrEffectOperationInvalid
	}
	return value, nil
}

func (operation EffectOperation) Scope() string      { return operation.scope }
func (operation EffectOperation) Kind() string       { return operation.kind }
func (operation EffectOperation) RunAttempt() uint32 { return operation.runAttempt }
func (operation EffectOperation) Step() int32        { return operation.step }
func (operation EffectOperation) Attempt() uint32    { return operation.attempt }

func (operation EffectOperation) Valid() bool {
	return stableSnapshotText(operation.scope, 64) && stableSnapshotText(operation.kind, 64) &&
		operation.runAttempt > 0 && operation.runAttempt <= 1_000_000 && operation.attempt > 0 && operation.attempt <= 1_000_000
}

func (operation EffectOperation) Equal(other EffectOperation) bool {
	return operation.Valid() && other.Valid() && operation.scope == other.scope && operation.kind == other.kind &&
		operation.runAttempt == other.runAttempt && operation.step == other.step && operation.attempt == other.attempt
}

func (operation EffectOperation) MarshalJSON() ([]byte, error) {
	if !operation.Valid() {
		return nil, ErrEffectOperationInvalid
	}
	return json.Marshal(effectOperationWire{
		Scope: operation.scope, Kind: operation.kind, RunAttempt: operation.runAttempt,
		Step: operation.step, Attempt: operation.attempt,
	})
}

func (operation *EffectOperation) UnmarshalJSON(raw []byte) error {
	if operation == nil {
		return ErrEffectOperationInvalid
	}
	var wire effectOperationWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectOperationInvalid, err)
	}
	value, err := NewEffectOperation(EffectOperationSpec{
		Scope: wire.Scope, Kind: wire.Kind, RunAttempt: wire.RunAttempt, Step: wire.Step, Attempt: wire.Attempt,
	})
	if err != nil {
		return err
	}
	*operation = value
	return nil
}

func cloneOptionalEffectOperation(operation *EffectOperation) *EffectOperation {
	if operation == nil {
		return nil
	}
	copy := *operation
	return &copy
}
