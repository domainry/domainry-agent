package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrExtensionDescriptorInvalid = errors.New("extension descriptor invalid")

type ExtensionKind string
type ExtensionCriticality string
type ExtensionFailureMode string
type ExtensionDeterminism string
type ExtensionStage string

const (
	ExtensionKindPolicy   ExtensionKind = "policy"
	ExtensionKindObserver ExtensionKind = "observer"

	ExtensionCriticalityNonCritical ExtensionCriticality = "non_critical"
	ExtensionCriticalityCritical    ExtensionCriticality = "critical"

	ExtensionFailureFailClosed ExtensionFailureMode = "fail_closed"
	ExtensionFailureRecord     ExtensionFailureMode = "record"

	ExtensionDeterministic ExtensionDeterminism = "deterministic"
	ExtensionIdempotent    ExtensionDeterminism = "idempotent"

	ExtensionStageEffectAdmission ExtensionStage = "effect.admission"
	ExtensionStageEffectSettled   ExtensionStage = "effect.settled"
)

type ExtensionDescriptorSpec struct {
	Key                  string
	Version              string
	ConfigurationVersion string
	Order                int
	Kind                 ExtensionKind
	Criticality          ExtensionCriticality
	FailureMode          ExtensionFailureMode
	Determinism          ExtensionDeterminism
	Stage                ExtensionStage
}

type extensionDescriptorWire struct {
	Key                  string               `json:"key"`
	Version              string               `json:"version"`
	ConfigurationVersion string               `json:"configuration_version"`
	Order                int                  `json:"order"`
	Kind                 ExtensionKind        `json:"kind"`
	Criticality          ExtensionCriticality `json:"criticality"`
	FailureMode          ExtensionFailureMode `json:"failure_mode"`
	Determinism          ExtensionDeterminism `json:"determinism"`
	Stage                ExtensionStage       `json:"stage"`
	Digest               Digest               `json:"digest"`
}

// ExtensionDescriptor freezes control-plane behavior. Policy and Observer
// descriptors are intentionally disjoint so one registration cannot change
// roles at runtime.
type ExtensionDescriptor struct {
	key                  string
	version              string
	configurationVersion string
	order                int
	kind                 ExtensionKind
	criticality          ExtensionCriticality
	failureMode          ExtensionFailureMode
	determinism          ExtensionDeterminism
	stage                ExtensionStage
	digest               Digest
}

func NewExtensionDescriptor(spec ExtensionDescriptorSpec) (ExtensionDescriptor, error) {
	value := ExtensionDescriptor{
		key: strings.TrimSpace(spec.Key), version: strings.TrimSpace(spec.Version), configurationVersion: strings.TrimSpace(spec.ConfigurationVersion),
		order: spec.Order, kind: spec.Kind, criticality: spec.Criticality, failureMode: spec.FailureMode, determinism: spec.Determinism, stage: spec.Stage,
	}
	if !value.identityValid() {
		return ExtensionDescriptor{}, ErrExtensionDescriptorInvalid
	}
	raw, err := value.identityJSON()
	if err != nil {
		return ExtensionDescriptor{}, fmt.Errorf("%w: encode identity: %w", ErrExtensionDescriptorInvalid, err)
	}
	value.digest = NewDigest(raw)
	return value, nil
}

func (value ExtensionDescriptor) identityValid() bool {
	if !stableSnapshotText(value.key, 128) || !stableSnapshotText(value.version, 64) || !stableSnapshotText(value.configurationVersion, 128) || value.order < 0 || value.order > 1_000_000 {
		return false
	}
	switch value.kind {
	case ExtensionKindPolicy:
		return value.stage == ExtensionStageEffectAdmission && value.criticality == ExtensionCriticalityCritical && value.failureMode == ExtensionFailureFailClosed && value.determinism == ExtensionDeterministic
	case ExtensionKindObserver:
		return value.stage == ExtensionStageEffectSettled && value.criticality == ExtensionCriticalityNonCritical && value.failureMode == ExtensionFailureRecord &&
			(value.determinism == ExtensionDeterministic || value.determinism == ExtensionIdempotent)
	default:
		return false
	}
}

func (value ExtensionDescriptor) identityJSON() ([]byte, error) {
	return json.Marshal(extensionDescriptorWire{
		Key: value.key, Version: value.version, ConfigurationVersion: value.configurationVersion, Order: value.order,
		Kind: value.kind, Criticality: value.criticality, FailureMode: value.failureMode, Determinism: value.determinism, Stage: value.stage,
	})
}

func (value ExtensionDescriptor) Valid() bool {
	if !value.identityValid() || !value.digest.Valid() {
		return false
	}
	raw, err := value.identityJSON()
	return err == nil && value.digest == NewDigest(raw)
}

func (value ExtensionDescriptor) Key() string                       { return value.key }
func (value ExtensionDescriptor) Version() string                   { return value.version }
func (value ExtensionDescriptor) ConfigurationVersion() string      { return value.configurationVersion }
func (value ExtensionDescriptor) Order() int                        { return value.order }
func (value ExtensionDescriptor) Kind() ExtensionKind               { return value.kind }
func (value ExtensionDescriptor) Criticality() ExtensionCriticality { return value.criticality }
func (value ExtensionDescriptor) FailureMode() ExtensionFailureMode { return value.failureMode }
func (value ExtensionDescriptor) Determinism() ExtensionDeterminism { return value.determinism }
func (value ExtensionDescriptor) Stage() ExtensionStage             { return value.stage }
func (value ExtensionDescriptor) Digest() Digest                    { return value.digest }

func (value ExtensionDescriptor) MarshalJSON() ([]byte, error) {
	if !value.Valid() {
		return nil, ErrExtensionDescriptorInvalid
	}
	return json.Marshal(extensionDescriptorWire{
		Key: value.key, Version: value.version, ConfigurationVersion: value.configurationVersion, Order: value.order,
		Kind: value.kind, Criticality: value.criticality, FailureMode: value.failureMode, Determinism: value.determinism, Stage: value.stage, Digest: value.digest,
	})
}

func (value *ExtensionDescriptor) UnmarshalJSON(raw []byte) error {
	if value == nil {
		return ErrExtensionDescriptorInvalid
	}
	var wire extensionDescriptorWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrExtensionDescriptorInvalid, err)
	}
	decoded, err := NewExtensionDescriptor(ExtensionDescriptorSpec{
		Key: wire.Key, Version: wire.Version, ConfigurationVersion: wire.ConfigurationVersion, Order: wire.Order,
		Kind: wire.Kind, Criticality: wire.Criticality, FailureMode: wire.FailureMode, Determinism: wire.Determinism, Stage: wire.Stage,
	})
	if err != nil || decoded.digest != wire.Digest {
		return ErrExtensionDescriptorInvalid
	}
	*value = decoded
	return nil
}
