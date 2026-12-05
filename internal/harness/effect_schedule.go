package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrEffectScheduleInvalid = errors.New("effect schedule invalid")

// EffectMutability is a Kernel-visible scheduling fact. It is intentionally
// defined in harness rather than in a Handler package because dependency and
// conflict validation must not require executing product code.
type EffectMutability string

const (
	EffectMutabilityRead  EffectMutability = "read"
	EffectMutabilityWrite EffectMutability = "write"
)

func (value EffectMutability) Valid() bool {
	return value == EffectMutabilityRead || value == EffectMutabilityWrite
}

type EffectScheduleSpec struct {
	Mutability          EffectMutability
	ConflictKey         string
	ConflictPredecessor EffectID
	Dependencies        []EffectID
}

type effectScheduleWire struct {
	Mutability          EffectMutability `json:"mutability"`
	ConflictKey         string           `json:"conflict_key,omitempty"`
	ConflictPredecessor EffectID         `json:"conflict_predecessor,omitempty"`
	Dependencies        []EffectID       `json:"dependencies,omitempty"`
}

// EffectSchedule is immutable control-plane data compiled before a Dispatch
// Decision. Dependencies and conflict identity never live in product input
// JSON: Kernel and Runtime can validate the DAG without decoding a payload.
type EffectSchedule struct {
	mutability          EffectMutability
	conflictKey         string
	conflictPredecessor EffectID
	dependencies        []EffectID
}

func NewEffectSchedule(spec EffectScheduleSpec) (EffectSchedule, error) {
	value := EffectSchedule{
		mutability:          spec.Mutability,
		conflictKey:         strings.TrimSpace(spec.ConflictKey),
		conflictPredecessor: spec.ConflictPredecessor,
		dependencies:        append([]EffectID(nil), spec.Dependencies...),
	}
	if !value.Valid() {
		return EffectSchedule{}, ErrEffectScheduleInvalid
	}
	return value, nil
}

func (value EffectSchedule) Mutability() EffectMutability  { return value.mutability }
func (value EffectSchedule) ConflictKey() string           { return value.conflictKey }
func (value EffectSchedule) ConflictPredecessor() EffectID { return value.conflictPredecessor }
func (value EffectSchedule) Dependencies() []EffectID {
	return append([]EffectID(nil), value.dependencies...)
}

func (value EffectSchedule) Valid() bool {
	if !value.mutability.Valid() || value.mutability == EffectMutabilityWrite && !stableSnapshotText(value.conflictKey, 255) || value.mutability == EffectMutabilityRead && len(value.conflictKey) > 255 || value.conflictPredecessor != "" && !stableSnapshotText(string(value.conflictPredecessor), 255) {
		return false
	}
	seen := make(map[EffectID]struct{}, len(value.dependencies))
	for _, dependency := range value.dependencies {
		if !stableSnapshotText(string(dependency), 255) {
			return false
		}
		if _, exists := seen[dependency]; exists {
			return false
		}
		seen[dependency] = struct{}{}
	}
	return true
}

func (value EffectSchedule) Equal(other EffectSchedule) bool {
	if value.mutability != other.mutability || value.conflictKey != other.conflictKey || value.conflictPredecessor != other.conflictPredecessor || len(value.dependencies) != len(other.dependencies) {
		return false
	}
	for index := range value.dependencies {
		if value.dependencies[index] != other.dependencies[index] {
			return false
		}
	}
	return true
}

func (value EffectSchedule) MarshalJSON() ([]byte, error) {
	if !value.Valid() {
		return nil, ErrEffectScheduleInvalid
	}
	return json.Marshal(effectScheduleWire{Mutability: value.mutability, ConflictKey: value.conflictKey, ConflictPredecessor: value.conflictPredecessor, Dependencies: value.Dependencies()})
}

func (value *EffectSchedule) UnmarshalJSON(raw []byte) error {
	if value == nil {
		return ErrEffectScheduleInvalid
	}
	var wire effectScheduleWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectScheduleInvalid, err)
	}
	decoded, err := NewEffectSchedule(EffectScheduleSpec{Mutability: wire.Mutability, ConflictKey: wire.ConflictKey, ConflictPredecessor: wire.ConflictPredecessor, Dependencies: wire.Dependencies})
	if err != nil {
		return err
	}
	*value = decoded
	return nil
}

func cloneOptionalEffectSchedule(value *EffectSchedule) *EffectSchedule {
	if value == nil {
		return nil
	}
	cloned, err := NewEffectSchedule(EffectScheduleSpec{Mutability: value.mutability, ConflictKey: value.conflictKey, ConflictPredecessor: value.conflictPredecessor, Dependencies: value.dependencies})
	if err != nil {
		return nil
	}
	return &cloned
}
