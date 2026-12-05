package ports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
)

var (
	ErrEffectDescriptorInvalid    = errors.New("effect descriptor invalid")
	ErrEffectRegistryInvalid      = errors.New("effect registry invalid")
	ErrEffectHandlerNotFound      = errors.New("effect handler not found")
	ErrEffectCapabilityMismatch   = errors.New("effect handler capability mismatch")
	ErrEffectHandlerResultInvalid = errors.New("effect handler result invalid")
	ErrEffectExecutionInvalid     = errors.New("effect execution error invalid")
	ErrEffectExecutionDeferred    = errors.New("effect execution deferred")
)

type EffectMutability = harness.EffectMutability
type EffectIdempotency string
type EffectCancellation string
type EffectTimeout string

const (
	EffectMutabilityRead  = harness.EffectMutabilityRead
	EffectMutabilityWrite = harness.EffectMutabilityWrite

	EffectIdempotencyNone      EffectIdempotency = "none"
	EffectIdempotencyNatural   EffectIdempotency = "natural"
	EffectIdempotencyKey       EffectIdempotency = "key"
	EffectIdempotencyReconcile EffectIdempotency = "reconcile"

	EffectCancellationBeforeCommit EffectCancellation = "before_commit"
	EffectCancellationCooperative  EffectCancellation = "cooperative"
	EffectCancellationUncertain    EffectCancellation = "uncertain_after_commit"

	EffectTimeoutFailedBeforeCommit EffectTimeout = "failed_before_commit"
	EffectTimeoutCooperative        EffectTimeout = "cooperative"
	EffectTimeoutUncertain          EffectTimeout = "uncertain_after_commit"
)

func (value EffectIdempotency) valid() bool {
	return value == EffectIdempotencyNone || value == EffectIdempotencyNatural || value == EffectIdempotencyKey || value == EffectIdempotencyReconcile
}
func (value EffectCancellation) valid() bool {
	return value == EffectCancellationBeforeCommit || value == EffectCancellationCooperative || value == EffectCancellationUncertain
}
func (value EffectTimeout) valid() bool {
	return value == EffectTimeoutFailedBeforeCommit || value == EffectTimeoutCooperative || value == EffectTimeoutUncertain
}

type EffectDescriptorSpec struct {
	Kind                     harness.EffectKind
	HandlerKey               string
	Version                  string
	ResourcePool             harness.EffectResourcePool
	ResourceClass            string
	ExecutionTimeoutMillis   int64
	MaxInputBytes            int
	MaxAuthorizationBytes    int
	MaxPlanBytes             int
	MaxResultBytes           int
	CPUTimeMilliseconds      int64
	MemoryBytes              int64
	FilesystemPolicy         harness.EffectFilesystemPolicy
	NetworkPolicy            harness.EffectNetworkPolicy
	Mutability               EffectMutability
	Idempotency              EffectIdempotency
	CommitPoint              string
	Cancellation             EffectCancellation
	Timeout                  EffectTimeout
	SupportsInspect          bool
	SupportsReconcile        bool
	SupportsCompensate       bool
	SupportsBatchPrepare     bool
	SupportsBatchExecute     bool
	SupportsBatchInspect     bool
	SupportsBatchReconcile   bool
	SupportsBatchCompensate  bool
	Cacheable                bool
	SupportsCommutativeWrite bool
}

func compileEffectExecutionBoundary(spec EffectDescriptorSpec) (harness.EffectExecutionBoundary, error) {
	pool := spec.ResourcePool
	if !pool.Valid() {
		switch spec.Kind {
		case harness.EffectKindModel:
			pool = harness.EffectResourcePoolModel
		case harness.EffectKindCode:
			pool = harness.EffectResourcePoolCode
		case harness.EffectKindInteraction, harness.EffectKindConfirmation:
			pool = harness.EffectResourcePoolInteraction
		default:
			pool = harness.EffectResourcePoolReadTool
			if spec.Mutability == EffectMutabilityWrite {
				pool = harness.EffectResourcePoolWriteTool
			}
		}
	}
	timeout := spec.ExecutionTimeoutMillis
	if timeout == 0 {
		timeout = 30_000
		if pool == harness.EffectResourcePoolModel {
			timeout = 120_000
		}
	}
	const maximumSnapshotBytes = 16 << 20
	maxInput, maxAuthorization, maxPlan, maxResult := spec.MaxInputBytes, spec.MaxAuthorizationBytes, spec.MaxPlanBytes, spec.MaxResultBytes
	if maxInput == 0 {
		maxInput = maximumSnapshotBytes
	}
	if maxAuthorization == 0 {
		maxAuthorization = maximumSnapshotBytes
	}
	if maxPlan == 0 {
		maxPlan = maximumSnapshotBytes
	}
	if maxResult == 0 {
		maxResult = maximumSnapshotBytes
	}
	filesystem, network := spec.FilesystemPolicy, spec.NetworkPolicy
	if filesystem == "" {
		filesystem = harness.EffectFilesystemNone
	}
	if network == "" {
		switch pool {
		case harness.EffectResourcePoolModel:
			network = harness.EffectNetworkConfiguredEndpoint
		case harness.EffectResourcePoolReadTool, harness.EffectResourcePoolWriteTool:
			network = harness.EffectNetworkHostPolicy
		default:
			network = harness.EffectNetworkNone
		}
	}
	cpu, memory := spec.CPUTimeMilliseconds, spec.MemoryBytes
	if pool == harness.EffectResourcePoolCode {
		if cpu == 0 {
			cpu = timeout
		}
		if memory == 0 {
			memory = 256 << 20
		}
	}
	return harness.NewEffectExecutionBoundary(harness.EffectExecutionBoundarySpec{
		ResourcePool: string(pool), ResourceClass: spec.ResourceClass, TimeoutMilliseconds: timeout,
		MaxInputBytes: maxInput, MaxAuthorizationBytes: maxAuthorization, MaxPlanBytes: maxPlan, MaxResultBytes: maxResult,
		CPUTimeMilliseconds: cpu, MemoryBytes: memory, FilesystemPolicy: filesystem, NetworkPolicy: network,
	})
}

type effectDescriptorWire struct {
	Kind                     harness.EffectKind              `json:"kind"`
	HandlerKey               string                          `json:"handler_key"`
	Version                  string                          `json:"version"`
	Boundary                 harness.EffectExecutionBoundary `json:"execution_boundary"`
	Mutability               EffectMutability                `json:"mutability"`
	Idempotency              EffectIdempotency               `json:"idempotency"`
	CommitPoint              string                          `json:"commit_point"`
	Cancellation             EffectCancellation              `json:"cancellation"`
	Timeout                  EffectTimeout                   `json:"timeout"`
	SupportsInspect          bool                            `json:"supports_inspect"`
	SupportsReconcile        bool                            `json:"supports_reconcile"`
	SupportsCompensate       bool                            `json:"supports_compensate"`
	SupportsBatchPrepare     bool                            `json:"supports_batch_prepare"`
	SupportsBatchExecute     bool                            `json:"supports_batch_execute"`
	SupportsBatchInspect     bool                            `json:"supports_batch_inspect"`
	SupportsBatchReconcile   bool                            `json:"supports_batch_reconcile"`
	SupportsBatchCompensate  bool                            `json:"supports_batch_compensate"`
	Cacheable                bool                            `json:"cacheable"`
	SupportsCommutativeWrite bool                            `json:"supports_commutative_write"`
	Digest                   harness.Digest                  `json:"digest"`
}

// EffectDescriptor is immutable registration data compiled at startup.
// Runtime dispatch never uses a product tool name as a Registry key.
type EffectDescriptor struct {
	kind                     harness.EffectKind
	handlerKey               string
	version                  string
	boundary                 harness.EffectExecutionBoundary
	mutability               EffectMutability
	idempotency              EffectIdempotency
	commitPoint              string
	cancellation             EffectCancellation
	timeout                  EffectTimeout
	supportsInspect          bool
	supportsReconcile        bool
	supportsCompensate       bool
	supportsBatchPrepare     bool
	supportsBatchExecute     bool
	supportsBatchInspect     bool
	supportsBatchReconcile   bool
	supportsBatchCompensate  bool
	cacheable                bool
	supportsCommutativeWrite bool
	digest                   harness.Digest
}

func NewEffectDescriptor(spec EffectDescriptorSpec) (EffectDescriptor, error) {
	boundary, err := compileEffectExecutionBoundary(spec)
	if err != nil {
		return EffectDescriptor{}, ErrEffectDescriptorInvalid
	}
	value := EffectDescriptor{
		kind: spec.Kind, handlerKey: strings.TrimSpace(spec.HandlerKey), version: strings.TrimSpace(spec.Version),
		boundary: boundary, mutability: spec.Mutability, idempotency: spec.Idempotency,
		commitPoint: strings.TrimSpace(spec.CommitPoint), cancellation: spec.Cancellation, timeout: spec.Timeout,
		supportsInspect: spec.SupportsInspect, supportsReconcile: spec.SupportsReconcile, supportsCompensate: spec.SupportsCompensate,
		supportsBatchPrepare: spec.SupportsBatchPrepare, supportsBatchExecute: spec.SupportsBatchExecute,
		supportsBatchInspect: spec.SupportsBatchInspect, supportsBatchReconcile: spec.SupportsBatchReconcile, supportsBatchCompensate: spec.SupportsBatchCompensate,
		cacheable:                spec.Cacheable,
		supportsCommutativeWrite: spec.SupportsCommutativeWrite,
	}
	if !value.identityValid() {
		return EffectDescriptor{}, ErrEffectDescriptorInvalid
	}
	raw, err := value.identityJSON()
	if err != nil {
		return EffectDescriptor{}, fmt.Errorf("%w: encode identity: %w", ErrEffectDescriptorInvalid, err)
	}
	value.digest = harness.NewDigest(raw)
	return value, nil
}

func (descriptor EffectDescriptor) Kind() harness.EffectKind { return descriptor.kind }
func (descriptor EffectDescriptor) HandlerKey() string       { return descriptor.handlerKey }
func (descriptor EffectDescriptor) Version() string          { return descriptor.version }
func (descriptor EffectDescriptor) ResourcePool() harness.EffectResourcePool {
	return descriptor.boundary.ResourcePool()
}
func (descriptor EffectDescriptor) ResourceClass() string { return descriptor.boundary.ResourceClass() }
func (descriptor EffectDescriptor) ExecutionBoundary() harness.EffectExecutionBoundary {
	return descriptor.boundary
}
func (descriptor EffectDescriptor) Mutability() EffectMutability {
	return descriptor.mutability
}
func (descriptor EffectDescriptor) Idempotency() EffectIdempotency { return descriptor.idempotency }
func (descriptor EffectDescriptor) CommitPoint() string            { return descriptor.commitPoint }
func (descriptor EffectDescriptor) Cancellation() EffectCancellation {
	return descriptor.cancellation
}
func (descriptor EffectDescriptor) Timeout() EffectTimeout   { return descriptor.timeout }
func (descriptor EffectDescriptor) SupportsInspect() bool    { return descriptor.supportsInspect }
func (descriptor EffectDescriptor) SupportsReconcile() bool  { return descriptor.supportsReconcile }
func (descriptor EffectDescriptor) SupportsCompensate() bool { return descriptor.supportsCompensate }
func (descriptor EffectDescriptor) SupportsBatchPrepare() bool {
	return descriptor.supportsBatchPrepare
}
func (descriptor EffectDescriptor) SupportsBatchExecute() bool {
	return descriptor.supportsBatchExecute
}
func (descriptor EffectDescriptor) SupportsBatchInspect() bool {
	return descriptor.supportsBatchInspect
}
func (descriptor EffectDescriptor) SupportsBatchReconcile() bool {
	return descriptor.supportsBatchReconcile
}
func (descriptor EffectDescriptor) SupportsBatchCompensate() bool {
	return descriptor.supportsBatchCompensate
}
func (descriptor EffectDescriptor) Cacheable() bool { return descriptor.cacheable }
func (descriptor EffectDescriptor) SupportsCommutativeWrite() bool {
	return descriptor.supportsCommutativeWrite
}
func (descriptor EffectDescriptor) Digest() harness.Digest { return descriptor.digest }

func (descriptor EffectDescriptor) Accepts(effect harness.PreparedEffect) bool {
	if !descriptor.Valid() || !effect.Valid() || effect.DescriptorDigest() != descriptor.digest {
		return false
	}
	request := effect.Request()
	return request.Kind == descriptor.kind && request.HandlerKey == descriptor.handlerKey && request.HandlerVersion == descriptor.version && effect.ExecutionBoundary().Equal(descriptor.boundary)
}

// AutomaticRetrySafe is a descriptor fact, not a Runtime guess. A write with
// neither a key nor reconciliation support must never be blindly repeated.
func (descriptor EffectDescriptor) AutomaticRetrySafe() bool {
	if !descriptor.Valid() {
		return false
	}
	if descriptor.mutability == EffectMutabilityRead {
		return descriptor.idempotency != EffectIdempotencyNone
	}
	return descriptor.idempotency == EffectIdempotencyKey || descriptor.idempotency == EffectIdempotencyReconcile && descriptor.supportsReconcile
}

func (descriptor EffectDescriptor) identityValid() bool {
	return descriptor.kind.Valid() && stableEffectText(descriptor.handlerKey, 128) && stableEffectText(descriptor.version, 64) &&
		descriptor.boundary.Valid() && descriptor.mutability.Valid() && descriptor.idempotency.valid() &&
		stableEffectText(descriptor.commitPoint, 128) && descriptor.cancellation.valid() && descriptor.timeout.valid() &&
		!(descriptor.mutability == EffectMutabilityWrite && descriptor.idempotency == EffectIdempotencyNatural) &&
		!(descriptor.supportsCompensate && descriptor.mutability != EffectMutabilityWrite) &&
		(!descriptor.supportsCompensate || descriptor.supportsInspect || descriptor.supportsReconcile) &&
		(!descriptor.supportsBatchInspect || descriptor.supportsInspect) &&
		(!descriptor.supportsBatchReconcile || descriptor.supportsReconcile) &&
		(!descriptor.supportsBatchCompensate || descriptor.supportsCompensate) &&
		(!descriptor.cacheable || descriptor.mutability == EffectMutabilityRead) &&
		(!descriptor.supportsCommutativeWrite || descriptor.mutability == EffectMutabilityWrite && descriptor.supportsBatchExecute)
}

func (descriptor EffectDescriptor) Valid() bool {
	if !descriptor.identityValid() || !descriptor.digest.Valid() {
		return false
	}
	raw, err := descriptor.identityJSON()
	return err == nil && descriptor.digest == harness.NewDigest(raw)
}

func (descriptor EffectDescriptor) identityJSON() ([]byte, error) {
	return json.Marshal(struct {
		Kind                     harness.EffectKind              `json:"kind"`
		HandlerKey               string                          `json:"handler_key"`
		Version                  string                          `json:"version"`
		Boundary                 harness.EffectExecutionBoundary `json:"execution_boundary"`
		Mutability               EffectMutability                `json:"mutability"`
		Idempotency              EffectIdempotency               `json:"idempotency"`
		CommitPoint              string                          `json:"commit_point"`
		Cancellation             EffectCancellation              `json:"cancellation"`
		Timeout                  EffectTimeout                   `json:"timeout"`
		SupportsInspect          bool                            `json:"supports_inspect"`
		SupportsReconcile        bool                            `json:"supports_reconcile"`
		SupportsCompensate       bool                            `json:"supports_compensate"`
		SupportsBatchPrepare     bool                            `json:"supports_batch_prepare"`
		SupportsBatchExecute     bool                            `json:"supports_batch_execute"`
		SupportsBatchInspect     bool                            `json:"supports_batch_inspect"`
		SupportsBatchReconcile   bool                            `json:"supports_batch_reconcile"`
		SupportsBatchCompensate  bool                            `json:"supports_batch_compensate"`
		Cacheable                bool                            `json:"cacheable"`
		SupportsCommutativeWrite bool                            `json:"supports_commutative_write"`
	}{descriptor.kind, descriptor.handlerKey, descriptor.version, descriptor.boundary, descriptor.mutability, descriptor.idempotency, descriptor.commitPoint, descriptor.cancellation, descriptor.timeout, descriptor.supportsInspect, descriptor.supportsReconcile, descriptor.supportsCompensate, descriptor.supportsBatchPrepare, descriptor.supportsBatchExecute, descriptor.supportsBatchInspect, descriptor.supportsBatchReconcile, descriptor.supportsBatchCompensate, descriptor.cacheable, descriptor.supportsCommutativeWrite})
}

func (descriptor EffectDescriptor) MarshalJSON() ([]byte, error) {
	if !descriptor.Valid() {
		return nil, ErrEffectDescriptorInvalid
	}
	return json.Marshal(effectDescriptorWire{
		Kind: descriptor.kind, HandlerKey: descriptor.handlerKey, Version: descriptor.version,
		Boundary: descriptor.boundary, Mutability: descriptor.mutability, Idempotency: descriptor.idempotency,
		CommitPoint: descriptor.commitPoint, Cancellation: descriptor.cancellation, Timeout: descriptor.timeout,
		SupportsInspect: descriptor.supportsInspect, SupportsReconcile: descriptor.supportsReconcile,
		SupportsCompensate: descriptor.supportsCompensate, Digest: descriptor.digest,
		SupportsBatchPrepare: descriptor.supportsBatchPrepare, SupportsBatchExecute: descriptor.supportsBatchExecute,
		SupportsBatchInspect: descriptor.supportsBatchInspect, SupportsBatchReconcile: descriptor.supportsBatchReconcile, SupportsBatchCompensate: descriptor.supportsBatchCompensate,
		Cacheable:                descriptor.cacheable,
		SupportsCommutativeWrite: descriptor.supportsCommutativeWrite,
	})
}

func (descriptor *EffectDescriptor) UnmarshalJSON(raw []byte) error {
	if descriptor == nil {
		return ErrEffectDescriptorInvalid
	}
	var wire effectDescriptorWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectDescriptorInvalid, err)
	}
	value, err := NewEffectDescriptor(EffectDescriptorSpec{
		Kind: wire.Kind, HandlerKey: wire.HandlerKey, Version: wire.Version,
		ResourcePool: wire.Boundary.ResourcePool(), ResourceClass: wire.Boundary.ResourceClass(),
		ExecutionTimeoutMillis: wire.Boundary.TimeoutMilliseconds(), MaxInputBytes: wire.Boundary.MaxInputBytes(),
		MaxAuthorizationBytes: wire.Boundary.MaxAuthorizationBytes(), MaxPlanBytes: wire.Boundary.MaxPlanBytes(), MaxResultBytes: wire.Boundary.MaxResultBytes(),
		CPUTimeMilliseconds: wire.Boundary.CPUTimeMilliseconds(), MemoryBytes: wire.Boundary.MemoryBytes(),
		FilesystemPolicy: wire.Boundary.FilesystemPolicy(), NetworkPolicy: wire.Boundary.NetworkPolicy(),
		Mutability: wire.Mutability, Idempotency: wire.Idempotency,
		CommitPoint: wire.CommitPoint, Cancellation: wire.Cancellation, Timeout: wire.Timeout,
		SupportsInspect: wire.SupportsInspect, SupportsReconcile: wire.SupportsReconcile, SupportsCompensate: wire.SupportsCompensate,
		SupportsBatchPrepare: wire.SupportsBatchPrepare, SupportsBatchExecute: wire.SupportsBatchExecute,
		SupportsBatchInspect: wire.SupportsBatchInspect, SupportsBatchReconcile: wire.SupportsBatchReconcile, SupportsBatchCompensate: wire.SupportsBatchCompensate,
		Cacheable:                wire.Cacheable,
		SupportsCommutativeWrite: wire.SupportsCommutativeWrite,
	})
	if err != nil || value.digest != wire.Digest {
		return ErrEffectDescriptorInvalid
	}
	*descriptor = value
	return nil
}

func NewPreparedEffect(request harness.EffectRequest, descriptor EffectDescriptor, authorization, plan harness.InputSnapshot) (harness.PreparedEffect, error) {
	if !descriptor.Valid() || descriptor.Kind() != request.Kind || descriptor.HandlerKey() != request.HandlerKey || descriptor.Version() != request.HandlerVersion {
		return harness.PreparedEffect{}, harness.ErrPreparedEffectInvalid
	}
	return harness.NewPreparedEffectWithBoundary(request, descriptor.digest, descriptor.boundary, authorization, plan)
}

type effectResultWire struct {
	Outcome            harness.EffectOutcome  `json:"outcome"`
	Receipt            harness.InputSnapshot  `json:"receipt"`
	ProviderOperation  string                 `json:"provider_operation_id,omitempty"`
	IdempotencyReceipt string                 `json:"idempotency_receipt,omitempty"`
	ExternalVersion    string                 `json:"external_version,omitempty"`
	Usage              *harness.EffectUsage   `json:"usage,omitempty"`
	Failure            *harness.EffectFailure `json:"failure,omitempty"`
}

type EffectResultSpec struct {
	Outcome            harness.EffectOutcome
	Receipt            harness.InputSnapshot
	ProviderOperation  string
	IdempotencyReceipt string
	ExternalVersion    string
	Usage              *harness.EffectUsage
	Failure            *harness.EffectFailure
}

type EffectResult struct {
	outcome            harness.EffectOutcome
	receipt            harness.InputSnapshot
	providerOperation  string
	idempotencyReceipt string
	externalVersion    string
	usage              *harness.EffectUsage
	failure            *harness.EffectFailure
}

func NewEffectResult(outcome harness.EffectOutcome, receipt harness.InputSnapshot) (EffectResult, error) {
	return NewEffectResultWithMetadata(EffectResultSpec{Outcome: outcome, Receipt: receipt})
}

func NewEffectResultWithMetadata(spec EffectResultSpec) (EffectResult, error) {
	value := EffectResult{
		outcome: spec.Outcome, receipt: spec.Receipt.Clone(),
		providerOperation: strings.TrimSpace(spec.ProviderOperation), idempotencyReceipt: strings.TrimSpace(spec.IdempotencyReceipt),
		externalVersion: strings.TrimSpace(spec.ExternalVersion), usage: cloneOptionalUsage(spec.Usage),
		failure: cloneEffectFailure(spec.Failure),
	}
	if !value.Valid() {
		return EffectResult{}, ErrEffectHandlerResultInvalid
	}
	return value, nil
}
func (result EffectResult) Outcome() harness.EffectOutcome { return result.outcome }
func (result EffectResult) Receipt() harness.InputSnapshot { return result.receipt.Clone() }
func (result EffectResult) ResultDigest() harness.Digest   { return result.receipt.Digest() }
func (result EffectResult) ProviderOperationID() string    { return result.providerOperation }
func (result EffectResult) IdempotencyReceipt() string     { return result.idempotencyReceipt }
func (result EffectResult) ExternalVersion() string        { return result.externalVersion }
func (result EffectResult) Usage() *harness.EffectUsage    { return cloneOptionalUsage(result.usage) }
func (result EffectResult) Failure() *harness.EffectFailure {
	return cloneEffectFailure(result.failure)
}
func (result EffectResult) Clone() EffectResult {
	result.receipt = result.receipt.Clone()
	result.usage = cloneOptionalUsage(result.usage)
	result.failure = cloneEffectFailure(result.failure)
	return result
}
func NewEffectResultFromReceipt(receipt harness.EffectReceipt) (EffectResult, error) {
	if !receipt.Valid() {
		return EffectResult{}, ErrEffectHandlerResultInvalid
	}
	return NewEffectResultWithMetadata(EffectResultSpec{
		Outcome: harness.EffectOutcomeSucceeded, Receipt: receipt.Result(), ProviderOperation: receipt.ProviderOperationID(),
		IdempotencyReceipt: receipt.IdempotencyReceipt(), ExternalVersion: receipt.ExternalVersion(), Usage: receipt.Usage(),
	})
}
func (result EffectResult) DurableReceipt() (harness.EffectReceipt, error) {
	if !result.Valid() {
		return harness.EffectReceipt{}, ErrEffectHandlerResultInvalid
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{
		Result: result.Receipt(), ProviderOperation: result.providerOperation, IdempotencyReceipt: result.idempotencyReceipt,
		ExternalVersion: result.externalVersion, Usage: result.Usage(),
	})
	if err != nil {
		return harness.EffectReceipt{}, fmt.Errorf("build durable Effect receipt: %w", err)
	}
	return receipt, nil
}
func (result EffectResult) Valid() bool {
	return result.outcome.Valid() && result.receipt.Valid() && stableOptionalEffectText(result.providerOperation, 255) && stableOptionalEffectText(result.idempotencyReceipt, 255) && stableOptionalEffectText(result.externalVersion, 255) && (result.usage == nil || result.usage.Valid()) && validResultFailure(result.outcome, result.failure)
}
func (result EffectResult) MarshalJSON() ([]byte, error) {
	if !result.Valid() {
		return nil, ErrEffectHandlerResultInvalid
	}
	return json.Marshal(effectResultWire{
		Outcome: result.outcome, Receipt: result.Receipt(), ProviderOperation: result.providerOperation,
		IdempotencyReceipt: result.idempotencyReceipt, ExternalVersion: result.externalVersion, Usage: result.Usage(), Failure: result.Failure(),
	})
}
func (result *EffectResult) UnmarshalJSON(raw []byte) error {
	if result == nil {
		return ErrEffectHandlerResultInvalid
	}
	var wire effectResultWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode: %w", ErrEffectHandlerResultInvalid, err)
	}
	value, err := NewEffectResultWithMetadata(EffectResultSpec{
		Outcome: wire.Outcome, Receipt: wire.Receipt, ProviderOperation: wire.ProviderOperation,
		IdempotencyReceipt: wire.IdempotencyReceipt, ExternalVersion: wire.ExternalVersion, Usage: wire.Usage, Failure: wire.Failure,
	})
	if err != nil {
		return err
	}
	*result = value
	return nil
}

func cloneEffectFailure(value *harness.EffectFailure) *harness.EffectFailure {
	if value == nil {
		return nil
	}
	cloned := *value
	return &cloned
}

func validResultFailure(outcome harness.EffectOutcome, failure *harness.EffectFailure) bool {
	if outcome == harness.EffectOutcomeSucceeded {
		return failure == nil
	}
	if failure == nil || !failure.Valid() {
		return false
	}
	switch outcome {
	case harness.EffectOutcomeUncertain:
		return failure.Class() == harness.FailureClassUncertain
	case harness.EffectOutcomeCancelled:
		return failure.Class() == harness.FailureClassCanceled || failure.Class() == harness.FailureClassDeadline
	case harness.EffectOutcomeFailed:
		return failure.Class() == harness.FailureClassInvalidContract || failure.Class() == harness.FailureClassAuthorization || failure.Class() == harness.FailureClassRetryable || failure.Class() == harness.FailureClassTerminal || failure.Class() == harness.FailureClassInternal
	default:
		return false
	}
}

// EffectHandler owns preparation and the external adapter boundary. Execute
// (and every batch/recovery variant below) must perform current authorization
// as its first external stage, after the PreparedEffect is durably started and
// before provider I/O. Prepare authorization is only frozen evidence; it never
// grants delayed execution. Production Enterprise handlers enforce this with
// collection authorization for batch-capable adapters.
type EffectHandler interface {
	Describe() EffectDescriptor
	Prepare(context.Context, harness.EffectRequest) (harness.PreparedEffect, error)
	Execute(context.Context, harness.PreparedEffect) (EffectResult, error)
}

// EffectPreparationOutcome and EffectExecutionOutcome preserve stable input
// identity for partial batch failures. A method-level error means the whole
// backend batch was unavailable; item failures belong in Err.
type EffectPreparationOutcome struct {
	Index    int
	EffectID harness.EffectID
	Prepared harness.PreparedEffect
	Err      error
}

type EffectExecutionOutcome struct {
	Index      int
	EffectID   harness.EffectID
	Descriptor EffectDescriptor
	Result     EffectResult
	Err        error
}

// EffectExecutionError keeps the original Go cause for logs/upstream handling
// while exposing only a bounded failure fact to the durable Kernel state.
// Handler implementations should use it when a Go error has a known lifecycle
// disposition; arbitrary errors remain internal failures in EffectRuntime.
type EffectExecutionError interface {
	error
	EffectOutcome() harness.EffectOutcome
	EffectFailure() harness.EffectFailure
}

// DeferredEffectError tells EffectRuntime that the Handler durably suspended
// its own continuation (for example on a nested confirmation) and that the
// current Effect must remain executing. It deliberately has no Outcome: an
// Outcome would settle the Effect and lose the continuation boundary.
type DeferredEffectError struct{ cause error }

func NewDeferredEffectError(cause error) (*DeferredEffectError, error) {
	if cause == nil {
		return nil, ErrEffectExecutionInvalid
	}
	return &DeferredEffectError{cause: cause}, nil
}

func (value *DeferredEffectError) Error() string {
	if value == nil || value.cause == nil {
		return ""
	}
	return value.cause.Error()
}

func (value *DeferredEffectError) Unwrap() error {
	if value == nil {
		return nil
	}
	return value.cause
}

func (value *DeferredEffectError) Is(target error) bool {
	return target == ErrEffectExecutionDeferred
}

type ClassifiedEffectError struct {
	outcome harness.EffectOutcome
	failure harness.EffectFailure
	cause   error
}

func NewClassifiedEffectError(outcome harness.EffectOutcome, failure harness.EffectFailure, cause error) (*ClassifiedEffectError, error) {
	value := &ClassifiedEffectError{outcome: outcome, failure: failure, cause: cause}
	if cause == nil || !validResultFailure(outcome, &failure) {
		return nil, ErrEffectExecutionInvalid
	}
	return value, nil
}

func (value *ClassifiedEffectError) Error() string {
	if value == nil || value.cause == nil {
		return ""
	}
	return value.cause.Error()
}

func (value *ClassifiedEffectError) Unwrap() error {
	if value == nil {
		return nil
	}
	return value.cause
}

func (value *ClassifiedEffectError) EffectOutcome() harness.EffectOutcome {
	if value == nil {
		return ""
	}
	return value.outcome
}

func (value *ClassifiedEffectError) EffectFailure() harness.EffectFailure {
	if value == nil {
		return harness.EffectFailure{}
	}
	return value.failure
}

type EffectBatchPreparer interface {
	PrepareBatch(context.Context, []harness.EffectRequest) ([]EffectPreparationOutcome, error)
}

type EffectBatchExecutor interface {
	ExecuteBatch(context.Context, []harness.PreparedEffect) ([]EffectExecutionOutcome, error)
}

type EffectCommutativityVerifier interface {
	VerifyCommutativeBatch(context.Context, []harness.PreparedEffect) error
}
type EffectBatchReconciler interface {
	ReconcileBatch(context.Context, []harness.PreparedEffect) ([]EffectExecutionOutcome, error)
}
type EffectBatchInspector interface {
	InspectBatch(context.Context, []harness.PreparedEffect) ([]EffectExecutionOutcome, error)
}
type EffectInspector interface {
	Inspect(context.Context, harness.PreparedEffect) (EffectResult, error)
}
type EffectReconciler interface {
	Reconcile(context.Context, harness.PreparedEffect) (EffectResult, error)
}
type EffectCompensator interface {
	Compensate(context.Context, harness.PreparedEffect, EffectResult) (EffectResult, error)
}
type EffectCompensation struct {
	prepared harness.PreparedEffect
	original EffectResult
}

func NewEffectCompensation(prepared harness.PreparedEffect, original EffectResult) (EffectCompensation, error) {
	value := EffectCompensation{prepared: prepared.Clone(), original: original.Clone()}
	if !value.Valid() {
		return EffectCompensation{}, ErrEffectExecutionInvalid
	}
	return value, nil
}
func (value EffectCompensation) Prepared() harness.PreparedEffect { return value.prepared.Clone() }
func (value EffectCompensation) Original() EffectResult           { return value.original.Clone() }
func (value EffectCompensation) EffectID() harness.EffectID       { return value.prepared.Request().ID }
func (value EffectCompensation) Clone() EffectCompensation {
	return EffectCompensation{prepared: value.prepared.Clone(), original: value.original.Clone()}
}
func (value EffectCompensation) Valid() bool {
	return value.prepared.Valid() && value.prepared.Request().Compensates != "" && value.original.Valid() && value.original.Outcome() == harness.EffectOutcomeSucceeded
}

type EffectBatchCompensator interface {
	CompensateBatch(context.Context, []EffectCompensation) ([]EffectExecutionOutcome, error)
}

type effectRegistryWire struct {
	Descriptors []EffectDescriptor `json:"descriptors"`
	Digest      harness.Digest     `json:"digest"`
}

type EffectRegistrySnapshot struct {
	descriptors []EffectDescriptor
	digest      harness.Digest
}

func (snapshot EffectRegistrySnapshot) Descriptors() []EffectDescriptor {
	return append([]EffectDescriptor(nil), snapshot.descriptors...)
}
func (snapshot EffectRegistrySnapshot) Digest() harness.Digest { return snapshot.digest }
func (snapshot EffectRegistrySnapshot) Valid() bool {
	digest, err := effectRegistryDigest(snapshot.descriptors)
	return err == nil && snapshot.digest.Valid() && snapshot.digest == digest
}
func (snapshot EffectRegistrySnapshot) MarshalJSON() ([]byte, error) {
	if !snapshot.Valid() {
		return nil, ErrEffectRegistryInvalid
	}
	return json.Marshal(effectRegistryWire{snapshot.Descriptors(), snapshot.digest})
}
func (snapshot *EffectRegistrySnapshot) UnmarshalJSON(raw []byte) error {
	if snapshot == nil {
		return ErrEffectRegistryInvalid
	}
	var wire effectRegistryWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return fmt.Errorf("%w: decode snapshot: %w", ErrEffectRegistryInvalid, err)
	}
	digest, err := effectRegistryDigest(wire.Descriptors)
	if err != nil || digest != wire.Digest {
		return ErrEffectRegistryInvalid
	}
	*snapshot = EffectRegistrySnapshot{descriptors: append([]EffectDescriptor(nil), wire.Descriptors...), digest: digest}
	return nil
}

type EffectRegistry struct {
	handlers map[string]effectRegistryEntry
	snapshot EffectRegistrySnapshot
}

// NewEffectRegistrySnapshot compiles the immutable descriptor manifest before
// concrete Handler dependencies are available. Assembly later builds the
// actual registry and must obtain the same digest; this lets admission freeze
// a truthful Handler capability identity without constructing fake handlers.
func NewEffectRegistrySnapshot(descriptors ...EffectDescriptor) (EffectRegistrySnapshot, error) {
	if len(descriptors) == 0 {
		return EffectRegistrySnapshot{}, fmt.Errorf("%w: no descriptors", ErrEffectRegistryInvalid)
	}
	compiled := append([]EffectDescriptor(nil), descriptors...)
	seen := make(map[string]struct{}, len(compiled))
	for index, descriptor := range compiled {
		if !descriptor.Valid() {
			return EffectRegistrySnapshot{}, fmt.Errorf("%w: descriptor[%d] is invalid", ErrEffectRegistryInvalid, index)
		}
		key := effectRegistryKey(descriptor.handlerKey, descriptor.version)
		if _, duplicate := seen[key]; duplicate {
			return EffectRegistrySnapshot{}, fmt.Errorf("%w: duplicate descriptor %s", ErrEffectRegistryInvalid, key)
		}
		seen[key] = struct{}{}
	}
	sort.Slice(compiled, func(i, j int) bool {
		if compiled[i].handlerKey != compiled[j].handlerKey {
			return compiled[i].handlerKey < compiled[j].handlerKey
		}
		return compiled[i].version < compiled[j].version
	})
	digest, err := effectRegistryDigest(compiled)
	if err != nil {
		return EffectRegistrySnapshot{}, fmt.Errorf("%w: encode descriptor snapshot: %w", ErrEffectRegistryInvalid, err)
	}
	return EffectRegistrySnapshot{descriptors: compiled, digest: digest}, nil
}

type effectRegistryEntry struct {
	descriptor EffectDescriptor
	handler    EffectHandler
}

func NewEffectRegistry(handlers ...EffectHandler) (*EffectRegistry, error) {
	if len(handlers) == 0 {
		return nil, fmt.Errorf("%w: no handlers", ErrEffectRegistryInvalid)
	}
	compiled := make(map[string]effectRegistryEntry, len(handlers))
	seen := make(map[string]int, len(handlers))
	descriptors := make([]EffectDescriptor, 0, len(handlers))
	compileErrors := make([]error, 0)
	for index, handler := range handlers {
		if handler == nil {
			compileErrors = append(compileErrors, fmt.Errorf("%w: handler[%d] is nil", ErrEffectRegistryInvalid, index))
			continue
		}
		descriptor := handler.Describe()
		if !descriptor.Valid() {
			compileErrors = append(compileErrors, fmt.Errorf("%w: handler[%d] descriptor", ErrEffectRegistryInvalid, index))
			continue
		}
		key := effectRegistryKey(descriptor.handlerKey, descriptor.version)
		duplicate := false
		if first, exists := seen[key]; exists {
			compileErrors = append(compileErrors, fmt.Errorf("%w: handler[%d] duplicate %s@%s first registered at handler[%d]", ErrEffectRegistryInvalid, index, descriptor.handlerKey, descriptor.version, first))
			duplicate = true
		} else {
			seen[key] = index
		}
		capabilityMismatch := false
		if descriptor.supportsInspect != implementsInspector(handler) || descriptor.supportsReconcile != implementsReconciler(handler) || descriptor.supportsCompensate != implementsCompensator(handler) ||
			descriptor.supportsBatchPrepare != implementsBatchPreparer(handler) || descriptor.supportsBatchExecute != implementsBatchExecutor(handler) ||
			descriptor.supportsBatchInspect != implementsBatchInspector(handler) || descriptor.supportsBatchReconcile != implementsBatchReconciler(handler) || descriptor.supportsBatchCompensate != implementsBatchCompensator(handler) ||
			descriptor.supportsCommutativeWrite != implementsCommutativityVerifier(handler) {
			compileErrors = append(compileErrors, fmt.Errorf("%w: handler[%d] %s@%s: %w", ErrEffectRegistryInvalid, index, descriptor.handlerKey, descriptor.version, ErrEffectCapabilityMismatch))
			capabilityMismatch = true
		}
		if duplicate || capabilityMismatch {
			continue
		}
		compiled[key] = effectRegistryEntry{descriptor: descriptor, handler: handler}
		descriptors = append(descriptors, descriptor)
	}
	if len(compileErrors) > 0 {
		return nil, errors.Join(compileErrors...)
	}
	snapshot, err := NewEffectRegistrySnapshot(descriptors...)
	if err != nil {
		return nil, err
	}
	return &EffectRegistry{handlers: compiled, snapshot: snapshot}, nil
}

func (registry *EffectRegistry) Snapshot() (EffectRegistrySnapshot, error) {
	if registry == nil || !registry.snapshot.Valid() {
		return EffectRegistrySnapshot{}, ErrEffectRegistryInvalid
	}
	return EffectRegistrySnapshot{registry.snapshot.Descriptors(), registry.snapshot.digest}, nil
}

func (registry *EffectRegistry) Resolve(request harness.EffectRequest) (EffectHandler, error) {
	if registry == nil || !registry.snapshot.Valid() {
		return nil, ErrEffectRegistryInvalid
	}
	if !request.Valid() {
		return nil, fmt.Errorf("resolve effect %q: %w", request.ID, ErrEffectHandlerNotFound)
	}
	entry, found := registry.handlers[effectRegistryKey(request.HandlerKey, request.HandlerVersion)]
	if !found || entry.descriptor.Kind() != request.Kind {
		return nil, fmt.Errorf("resolve effect %q with %s@%s: %w", request.ID, request.HandlerKey, request.HandlerVersion, ErrEffectHandlerNotFound)
	}
	return entry.handler, nil
}

type EffectResolution struct {
	Index      int
	Request    harness.EffectRequest
	Descriptor EffectDescriptor
	Handler    EffectHandler
	Err        error
}

// ResolveBatch is a pure O(n) map lookup. It does not call Resolve in a loop;
// every item, including failures, remains associated with its input index.
func (registry *EffectRegistry) ResolveBatch(requests []harness.EffectRequest) ([]EffectResolution, error) {
	if registry == nil || !registry.snapshot.Valid() {
		return nil, ErrEffectRegistryInvalid
	}
	results := make([]EffectResolution, len(requests))
	for index, request := range requests {
		result := EffectResolution{Index: index, Request: request.Clone()}
		if request.Valid() {
			entry, found := registry.handlers[effectRegistryKey(request.HandlerKey, request.HandlerVersion)]
			if found && entry.descriptor.Kind() == request.Kind {
				result.Descriptor = entry.descriptor
				result.Handler = entry.handler
			}
		}
		if result.Handler == nil {
			result.Handler = nil
			result.Err = fmt.Errorf("resolve effect %q with %s@%s: %w", request.ID, request.HandlerKey, request.HandlerVersion, ErrEffectHandlerNotFound)
		}
		results[index] = result
	}
	return results, nil
}

func effectRegistryDigest(descriptors []EffectDescriptor) (harness.Digest, error) {
	if len(descriptors) == 0 {
		return "", ErrEffectRegistryInvalid
	}
	digests := make([]harness.Digest, len(descriptors))
	previous := ""
	for index, descriptor := range descriptors {
		key := effectRegistryKey(descriptor.handlerKey, descriptor.version)
		if !descriptor.Valid() || previous != "" && key <= previous {
			return "", ErrEffectRegistryInvalid
		}
		previous = key
		digests[index] = descriptor.digest
	}
	raw, err := json.Marshal(digests)
	if err != nil {
		return "", err
	}
	return harness.NewDigest(raw), nil
}

func effectRegistryKey(key, version string) string { return key + "\x00" + version }
func implementsInspector(handler EffectHandler) bool {
	_, ok := handler.(EffectInspector)
	return ok
}
func implementsReconciler(handler EffectHandler) bool {
	_, ok := handler.(EffectReconciler)
	return ok
}
func implementsCompensator(handler EffectHandler) bool {
	_, ok := handler.(EffectCompensator)
	return ok
}
func implementsBatchPreparer(handler EffectHandler) bool {
	_, ok := handler.(EffectBatchPreparer)
	return ok
}
func implementsBatchExecutor(handler EffectHandler) bool {
	_, ok := handler.(EffectBatchExecutor)
	return ok
}
func implementsBatchInspector(handler EffectHandler) bool {
	_, ok := handler.(EffectBatchInspector)
	return ok
}
func implementsBatchReconciler(handler EffectHandler) bool {
	_, ok := handler.(EffectBatchReconciler)
	return ok
}
func implementsBatchCompensator(handler EffectHandler) bool {
	_, ok := handler.(EffectBatchCompensator)
	return ok
}
func implementsCommutativityVerifier(handler EffectHandler) bool {
	_, ok := handler.(EffectCommutativityVerifier)
	return ok
}
func stableEffectText(value string, maxBytes int) bool {
	return value != "" && len(value) <= maxBytes && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n\t")
}
func stableOptionalEffectText(value string, maxBytes int) bool {
	return value == "" || stableEffectText(value, maxBytes)
}
func cloneOptionalSnapshot(snapshot *harness.InputSnapshot) *harness.InputSnapshot {
	if snapshot == nil {
		return nil
	}
	cloned := snapshot.Clone()
	return &cloned
}

func cloneOptionalUsage(usage *harness.EffectUsage) *harness.EffectUsage {
	if usage == nil {
		return nil
	}
	cloned := usage.Clone()
	return &cloned
}
