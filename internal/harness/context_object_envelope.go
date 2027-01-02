package harness

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

const contextObjectManifestKey = "_context"
const contextObjectEnvelopeVersion uint32 = 1

type contextFragmentManifestWire struct {
	Version       uint32          `json:"v"`
	ID            FragmentID      `json:"id"`
	Kind          ContextKind     `json:"kind"`
	Trust         ContextTrust    `json:"trust"`
	Origin        ContextOrigin   `json:"origin"`
	ScopeDigest   Digest          `json:"scope_digest"`
	ExpiresAt     int64           `json:"expires_at,omitempty"`
	Parents       []ContextParent `json:"parents,omitempty"`
	PayloadDigest Digest          `json:"payload_digest"`
	Digest        Digest          `json:"digest"`
}

// ContextObjectEnvelope projects one object-shaped fragment without copying
// its payload. The payload fields remain at the top level for provider tool
// protocols, while _context binds those exact fields to immutable trust,
// origin, scope and lineage metadata.
type ContextObjectEnvelope struct {
	fragment ContextFragment
}

func NewContextObjectEnvelope(fragment ContextFragment) (ContextObjectEnvelope, error) {
	if !fragment.sealed() {
		return ContextObjectEnvelope{}, ErrContextFragmentInvalid
	}
	fields, err := contextObjectFields(fragment.payload.Payload())
	if err != nil {
		return ContextObjectEnvelope{}, fmt.Errorf("%w: object payload: %w", ErrContextFragmentInvalid, err)
	}
	if _, reserved := fields[contextObjectManifestKey]; reserved {
		return ContextObjectEnvelope{}, ErrContextFragmentInvalid
	}
	return ContextObjectEnvelope{fragment: fragment}, nil
}

func (envelope ContextObjectEnvelope) Fragment() ContextFragment {
	return envelope.fragment
}

func (envelope ContextObjectEnvelope) Valid() bool {
	_, err := NewContextObjectEnvelope(envelope.fragment)
	return err == nil
}

func (envelope ContextObjectEnvelope) MarshalJSON() ([]byte, error) {
	if !envelope.fragment.sealed() {
		return nil, ErrContextFragmentInvalid
	}
	fields, err := contextObjectFields(envelope.fragment.payload.Payload())
	if err != nil {
		return nil, fmt.Errorf("encode context object payload: %w", err)
	}
	manifest, err := json.Marshal(contextFragmentManifest(envelope.fragment))
	if err != nil {
		return nil, fmt.Errorf("encode context object manifest: %w", err)
	}
	fields[contextObjectManifestKey] = manifest
	raw, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode context object envelope: %w", err)
	}
	return raw, nil
}

func (envelope *ContextObjectEnvelope) UnmarshalJSON(raw []byte) error {
	if envelope == nil {
		return ErrContextFragmentInvalid
	}
	manifest, payloadRaw, err := decodeContextObject(raw)
	if err != nil {
		return err
	}
	if manifest.Version != contextObjectEnvelopeVersion {
		return ErrContextFragmentInvalid
	}
	payload, err := newCanonicalInputSnapshot("harness.context-fragment", 1, payloadRaw)
	if err != nil || payload.Digest() != manifest.PayloadDigest {
		return ErrContextFragmentInvalid
	}
	fragment := ContextFragment{
		id:          manifest.ID,
		kind:        manifest.Kind,
		trust:       manifest.Trust,
		origin:      manifest.Origin,
		scopeDigest: manifest.ScopeDigest,
		expiresAt:   manifest.ExpiresAt,
		parents:     append([]ContextParent(nil), manifest.Parents...),
		payload:     payload,
		digest:      manifest.Digest,
	}
	fragment.lineageDigest, err = fragment.expectedLineageDigest()
	if err != nil {
		return fmt.Errorf("%w: rebuild object lineage: %w", ErrContextFragmentInvalid, err)
	}
	if !fragment.Valid() {
		return ErrContextFragmentInvalid
	}
	envelope.fragment = fragment
	return nil
}

// A locally encoded envelope round-trips byte for byte through a typed
// manifest and a JSON value tree. Neither representation can emit duplicate
// keys. Any other encoding still needs the strict token-by-token decoder.
func decodeContextObject(raw []byte) (contextFragmentManifestWire, []byte, error) {
	var wire struct {
		Manifest contextFragmentManifestWire `json:"_context"`
	}
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if decoder.Decode(&object) == nil && object[contextObjectManifestKey] != nil && json.Unmarshal(raw, &wire) == nil {
		object[contextObjectManifestKey] = wire.Manifest
		if encoded, err := json.Marshal(object); err == nil && bytes.Equal(encoded, raw) {
			delete(object, contextObjectManifestKey)
			payload, err := json.Marshal(object)
			return wire.Manifest, payload, err
		}
	}

	var manifest contextFragmentManifestWire
	fields, err := contextObjectFields(raw)
	if err != nil {
		return manifest, nil, fmt.Errorf("%w: decode object envelope: %w", ErrContextFragmentInvalid, err)
	}
	manifestRaw, ok := fields[contextObjectManifestKey]
	if !ok {
		return manifest, nil, ErrContextFragmentInvalid
	}
	delete(fields, contextObjectManifestKey)
	if err = json.Unmarshal(manifestRaw, &manifest); err != nil {
		return manifest, nil, fmt.Errorf("%w: decode object manifest: %w", ErrContextFragmentInvalid, err)
	}
	payloadRaw, err := json.Marshal(fields)
	if err != nil {
		return manifest, nil, fmt.Errorf("%w: rebuild object payload: %w", ErrContextFragmentInvalid, err)
	}
	return manifest, payloadRaw, nil
}

// DecodeContextDataFragment validates either supported wire projection for an
// internal data-role message and returns its immutable fragment. Policy
// instructions are deliberately rejected: a caller must never promote a
// data-bearing provider role by smuggling a valid policy fragment through it.
// The returned error is intentionally content-free because this boundary may
// process confidential model context.
func DecodeContextDataFragment(raw []byte) (ContextFragment, error) {
	fragment, err := decodeContextWireFragment(raw)
	if err == nil && fragment.Trust() != ContextTrustPolicyInstruction {
		return fragment, nil
	}
	return ContextFragment{}, ErrContextFragmentInvalid
}

// DecodeContextPolicyFragment admits only code/deployment-owned policy. It is
// used for internal control messages that protocols must serialize below the
// leading system prefix; untrusted data cannot forge this role because the
// manifest digest, trust and origin are recomputed from the exact payload.
func DecodeContextPolicyFragment(raw []byte) (ContextFragment, error) {
	fragment, err := decodeContextWireFragment(raw)
	if err == nil && fragment.Trust() == ContextTrustPolicyInstruction && fragment.Kind() == ContextKindPolicy {
		return fragment, nil
	}
	return ContextFragment{}, ErrContextFragmentInvalid
}

func decodeContextWireFragment(raw []byte) (ContextFragment, error) {
	var envelope ContextObjectEnvelope
	if err := json.Unmarshal(raw, &envelope); err == nil {
		return envelope.Fragment(), nil
	}
	var fragment ContextFragment
	if err := json.Unmarshal(raw, &fragment); err == nil {
		return fragment, nil
	}
	return ContextFragment{}, ErrContextFragmentInvalid
}

func contextFragmentManifest(fragment ContextFragment) contextFragmentManifestWire {
	return contextFragmentManifestWire{
		Version:       contextObjectEnvelopeVersion,
		ID:            fragment.id,
		Kind:          fragment.kind,
		Trust:         fragment.trust,
		Origin:        fragment.origin,
		ScopeDigest:   fragment.scopeDigest,
		ExpiresAt:     fragment.expiresAt,
		Parents:       fragment.parents,
		PayloadDigest: fragment.payload.Digest(),
		Digest:        fragment.digest,
	}
}

func contextObjectFields(raw []byte) (map[string]json.RawMessage, error) {
	canonical, err := canonicalJSON(raw)
	if err != nil {
		return nil, err
	}
	decoder := json.NewDecoder(bytes.NewReader(canonical))
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		if err == nil {
			err = ErrContextFragmentInvalid
		}
		return nil, err
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, ErrContextFragmentInvalid
	}
	return fields, nil
}

func cloneContextFragment(fragment ContextFragment) ContextFragment {
	fragment.parents = append([]ContextParent(nil), fragment.parents...)
	fragment.payload.payload = fragment.payload.Payload()
	return fragment
}
