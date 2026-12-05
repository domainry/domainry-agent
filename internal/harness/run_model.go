package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

const maxSnapshotBytes = 16 << 20

var (
	ErrRunEnvelopeInvalid = errors.New("run envelope invalid")
	ErrSnapshotInvalid    = errors.New("snapshot invalid")
)

type RunID string
type EffectID string
type Digest string

type RunMode string

const (
	RunModeInteractive RunMode = "interactive"
	RunModeTask        RunMode = "task"
	RunModeBackground  RunMode = "background"
	RunModeDelegated   RunMode = "delegated"
)

func (mode RunMode) Valid() bool {
	switch mode {
	case RunModeInteractive, RunModeTask, RunModeBackground, RunModeDelegated:
		return true
	default:
		return false
	}
}

func NewDigest(value []byte) Digest {
	digest := sha256.Sum256(value)
	return Digest(hex.EncodeToString(digest[:]))
}

func (digest Digest) Valid() bool {
	if len(digest) != sha256.Size*2 {
		return false
	}
	for index := 0; index < len(digest); index++ {
		value := digest[index]
		if value < '0' || value > '9' && (value < 'a' || value > 'f') {
			return false
		}
	}
	return true
}

type inputSnapshotWire struct {
	Contract string          `json:"contract"`
	Version  uint32          `json:"version"`
	Digest   Digest          `json:"digest"`
	Payload  json.RawMessage `json:"payload"`
}

// InputSnapshot is an immutable, content-addressed input. Payload always
// returns a copy so a caller cannot mutate the bytes frozen on a Run.
type InputSnapshot struct {
	contract string
	version  uint32
	digest   Digest
	payload  json.RawMessage
}

func FreezeInputSnapshot(contract string, version uint32, value any) (InputSnapshot, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return InputSnapshot{}, fmt.Errorf("%w: encode payload: %w", ErrSnapshotInvalid, err)
	}
	return NewInputSnapshot(contract, version, raw)
}

func NewInputSnapshot(contract string, version uint32, raw []byte) (InputSnapshot, error) {
	if len(raw) == 0 || len(raw) > maxSnapshotBytes {
		return InputSnapshot{}, ErrSnapshotInvalid
	}
	canonical, err := canonicalJSON(raw)
	if err != nil {
		return InputSnapshot{}, ErrSnapshotInvalid
	}
	return newCanonicalInputSnapshot(contract, version, canonical)
}

// newCanonicalInputSnapshot is reserved for JSON emitted by this package. It
// avoids parsing and rebuilding the same canonical value a second time while
// preserving the normal constructor as the only untrusted-byte boundary.
func newCanonicalInputSnapshot(contract string, version uint32, canonical []byte) (InputSnapshot, error) {
	contract = strings.TrimSpace(contract)
	if !stableSnapshotText(contract, 128) || version == 0 || len(canonical) == 0 || len(canonical) > maxSnapshotBytes || !json.Valid(canonical) {
		return InputSnapshot{}, ErrSnapshotInvalid
	}
	return InputSnapshot{contract: contract, version: version, digest: NewDigest(canonical), payload: canonical}, nil
}

func (snapshot InputSnapshot) Contract() string { return snapshot.contract }
func (snapshot InputSnapshot) Version() uint32  { return snapshot.version }
func (snapshot InputSnapshot) Digest() Digest   { return snapshot.digest }
func (snapshot InputSnapshot) SizeBytes() int   { return len(snapshot.payload) }

func (snapshot InputSnapshot) Payload() json.RawMessage {
	return append(json.RawMessage(nil), snapshot.payload...)
}

func (snapshot InputSnapshot) Clone() InputSnapshot {
	snapshot.payload = snapshot.Payload()
	return snapshot
}

// sealed is the inexpensive invariant used after construction. InputSnapshot
// fields are private, so callers can only obtain a non-zero value through a
// constructor or UnmarshalJSON, both of which perform the full content-address
// validation. Valid remains the explicit deep integrity check.
func (snapshot InputSnapshot) sealed() bool {
	return stableSnapshotText(snapshot.contract, 128) && snapshot.version > 0 && len(snapshot.payload) > 0 && len(snapshot.payload) <= maxSnapshotBytes && snapshot.digest.Valid()
}

func (snapshot InputSnapshot) Valid() bool {
	return snapshot.sealed() && snapshot.digest == NewDigest(snapshot.payload) && json.Valid(snapshot.payload)
}

func (snapshot InputSnapshot) MarshalJSON() ([]byte, error) {
	if !snapshot.sealed() {
		return nil, ErrSnapshotInvalid
	}
	return json.Marshal(inputSnapshotWire{Contract: snapshot.contract, Version: snapshot.version, Digest: snapshot.digest, Payload: snapshot.payload})
}

func (snapshot *InputSnapshot) UnmarshalJSON(raw []byte) error {
	if snapshot == nil {
		return ErrSnapshotInvalid
	}
	var wire inputSnapshotWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode snapshot: %w", ErrSnapshotInvalid, err)
	}
	value, err := NewInputSnapshot(wire.Contract, wire.Version, wire.Payload)
	if err != nil || value.digest != wire.Digest {
		return ErrSnapshotInvalid
	}
	*snapshot = value
	return nil
}

type SnapshotRef struct {
	Key     string `json:"key"`
	Version string `json:"version"`
	Digest  Digest `json:"digest"`
}

func (reference SnapshotRef) Valid() bool {
	return stableSnapshotText(reference.Key, 128) && stableSnapshotText(reference.Version, 64) && reference.Digest.Valid()
}

type harnessSpecSnapshotWire struct {
	Digest        Digest       `json:"digest"`
	KernelDigest  Digest       `json:"kernel_digest"`
	HandlerDigest Digest       `json:"handler_digest"`
	ReleaseDigest Digest       `json:"release_digest"`
	Agent         SnapshotRef  `json:"agent"`
	Model         SnapshotRef  `json:"model"`
	ToolCatalog   SnapshotRef  `json:"tool_catalog"`
	MemoryPolicy  MemoryPolicy `json:"memory_policy"`
}

type HarnessSpecSnapshot struct {
	digest        Digest
	kernelDigest  Digest
	handlerDigest Digest
	releaseDigest Digest
	agent         SnapshotRef
	model         SnapshotRef
	toolCatalog   SnapshotRef
	memoryPolicy  MemoryPolicy
}

// CurrentKernelDigest is the immutable identity of the state-machine protocol
// understood by this binary. A breaking Kernel change must change this input;
// active Runs with the previous digest then make startup fail until drained.
func CurrentKernelDigest() Digest {
	return NewDigest([]byte("domainry-agent-harness-kernel/v1"))
}

// DevelopmentReleaseDigest is the explicit identity used by local development
// assemblies that have not registered a formal immutable Release Manifest.
// Formal release assembly must supply its Manifest digest instead.
func DevelopmentReleaseDigest() Digest {
	return NewDigest([]byte("domainry-agent-release/development"))
}

func NewHarnessSpecSnapshot(agent, model, tools SnapshotRef, memoryPolicy MemoryPolicy, handlerDigest Digest) (HarnessSpecSnapshot, error) {
	return NewHarnessSpecSnapshotForRelease(agent, model, tools, memoryPolicy, handlerDigest, DevelopmentReleaseDigest())
}

func NewHarnessSpecSnapshotForRelease(agent, model, tools SnapshotRef, memoryPolicy MemoryPolicy, handlerDigest, releaseDigest Digest) (HarnessSpecSnapshot, error) {
	value := HarnessSpecSnapshot{
		kernelDigest: CurrentKernelDigest(), handlerDigest: handlerDigest, releaseDigest: releaseDigest,
		agent: agent, model: model, toolCatalog: tools, memoryPolicy: memoryPolicy.Clone(),
	}
	if !agent.Valid() || !model.Valid() || !tools.Valid() || !memoryPolicy.Valid() || !handlerDigest.Valid() || !releaseDigest.Valid() {
		return HarnessSpecSnapshot{}, ErrSnapshotInvalid
	}
	var err error
	value.digest, err = value.expectedDigest()
	if err != nil {
		return HarnessSpecSnapshot{}, fmt.Errorf("%w: encode Harness spec: %w", ErrSnapshotInvalid, err)
	}
	return value, nil
}

func (snapshot HarnessSpecSnapshot) Digest() Digest        { return snapshot.digest }
func (snapshot HarnessSpecSnapshot) KernelDigest() Digest  { return snapshot.kernelDigest }
func (snapshot HarnessSpecSnapshot) HandlerDigest() Digest { return snapshot.handlerDigest }
func (snapshot HarnessSpecSnapshot) ReleaseDigest() Digest { return snapshot.releaseDigest }
func (snapshot HarnessSpecSnapshot) Agent() SnapshotRef    { return snapshot.agent }
func (snapshot HarnessSpecSnapshot) Model() SnapshotRef    { return snapshot.model }
func (snapshot HarnessSpecSnapshot) ToolCatalog() SnapshotRef {
	return snapshot.toolCatalog
}
func (snapshot HarnessSpecSnapshot) MemoryPolicy() MemoryPolicy {
	return snapshot.memoryPolicy.Clone()
}

func (snapshot HarnessSpecSnapshot) Valid() bool {
	if !snapshot.kernelDigest.Valid() || !snapshot.handlerDigest.Valid() || !snapshot.releaseDigest.Valid() || !snapshot.agent.Valid() || !snapshot.model.Valid() || !snapshot.toolCatalog.Valid() || !snapshot.memoryPolicy.Valid() || !snapshot.digest.Valid() {
		return false
	}
	digest, err := snapshot.expectedDigest()
	return err == nil && snapshot.digest == digest
}

func (snapshot HarnessSpecSnapshot) expectedDigest() (Digest, error) {
	raw, err := json.Marshal(struct {
		KernelDigest  Digest       `json:"kernel_digest"`
		HandlerDigest Digest       `json:"handler_digest"`
		ReleaseDigest Digest       `json:"release_digest"`
		Agent         SnapshotRef  `json:"agent"`
		Model         SnapshotRef  `json:"model"`
		ToolCatalog   SnapshotRef  `json:"tool_catalog"`
		MemoryPolicy  MemoryPolicy `json:"memory_policy"`
	}{KernelDigest: snapshot.kernelDigest, HandlerDigest: snapshot.handlerDigest, ReleaseDigest: snapshot.releaseDigest, Agent: snapshot.agent, Model: snapshot.model, ToolCatalog: snapshot.toolCatalog, MemoryPolicy: snapshot.memoryPolicy})
	if err != nil {
		return "", err
	}
	return NewDigest(raw), nil
}

func (snapshot HarnessSpecSnapshot) MarshalJSON() ([]byte, error) {
	if !snapshot.Valid() {
		return nil, ErrSnapshotInvalid
	}
	return json.Marshal(harnessSpecSnapshotWire{
		Digest: snapshot.digest, KernelDigest: snapshot.kernelDigest, HandlerDigest: snapshot.handlerDigest, ReleaseDigest: snapshot.releaseDigest,
		Agent: snapshot.agent, Model: snapshot.model, ToolCatalog: snapshot.toolCatalog, MemoryPolicy: snapshot.memoryPolicy,
	})
}

func (snapshot *HarnessSpecSnapshot) UnmarshalJSON(raw []byte) error {
	if snapshot == nil {
		return ErrSnapshotInvalid
	}
	var wire harnessSpecSnapshotWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode Harness spec: %w", ErrSnapshotInvalid, err)
	}
	value, err := NewHarnessSpecSnapshotForRelease(wire.Agent, wire.Model, wire.ToolCatalog, wire.MemoryPolicy, wire.HandlerDigest, wire.ReleaseDigest)
	if err != nil || wire.KernelDigest != CurrentKernelDigest() || value.kernelDigest != wire.KernelDigest || value.digest != wire.Digest {
		return ErrSnapshotInvalid
	}
	*snapshot = value
	return nil
}

type runPolicySnapshotWire struct {
	Revision     string        `json:"revision"`
	Digest       Digest        `json:"digest"`
	RetryPolicy  RetryPolicy   `json:"retry_policy"`
	BudgetPolicy BudgetPolicy  `json:"budget_policy"`
	MemoryPolicy MemoryPolicy  `json:"memory_policy"`
	Snapshot     InputSnapshot `json:"snapshot"`
}

type RunPolicySnapshot struct {
	revision     string
	digest       Digest
	retryPolicy  RetryPolicy
	budgetPolicy BudgetPolicy
	memoryPolicy MemoryPolicy
	snapshot     InputSnapshot
}

func NewRunPolicySnapshot(revision string, value any, memoryPolicy MemoryPolicy) (RunPolicySnapshot, error) {
	return NewRunPolicySnapshotWithRetryPolicy(revision, value, NoRetryPolicy(), memoryPolicy)
}

func NewRunPolicySnapshotWithRetryPolicy(revision string, value any, retryPolicy RetryPolicy, memoryPolicy MemoryPolicy) (RunPolicySnapshot, error) {
	return NewRunPolicySnapshotWithPolicies(revision, value, retryPolicy, UnlimitedBudgetPolicy(), memoryPolicy)
}

func NewRunPolicySnapshotWithPolicies(revision string, value any, retryPolicy RetryPolicy, budgetPolicy BudgetPolicy, memoryPolicy MemoryPolicy) (RunPolicySnapshot, error) {
	revision = strings.TrimSpace(revision)
	if !stableSnapshotText(revision, 128) || !retryPolicy.Valid() || !budgetPolicy.Valid() || !memoryPolicy.Valid() {
		return RunPolicySnapshot{}, ErrSnapshotInvalid
	}
	snapshot, err := FreezeInputSnapshot("harness.run-policy", 1, value)
	if err != nil {
		return RunPolicySnapshot{}, err
	}
	return newRunPolicySnapshot(revision, snapshot, retryPolicy, budgetPolicy, memoryPolicy)
}

func (snapshot RunPolicySnapshot) Revision() string           { return snapshot.revision }
func (snapshot RunPolicySnapshot) Digest() Digest             { return snapshot.digest }
func (snapshot RunPolicySnapshot) RetryPolicy() RetryPolicy   { return snapshot.retryPolicy }
func (snapshot RunPolicySnapshot) BudgetPolicy() BudgetPolicy { return snapshot.budgetPolicy }
func (snapshot RunPolicySnapshot) MemoryPolicy() MemoryPolicy { return snapshot.memoryPolicy.Clone() }
func (snapshot RunPolicySnapshot) Snapshot() InputSnapshot    { return snapshot.snapshot.Clone() }

func (snapshot RunPolicySnapshot) Valid() bool {
	if !stableSnapshotText(snapshot.revision, 128) || !snapshot.digest.Valid() || !snapshot.retryPolicy.Valid() || !snapshot.budgetPolicy.Valid() || !snapshot.memoryPolicy.Valid() || !snapshot.snapshot.Valid() || snapshot.snapshot.Contract() != "harness.run-policy" {
		return false
	}
	digest, err := snapshot.expectedDigest()
	return err == nil && snapshot.digest == digest
}

func (snapshot RunPolicySnapshot) Clone() RunPolicySnapshot {
	snapshot.snapshot = snapshot.snapshot.Clone()
	snapshot.memoryPolicy = snapshot.memoryPolicy.Clone()
	return snapshot
}

func (snapshot RunPolicySnapshot) MarshalJSON() ([]byte, error) {
	if !snapshot.Valid() {
		return nil, ErrSnapshotInvalid
	}
	return json.Marshal(runPolicySnapshotWire{Revision: snapshot.revision, Digest: snapshot.digest, RetryPolicy: snapshot.retryPolicy, BudgetPolicy: snapshot.budgetPolicy, MemoryPolicy: snapshot.memoryPolicy, Snapshot: snapshot.snapshot})
}

func (snapshot *RunPolicySnapshot) UnmarshalJSON(raw []byte) error {
	if snapshot == nil {
		return ErrSnapshotInvalid
	}
	var wire runPolicySnapshotWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode Run policy: %w", ErrSnapshotInvalid, err)
	}
	value, err := newRunPolicySnapshot(wire.Revision, wire.Snapshot, wire.RetryPolicy, wire.BudgetPolicy, wire.MemoryPolicy)
	if err != nil || value.digest != wire.Digest {
		return ErrSnapshotInvalid
	}
	*snapshot = value
	return nil
}

func newRunPolicySnapshot(revision string, snapshot InputSnapshot, retryPolicy RetryPolicy, budgetPolicy BudgetPolicy, memoryPolicy MemoryPolicy) (RunPolicySnapshot, error) {
	revision = strings.TrimSpace(revision)
	if !stableSnapshotText(revision, 128) || !retryPolicy.Valid() || !budgetPolicy.Valid() || !memoryPolicy.Valid() || !snapshot.Valid() || snapshot.Contract() != "harness.run-policy" {
		return RunPolicySnapshot{}, ErrSnapshotInvalid
	}
	value := RunPolicySnapshot{revision: revision, retryPolicy: retryPolicy, budgetPolicy: budgetPolicy, memoryPolicy: memoryPolicy.Clone(), snapshot: snapshot.Clone()}
	var err error
	value.digest, err = value.expectedDigest()
	if err != nil {
		return RunPolicySnapshot{}, fmt.Errorf("%w: encode Run policy identity: %w", ErrSnapshotInvalid, err)
	}
	return value, nil
}

func (snapshot RunPolicySnapshot) expectedDigest() (Digest, error) {
	raw, err := json.Marshal(struct {
		Revision       string       `json:"revision"`
		RetryPolicy    RetryPolicy  `json:"retry_policy"`
		BudgetPolicy   BudgetPolicy `json:"budget_policy"`
		MemoryPolicy   MemoryPolicy `json:"memory_policy"`
		SnapshotDigest Digest       `json:"snapshot_digest"`
	}{Revision: snapshot.revision, RetryPolicy: snapshot.retryPolicy, BudgetPolicy: snapshot.budgetPolicy, MemoryPolicy: snapshot.memoryPolicy, SnapshotDigest: snapshot.snapshot.Digest()})
	if err != nil {
		return "", err
	}
	return NewDigest(raw), nil
}

type RunRelationKind string

const (
	// RunRelationSource records immutable provenance only. It never admits,
	// joins, cancels or settles the referenced Run as a supervised child.
	RunRelationSource RunRelationKind = "source"
	// RunRelationSupervised is an active parent/child relationship governed by
	// the frozen supervision policy.
	RunRelationSupervised RunRelationKind = "supervised"
)

func (kind RunRelationKind) Valid() bool {
	return kind == RunRelationSource || kind == RunRelationSupervised
}

type RunReference struct {
	Kind               RunRelationKind    `json:"kind"`
	Namespace          string             `json:"namespace"`
	ScopeKey           string             `json:"scope_key"`
	RunID              RunID              `json:"run_id"`
	EffectID           EffectID           `json:"effect_id"`
	DelegatedCostUnits int64              `json:"delegated_cost_units,omitempty"`
	Supervision        *SupervisionPolicy `json:"supervision,omitempty"`
}

func (reference RunReference) Valid() bool {
	if !reference.Kind.Valid() || !stableSnapshotText(reference.Namespace, 64) || !stableSnapshotText(reference.ScopeKey, 255) ||
		!stableSnapshotText(string(reference.RunID), 255) || !stableSnapshotText(string(reference.EffectID), 255) {
		return false
	}
	if reference.Kind == RunRelationSource {
		return reference.Supervision == nil && reference.DelegatedCostUnits == 0
	}
	return reference.Supervision != nil && reference.Supervision.Valid() && reference.DelegatedCostUnits >= 1 && reference.DelegatedCostUnits <= reference.Supervision.MaxDelegatedCostUnits()
}

func (reference RunReference) Clone() RunReference {
	if reference.Supervision != nil {
		supervision := *reference.Supervision
		reference.Supervision = &supervision
	}
	return reference
}

func (reference RunReference) Equal(other RunReference) bool {
	if reference.Kind != other.Kind || reference.Namespace != other.Namespace || reference.ScopeKey != other.ScopeKey ||
		reference.RunID != other.RunID || reference.EffectID != other.EffectID || reference.DelegatedCostUnits != other.DelegatedCostUnits {
		return false
	}
	if reference.Supervision == nil || other.Supervision == nil {
		return reference.Supervision == nil && other.Supervision == nil
	}
	return *reference.Supervision == *other.Supervision
}

type runEnvelopeWire struct {
	ID     RunID               `json:"id"`
	Mode   RunMode             `json:"mode"`
	Input  InputSnapshot       `json:"input"`
	Spec   HarnessSpecSnapshot `json:"spec"`
	Policy RunPolicySnapshot   `json:"policy"`
	Parent *RunReference       `json:"parent,omitempty"`
}

type RunEnvelope struct {
	id     RunID
	mode   RunMode
	input  InputSnapshot
	spec   HarnessSpecSnapshot
	policy RunPolicySnapshot
	parent *RunReference
}

func NewRunEnvelope(id RunID, mode RunMode, input InputSnapshot, spec HarnessSpecSnapshot, policy RunPolicySnapshot, parent *RunReference) (RunEnvelope, error) {
	envelope := RunEnvelope{id: id, mode: mode, input: input.Clone(), spec: spec, policy: policy.Clone()}
	if parent != nil {
		copy := parent.Clone()
		envelope.parent = &copy
	}
	if err := envelope.Validate(); err != nil {
		return RunEnvelope{}, err
	}
	return envelope, nil
}

func (envelope RunEnvelope) ID() RunID                 { return envelope.id }
func (envelope RunEnvelope) Mode() RunMode             { return envelope.mode }
func (envelope RunEnvelope) Input() InputSnapshot      { return envelope.input.Clone() }
func (envelope RunEnvelope) Spec() HarnessSpecSnapshot { return envelope.spec }
func (envelope RunEnvelope) Policy() RunPolicySnapshot { return envelope.policy.Clone() }
func (envelope RunEnvelope) Parent() *RunReference {
	if envelope.parent == nil {
		return nil
	}
	parent := envelope.parent.Clone()
	return &parent
}

func (envelope RunEnvelope) Validate() error {
	if !stableSnapshotText(string(envelope.id), 255) || !envelope.mode.Valid() || !envelope.input.Valid() || !envelope.spec.Valid() || !envelope.policy.Valid() || !envelope.policy.memoryPolicy.Narrows(envelope.spec.memoryPolicy) {
		return ErrRunEnvelopeInvalid
	}
	if envelope.parent != nil && (!envelope.parent.Valid() || envelope.parent.RunID == envelope.id) {
		return ErrRunEnvelopeInvalid
	}
	return nil
}

func (envelope RunEnvelope) Clone() RunEnvelope {
	out := envelope
	out.input = envelope.input.Clone()
	out.policy = envelope.policy.Clone()
	if envelope.parent != nil {
		parent := envelope.parent.Clone()
		out.parent = &parent
	}
	return out
}

func (envelope RunEnvelope) Equal(other RunEnvelope) bool {
	if envelope.id != other.id || envelope.mode != other.mode || envelope.input.Contract() != other.input.Contract() || envelope.input.Version() != other.input.Version() || envelope.input.Digest() != other.input.Digest() || envelope.spec.digest != other.spec.digest || envelope.policy.digest != other.policy.digest {
		return false
	}
	if envelope.parent == nil || other.parent == nil {
		return envelope.parent == nil && other.parent == nil
	}
	return envelope.parent.Equal(*other.parent)
}

func (envelope RunEnvelope) MarshalJSON() ([]byte, error) {
	if err := envelope.Validate(); err != nil {
		return nil, err
	}
	return json.Marshal(runEnvelopeWire{ID: envelope.id, Mode: envelope.mode, Input: envelope.input, Spec: envelope.spec, Policy: envelope.policy, Parent: envelope.Parent()})
}

func (envelope *RunEnvelope) UnmarshalJSON(raw []byte) error {
	if envelope == nil {
		return ErrRunEnvelopeInvalid
	}
	var wire runEnvelopeWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode Run envelope: %w", ErrRunEnvelopeInvalid, err)
	}
	value, err := NewRunEnvelope(wire.ID, wire.Mode, wire.Input, wire.Spec, wire.Policy, wire.Parent)
	if err != nil {
		return err
	}
	*envelope = value
	return nil
}

func stableSnapshotText(value string, limit int) bool {
	if value == "" || len(value) > limit || !utf8.ValidString(value) || strings.TrimSpace(value) != value {
		return false
	}
	for _, character := range value {
		if character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

func canonicalJSON(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeJSONValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err = decoder.Token(); err != io.EOF {
		if err == nil {
			return nil, errors.New("multiple JSON values")
		}
		return nil, err
	}
	return json.Marshal(value)
}

func decodeJSONValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, composite := token.(json.Delim)
	if !composite {
		return token, nil
	}
	switch delimiter {
	case '{':
		object := map[string]any{}
		for decoder.More() {
			keyToken, keyErr := decoder.Token()
			if keyErr != nil {
				return nil, keyErr
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, errors.New("object key is not a string")
			}
			if _, duplicate := object[key]; duplicate {
				return nil, errors.New("duplicate object key")
			}
			value, valueErr := decodeJSONValue(decoder)
			if valueErr != nil {
				return nil, valueErr
			}
			object[key] = value
		}
		closing, closeErr := decoder.Token()
		if closeErr != nil || closing != json.Delim('}') {
			return nil, errors.New("object is not closed")
		}
		return object, nil
	case '[':
		array := []any{}
		for decoder.More() {
			value, valueErr := decodeJSONValue(decoder)
			if valueErr != nil {
				return nil, valueErr
			}
			array = append(array, value)
		}
		closing, closeErr := decoder.Token()
		if closeErr != nil || closing != json.Delim(']') {
			return nil, errors.New("array is not closed")
		}
		return array, nil
	default:
		return nil, errors.New("unexpected JSON delimiter")
	}
}
