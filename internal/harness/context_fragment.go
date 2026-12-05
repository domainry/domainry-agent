package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
)

var (
	ErrContextFragmentInvalid = errors.New("context fragment invalid")
	ErrContextTrustEscalation = errors.New("context trust escalation")
	ErrContextBundleInvalid   = errors.New("context bundle invalid")
	ErrContextAdmissionStale  = errors.New("context admission stale")
)

type FragmentID string
type ContextTrust string
type ContextKind string
type ContextOriginClass string

// ContextDataRole and ContextControlRole are internal model-input roles.
// Provider adapters project both to protocol-supported user/data messages,
// but validate their immutable fragments first. Control is code/deployment
// policy that must appear after an assistant turn; data can never use it.
const (
	ContextDataRole    = "data"
	ContextControlRole = "control"
)

const (
	ContextTrustPolicyInstruction ContextTrust = "policy_instruction"
	ContextTrustUntrustedData     ContextTrust = "untrusted_data"
	ContextTrustOpaqueReference   ContextTrust = "opaque_reference"
	ContextTrustSanitizedError    ContextTrust = "sanitized_error"

	ContextKindPolicy    ContextKind = "policy"
	ContextKindInput     ContextKind = "input"
	ContextKindData      ContextKind = "data"
	ContextKindReference ContextKind = "reference"
	ContextKindDerived   ContextKind = "derived"
	ContextKindError     ContextKind = "error"

	ContextOriginCodePolicy       ContextOriginClass = "code_policy"
	ContextOriginDeploymentPolicy ContextOriginClass = "deployment_policy"
	ContextOriginPrincipalInput   ContextOriginClass = "principal_input"
	ContextOriginExternalData     ContextOriginClass = "external_data"
	ContextOriginToolOutput       ContextOriginClass = "tool_output"
	ContextOriginPeerOutput       ContextOriginClass = "peer_output"
	ContextOriginDerivedData      ContextOriginClass = "derived_data"
	ContextOriginOpaqueReference  ContextOriginClass = "opaque_reference"
	ContextOriginSanitizedError   ContextOriginClass = "sanitized_error"
)

func (trust ContextTrust) Valid() bool {
	switch trust {
	case ContextTrustPolicyInstruction, ContextTrustUntrustedData, ContextTrustOpaqueReference, ContextTrustSanitizedError:
		return true
	default:
		return false
	}
}

func (kind ContextKind) Valid() bool {
	switch kind {
	case ContextKindPolicy, ContextKindInput, ContextKindData, ContextKindReference, ContextKindDerived, ContextKindError:
		return true
	default:
		return false
	}
}

func (class ContextOriginClass) Valid() bool {
	switch class {
	case ContextOriginCodePolicy, ContextOriginDeploymentPolicy, ContextOriginPrincipalInput, ContextOriginExternalData,
		ContextOriginToolOutput, ContextOriginPeerOutput, ContextOriginDerivedData, ContextOriginOpaqueReference, ContextOriginSanitizedError:
		return true
	default:
		return false
	}
}

type ContextOrigin struct {
	Class    ContextOriginClass `json:"class"`
	Locator  string             `json:"locator"`
	Revision string             `json:"revision"`
	Digest   Digest             `json:"digest"`
}

func (origin ContextOrigin) Valid() bool {
	return origin.Class.Valid() && stableSnapshotText(origin.Locator, 512) && stableSnapshotText(origin.Revision, 128) && origin.Digest.Valid()
}

type ContextParent struct {
	ID     FragmentID   `json:"id"`
	Digest Digest       `json:"digest"`
	Trust  ContextTrust `json:"trust"`
}

func (parent ContextParent) Valid() bool {
	return stableSnapshotText(string(parent.ID), 255) && parent.Digest.Valid() && parent.Trust.Valid()
}

type ContextFragmentSpec struct {
	ID          FragmentID
	Kind        ContextKind
	Trust       ContextTrust
	Origin      ContextOrigin
	ScopeDigest Digest
	ExpiresAt   int64
}

type contextFragmentWire struct {
	ID            FragmentID      `json:"id"`
	Kind          ContextKind     `json:"kind"`
	Trust         ContextTrust    `json:"trust"`
	Origin        ContextOrigin   `json:"origin"`
	ScopeDigest   Digest          `json:"scope_digest"`
	ExpiresAt     int64           `json:"expires_at,omitempty"`
	Parents       []ContextParent `json:"parents"`
	Payload       InputSnapshot   `json:"payload"`
	LineageDigest Digest          `json:"lineage_digest"`
	Digest        Digest          `json:"digest"`
}

// ContextFragment is immutable and content addressed. Trust is code-owned
// metadata; payload text can never modify it or grant a capability.
type ContextFragment struct {
	id            FragmentID
	kind          ContextKind
	trust         ContextTrust
	origin        ContextOrigin
	scopeDigest   Digest
	expiresAt     int64
	parents       []ContextParent
	payload       InputSnapshot
	lineageDigest Digest
	digest        Digest
}

func FreezeContextFragment(spec ContextFragmentSpec, value any) (ContextFragment, error) {
	return deriveContextFragment(spec, value, nil, false)
}

func DeriveContextFragment(spec ContextFragmentSpec, value any, parents []ContextFragment) (ContextFragment, error) {
	return deriveContextFragment(spec, value, parents, true)
}

func deriveContextFragment(spec ContextFragmentSpec, value any, parents []ContextFragment, derived bool) (ContextFragment, error) {
	payload, err := FreezeInputSnapshot("harness.context-fragment", 1, value)
	if err != nil {
		return ContextFragment{}, fmt.Errorf("%w: payload", ErrContextFragmentInvalid)
	}
	var parentRefs []ContextParent
	if len(parents) > 0 {
		parentRefs = make([]ContextParent, len(parents))
	}
	seen := make(map[FragmentID]bool, len(parents))
	for index, parent := range parents {
		if !parent.Valid() || seen[parent.id] || parent.id == spec.ID {
			return ContextFragment{}, ErrContextFragmentInvalid
		}
		seen[parent.id] = true
		parentRefs[index] = ContextParent{ID: parent.id, Digest: parent.digest, Trust: parent.trust}
		if spec.Trust == ContextTrustPolicyInstruction && parent.trust != ContextTrustPolicyInstruction {
			return ContextFragment{}, ErrContextTrustEscalation
		}
	}
	if derived && len(parents) == 0 || !derived && len(parents) != 0 {
		return ContextFragment{}, ErrContextFragmentInvalid
	}
	fragment := ContextFragment{id: spec.ID, kind: spec.Kind, trust: spec.Trust, origin: spec.Origin, scopeDigest: spec.ScopeDigest, expiresAt: spec.ExpiresAt, parents: parentRefs, payload: payload}
	fragment.lineageDigest, err = fragment.expectedLineageDigest()
	if err != nil {
		return ContextFragment{}, fmt.Errorf("%w: encode lineage: %w", ErrContextFragmentInvalid, err)
	}
	fragment.digest, err = fragment.expectedDigest()
	if err != nil {
		return ContextFragment{}, fmt.Errorf("%w: encode digest: %w", ErrContextFragmentInvalid, err)
	}
	if !fragment.Valid() {
		return ContextFragment{}, ErrContextFragmentInvalid
	}
	return fragment, nil
}

func (fragment ContextFragment) ID() FragmentID         { return fragment.id }
func (fragment ContextFragment) Kind() ContextKind      { return fragment.kind }
func (fragment ContextFragment) Trust() ContextTrust    { return fragment.trust }
func (fragment ContextFragment) Origin() ContextOrigin  { return fragment.origin }
func (fragment ContextFragment) ScopeDigest() Digest    { return fragment.scopeDigest }
func (fragment ContextFragment) ExpiresAt() int64       { return fragment.expiresAt }
func (fragment ContextFragment) Payload() InputSnapshot { return fragment.payload }

// PayloadJSON returns the canonical immutable payload as a read-only string.
// It avoids the byte-copying Payload accessor when a transport immediately
// needs textual JSON; callers cannot mutate the sealed snapshot through it.
func (fragment ContextFragment) PayloadJSON() string   { return string(fragment.payload.payload) }
func (fragment ContextFragment) LineageDigest() Digest { return fragment.lineageDigest }
func (fragment ContextFragment) Digest() Digest        { return fragment.digest }
func (fragment ContextFragment) Parents() []ContextParent {
	return append([]ContextParent(nil), fragment.parents...)
}

// sealed is the hot-path invariant for an immutable ContextFragment. Private
// fields make the value object tamper-proof outside this package; constructors
// and UnmarshalJSON establish the expensive digest and lineage invariants once.
func (fragment ContextFragment) sealed() bool {
	return fragment.digest.Valid() && fragment.lineageDigest.Valid() && fragment.payload.sealed()
}

func (fragment ContextFragment) Valid() bool {
	if !stableSnapshotText(string(fragment.id), 255) || !fragment.kind.Valid() || !fragment.trust.Valid() || !fragment.origin.Valid() || !fragment.scopeDigest.Valid() || fragment.expiresAt < 0 || len(fragment.parents) > 256 || !fragment.payload.Valid() || fragment.payload.Contract() != "harness.context-fragment" {
		return false
	}
	if fragment.trust == ContextTrustPolicyInstruction && fragment.kind != ContextKindPolicy || fragment.kind == ContextKindPolicy && fragment.trust != ContextTrustPolicyInstruction {
		return false
	}
	if fragment.trust == ContextTrustPolicyInstruction && fragment.origin.Class != ContextOriginCodePolicy && fragment.origin.Class != ContextOriginDeploymentPolicy {
		return false
	}
	if fragment.trust == ContextTrustOpaqueReference && fragment.kind != ContextKindReference || fragment.trust == ContextTrustSanitizedError && fragment.kind != ContextKindError {
		return false
	}
	seen := make(map[FragmentID]bool, len(fragment.parents))
	for _, parent := range fragment.parents {
		if !parent.Valid() || parent.ID == fragment.id || seen[parent.ID] || fragment.trust == ContextTrustPolicyInstruction && parent.Trust != ContextTrustPolicyInstruction {
			return false
		}
		seen[parent.ID] = true
	}
	lineage, err := fragment.expectedLineageDigest()
	if err != nil || !fragment.lineageDigest.Valid() || fragment.lineageDigest != lineage {
		return false
	}
	digest, err := fragment.expectedDigest()
	return err == nil && fragment.digest.Valid() && fragment.digest == digest
}

func (fragment ContextFragment) expectedLineageDigest() (Digest, error) {
	raw, err := json.Marshal(struct {
		Origin      ContextOrigin   `json:"origin"`
		ScopeDigest Digest          `json:"scope_digest"`
		Parents     []ContextParent `json:"parents"`
	}{Origin: fragment.origin, ScopeDigest: fragment.scopeDigest, Parents: fragment.parents})
	if err != nil {
		return "", err
	}
	return NewDigest(raw), nil
}

func (fragment ContextFragment) expectedDigest() (Digest, error) {
	raw, err := json.Marshal(struct {
		ID            FragmentID   `json:"id"`
		Kind          ContextKind  `json:"kind"`
		Trust         ContextTrust `json:"trust"`
		ExpiresAt     int64        `json:"expires_at,omitempty"`
		Payload       Digest       `json:"payload_digest"`
		LineageDigest Digest       `json:"lineage_digest"`
	}{ID: fragment.id, Kind: fragment.kind, Trust: fragment.trust, ExpiresAt: fragment.expiresAt, Payload: fragment.payload.Digest(), LineageDigest: fragment.lineageDigest})
	if err != nil {
		return "", err
	}
	return NewDigest(raw), nil
}

func (fragment ContextFragment) MarshalJSON() ([]byte, error) {
	if !fragment.sealed() {
		return nil, ErrContextFragmentInvalid
	}
	return json.Marshal(contextFragmentWire{ID: fragment.id, Kind: fragment.kind, Trust: fragment.trust, Origin: fragment.origin, ScopeDigest: fragment.scopeDigest, ExpiresAt: fragment.expiresAt, Parents: fragment.parents, Payload: fragment.payload, LineageDigest: fragment.lineageDigest, Digest: fragment.digest})
}

func (fragment *ContextFragment) UnmarshalJSON(raw []byte) error {
	if fragment == nil {
		return ErrContextFragmentInvalid
	}
	var wire contextFragmentWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	value := ContextFragment{id: wire.ID, kind: wire.Kind, trust: wire.Trust, origin: wire.Origin, scopeDigest: wire.ScopeDigest, expiresAt: wire.ExpiresAt, parents: append([]ContextParent(nil), wire.Parents...), payload: wire.Payload, lineageDigest: wire.LineageDigest, digest: wire.Digest}
	if !value.Valid() {
		return ErrContextFragmentInvalid
	}
	*fragment = value
	return nil
}

type contextBundleWire struct {
	Fragments []ContextFragment `json:"fragments"`
	Digest    Digest            `json:"digest"`
}

type ContextBundle struct {
	fragments []ContextFragment
	digest    Digest
}

func NewContextBundle(fragments []ContextFragment) (ContextBundle, error) {
	if len(fragments) == 0 || len(fragments) > 512 {
		return ContextBundle{}, ErrContextBundleInvalid
	}
	values := make([]ContextFragment, len(fragments))
	byID := make(map[FragmentID]ContextFragment, len(fragments))
	for index, fragment := range fragments {
		if _, exists := byID[fragment.id]; !fragment.sealed() || exists {
			return ContextBundle{}, ErrContextBundleInvalid
		}
		values[index] = fragment
		byID[fragment.id] = fragment
	}
	for _, fragment := range values {
		for _, parent := range fragment.parents {
			value, found := byID[parent.ID]
			if !found || value.digest != parent.Digest || value.trust != parent.Trust {
				return ContextBundle{}, ErrContextBundleInvalid
			}
		}
	}
	if contextBundleHasCycle(byID) {
		return ContextBundle{}, ErrContextBundleInvalid
	}
	bundle := ContextBundle{fragments: values}
	digest, err := bundle.expectedDigest()
	if err != nil {
		return ContextBundle{}, fmt.Errorf("%w: encode digest: %w", ErrContextBundleInvalid, err)
	}
	bundle.digest = digest
	return bundle, nil
}

func (bundle ContextBundle) Fragments() []ContextFragment {
	return append([]ContextFragment(nil), bundle.fragments...)
}
func (bundle ContextBundle) Len() int       { return len(bundle.fragments) }
func (bundle ContextBundle) Digest() Digest { return bundle.digest }
func (bundle ContextBundle) sealed() bool {
	return len(bundle.fragments) > 0 && len(bundle.fragments) <= 512 && bundle.digest.Valid()
}
func (bundle ContextBundle) Valid() bool {
	for _, fragment := range bundle.fragments {
		if !fragment.Valid() {
			return false
		}
	}
	value, err := NewContextBundle(bundle.fragments)
	return err == nil && value.digest == bundle.digest
}

func (bundle ContextBundle) expectedDigest() (Digest, error) {
	digests := make([]Digest, len(bundle.fragments))
	for index, fragment := range bundle.fragments {
		digests[index] = fragment.digest
	}
	raw, err := json.Marshal(digests)
	if err != nil {
		return "", err
	}
	return NewDigest(raw), nil
}

func (bundle ContextBundle) MarshalJSON() ([]byte, error) {
	if !bundle.sealed() {
		return nil, ErrContextBundleInvalid
	}
	return json.Marshal(contextBundleWire{Fragments: bundle.fragments, Digest: bundle.digest})
}

func (bundle *ContextBundle) UnmarshalJSON(raw []byte) error {
	if bundle == nil {
		return ErrContextBundleInvalid
	}
	var wire contextBundleWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	value, err := NewContextBundle(wire.Fragments)
	if err != nil || value.digest != wire.Digest {
		return ErrContextBundleInvalid
	}
	*bundle = value
	return nil
}

func contextBundleHasCycle(values map[FragmentID]ContextFragment) bool {
	state := make(map[FragmentID]uint8, len(values))
	var visit func(FragmentID) bool
	visit = func(id FragmentID) bool {
		if state[id] == 1 {
			return true
		}
		if state[id] == 2 {
			return false
		}
		state[id] = 1
		for _, parent := range values[id].parents {
			if visit(parent.ID) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	ids := make([]string, 0, len(values))
	for id := range values {
		ids = append(ids, string(id))
	}
	sort.Strings(ids)
	for _, id := range ids {
		if visit(FragmentID(id)) {
			return true
		}
	}
	return false
}

type ContextAdmissionEvidence struct {
	FragmentID         FragmentID `json:"fragment_id"`
	FragmentDigest     Digest     `json:"fragment_digest"`
	ScopeDigest        Digest     `json:"scope_digest"`
	SourceRevision     string     `json:"source_revision"`
	AuthorizationEpoch string     `json:"authorization_epoch"`
	EvaluatedAt        int64      `json:"evaluated_at"`
	ValidUntil         int64      `json:"valid_until"`
}

func (evidence ContextAdmissionEvidence) validFor(fragment ContextFragment) bool {
	return evidence.FragmentID == fragment.id && evidence.FragmentDigest == fragment.digest && evidence.ScopeDigest == fragment.scopeDigest && evidence.SourceRevision == fragment.origin.Revision && stableSnapshotText(evidence.AuthorizationEpoch, 128) && evidence.EvaluatedAt > 0 && evidence.ValidUntil >= evidence.EvaluatedAt && (fragment.expiresAt == 0 || evidence.EvaluatedAt <= fragment.expiresAt && evidence.ValidUntil <= fragment.expiresAt)
}

type admittedContextWire struct {
	Bundle     ContextBundle              `json:"bundle"`
	Evidence   []ContextAdmissionEvidence `json:"evidence"`
	AdmittedAt int64                      `json:"admitted_at"`
	Digest     Digest                     `json:"digest"`
}

type AdmittedContextSnapshot struct {
	bundle     ContextBundle
	evidence   []ContextAdmissionEvidence
	admittedAt int64
	digest     Digest
}

func AdmitContext(bundle ContextBundle, admittedAt int64, evidence []ContextAdmissionEvidence) (AdmittedContextSnapshot, error) {
	if !bundle.sealed() || admittedAt <= 0 || len(evidence) != len(bundle.fragments) {
		return AdmittedContextSnapshot{}, ErrContextAdmissionStale
	}
	byID := make(map[FragmentID]ContextAdmissionEvidence, len(evidence))
	for _, item := range evidence {
		if _, duplicate := byID[item.FragmentID]; duplicate {
			return AdmittedContextSnapshot{}, ErrContextAdmissionStale
		}
		byID[item.FragmentID] = item
	}
	ordered := make([]ContextAdmissionEvidence, len(bundle.fragments))
	for index, fragment := range bundle.fragments {
		item, found := byID[fragment.id]
		if !found || !item.validFor(fragment) || admittedAt < item.EvaluatedAt || admittedAt > item.ValidUntil {
			return AdmittedContextSnapshot{}, ErrContextAdmissionStale
		}
		ordered[index] = item
	}
	snapshot := AdmittedContextSnapshot{bundle: bundle, evidence: ordered, admittedAt: admittedAt}
	raw, err := json.Marshal(struct {
		Bundle     Digest                     `json:"bundle_digest"`
		Evidence   []ContextAdmissionEvidence `json:"evidence"`
		AdmittedAt int64                      `json:"admitted_at"`
	}{Bundle: bundle.digest, Evidence: ordered, AdmittedAt: admittedAt})
	if err != nil {
		return AdmittedContextSnapshot{}, fmt.Errorf("%w: encode digest: %w", ErrContextAdmissionStale, err)
	}
	snapshot.digest = NewDigest(raw)
	return snapshot, nil
}

func (snapshot AdmittedContextSnapshot) Bundle() ContextBundle { return snapshot.bundle }
func (snapshot AdmittedContextSnapshot) Evidence() []ContextAdmissionEvidence {
	return append([]ContextAdmissionEvidence(nil), snapshot.evidence...)
}
func (snapshot AdmittedContextSnapshot) AdmittedAt() int64 { return snapshot.admittedAt }
func (snapshot AdmittedContextSnapshot) Digest() Digest    { return snapshot.digest }

func (snapshot AdmittedContextSnapshot) Valid() bool {
	if !snapshot.bundle.Valid() {
		return false
	}
	value, err := AdmitContext(snapshot.bundle, snapshot.admittedAt, snapshot.evidence)
	return err == nil && value.digest == snapshot.digest
}

func (snapshot AdmittedContextSnapshot) MarshalJSON() ([]byte, error) {
	if !snapshot.Valid() {
		return nil, ErrContextAdmissionStale
	}
	return json.Marshal(admittedContextWire{Bundle: snapshot.bundle, Evidence: snapshot.Evidence(), AdmittedAt: snapshot.admittedAt, Digest: snapshot.digest})
}

func (snapshot *AdmittedContextSnapshot) UnmarshalJSON(raw []byte) error {
	if snapshot == nil {
		return ErrContextAdmissionStale
	}
	var wire admittedContextWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	value, err := AdmitContext(wire.Bundle, wire.AdmittedAt, wire.Evidence)
	if err != nil || value.digest != wire.Digest {
		return ErrContextAdmissionStale
	}
	*snapshot = value
	return nil
}

func ContextScopeDigest(parts ...string) (Digest, error) {
	if len(parts) == 0 || len(parts) > 16 {
		return "", ErrContextFragmentInvalid
	}
	normalized := make([]string, len(parts))
	for index, part := range parts {
		part = strings.TrimSpace(part)
		if !stableSnapshotText(part, 255) {
			return "", ErrContextFragmentInvalid
		}
		normalized[index] = part
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("%w: encode scope: %w", ErrContextFragmentInvalid, err)
	}
	return NewDigest(raw), nil
}
