package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

var ErrEffectCacheIdentityInvalid = errors.New("effect cache identity invalid")

type EffectCacheIdentitySpec struct {
	PrincipalScope     string
	IsolationScope     string
	ParametersDigest   Digest
	LineageDigest      Digest
	SourceRevision     string
	AuthorizationEpoch string
}

type effectCacheIdentityWire struct {
	PrincipalScope     string `json:"actor_key"`
	IsolationScope     string `json:"tenant_key"`
	ParametersDigest   Digest `json:"parameters_digest"`
	LineageDigest      Digest `json:"lineage_digest"`
	SourceRevision     string `json:"source_revision"`
	AuthorizationEpoch string `json:"authorization_epoch"`
}

// EffectCacheIdentity contains every revocation and source-version dimension
// required to reuse a read result safely. Handler version is added by Runtime;
// current authorization is still executed before every lookup.
type EffectCacheIdentity struct {
	principalScope     string
	isolationScope     string
	parametersDigest   Digest
	lineageDigest      Digest
	sourceRevision     string
	authorizationEpoch string
}

func NewEffectCacheIdentity(spec EffectCacheIdentitySpec) (EffectCacheIdentity, error) {
	value := EffectCacheIdentity{
		principalScope: strings.TrimSpace(spec.PrincipalScope), isolationScope: strings.TrimSpace(spec.IsolationScope),
		parametersDigest: spec.ParametersDigest, lineageDigest: spec.LineageDigest,
		sourceRevision: strings.TrimSpace(spec.SourceRevision), authorizationEpoch: strings.TrimSpace(spec.AuthorizationEpoch),
	}
	if !value.Valid() {
		return EffectCacheIdentity{}, ErrEffectCacheIdentityInvalid
	}
	return value, nil
}

func (value EffectCacheIdentity) PrincipalScope() string     { return value.principalScope }
func (value EffectCacheIdentity) IsolationScope() string     { return value.isolationScope }
func (value EffectCacheIdentity) ParametersDigest() Digest   { return value.parametersDigest }
func (value EffectCacheIdentity) LineageDigest() Digest      { return value.lineageDigest }
func (value EffectCacheIdentity) SourceRevision() string     { return value.sourceRevision }
func (value EffectCacheIdentity) AuthorizationEpoch() string { return value.authorizationEpoch }

func (value EffectCacheIdentity) Valid() bool {
	return stableSnapshotText(value.principalScope, 255) && stableSnapshotText(value.isolationScope, 255) && value.parametersDigest.Valid() && value.lineageDigest.Valid() && stableSnapshotText(value.sourceRevision, 255) && stableSnapshotText(value.authorizationEpoch, 255)
}

func (value EffectCacheIdentity) Equal(other EffectCacheIdentity) bool { return value == other }

func (value EffectCacheIdentity) MarshalJSON() ([]byte, error) {
	if !value.Valid() {
		return nil, ErrEffectCacheIdentityInvalid
	}
	return json.Marshal(effectCacheIdentityWire{
		PrincipalScope: value.principalScope, IsolationScope: value.isolationScope, ParametersDigest: value.parametersDigest,
		LineageDigest: value.lineageDigest, SourceRevision: value.sourceRevision, AuthorizationEpoch: value.authorizationEpoch,
	})
}

func (value *EffectCacheIdentity) UnmarshalJSON(raw []byte) error {
	if value == nil {
		return ErrEffectCacheIdentityInvalid
	}
	var wire effectCacheIdentityWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectCacheIdentityInvalid, err)
	}
	decoded, err := NewEffectCacheIdentity(EffectCacheIdentitySpec{
		PrincipalScope: wire.PrincipalScope, IsolationScope: wire.IsolationScope, ParametersDigest: wire.ParametersDigest,
		LineageDigest: wire.LineageDigest, SourceRevision: wire.SourceRevision, AuthorizationEpoch: wire.AuthorizationEpoch,
	})
	if err != nil {
		return err
	}
	*value = decoded
	return nil
}

func cloneOptionalEffectCacheIdentity(value *EffectCacheIdentity) *EffectCacheIdentity {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}
