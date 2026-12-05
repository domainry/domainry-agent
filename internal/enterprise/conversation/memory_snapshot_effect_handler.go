package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	MemorySnapshotEffectHandlerKey     = "conversation_memory_snapshot"
	memorySnapshotEffectInputContract  = "enterprise.conversation.memory-snapshot-input"
	memorySnapshotEffectAuthContract   = "enterprise.conversation.memory-snapshot-authorization"
	memorySnapshotEffectPlanContract   = "enterprise.conversation.memory-snapshot-plan"
	memorySnapshotResultContract       = "enterprise.conversation.memory-snapshot-result"
	memorySnapshotEffectHandlerVersion = "1"
	memorySnapshotEffectOperationScope = "conversation.memory"
	memorySnapshotEffectOperationKind  = "snapshot"
)

var ErrMemorySnapshotEffectInvalid = errors.New("conversation Memory Snapshot Effect invalid")

// MemorySnapshotEffectRequest freezes the product authorization scope and the
// source-neutral retrieval request. Provider implementations remain Enterprise
// owners; only the immutable snapshot receipt crosses into the Harness Journal.
type MemorySnapshotEffectRequest struct {
	Authority      agentsdk.ConversationAuthority `json:"authority"`
	ConversationID string                         `json:"conversation_id"`
	RunID          string                         `json:"run_id"`
	RunAttempt     int                            `json:"run_attempt"`
	AttemptID      string                         `json:"attempt_id"`
	FrozenAt       int64                          `json:"frozen_at"`
	Context        agentsdk.MemoryContextRequest  `json:"context"`
}

type MemorySnapshotEffectAuthorization struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
}

type MemorySnapshotEffectHost interface {
	AuthorizeConversationMemorySnapshotEffect(context.Context, MemorySnapshotEffectRequest) (MemorySnapshotEffectAuthorization, error)
	ResolveConversationMemorySnapshot(context.Context, MemorySnapshotEffectRequest) (agentsdk.MemoryContextSnapshot, error)
}

type memorySnapshotResultWire struct {
	Snapshot agentsdk.MemoryContextSnapshot `json:"snapshot"`
}

type memorySnapshotEffectHandler struct {
	descriptor harnessports.EffectDescriptor
	host       MemorySnapshotEffectHost
}

func NewMemorySnapshotEffectHandler(host MemorySnapshotEffectHost) (harnessports.EffectHandler, error) {
	if host == nil {
		return nil, ErrMemorySnapshotEffectInvalid
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindMemory, HandlerKey: MemorySnapshotEffectHandlerKey, Version: memorySnapshotEffectHandlerVersion,
		ResourceClass: "memory.snapshot", Mutability: harnessports.EffectMutabilityRead, Idempotency: harnessports.EffectIdempotencyNatural,
		CommitPoint: "snapshot_frozen", Cancellation: harnessports.EffectCancellationCooperative, Timeout: harnessports.EffectTimeoutFailedBeforeCommit,
		Cacheable: true,
	})
	if err != nil {
		return nil, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	return &memorySnapshotEffectHandler{descriptor: descriptor, host: host}, nil
}

func NewMemorySnapshotEffectRequest(effectID harness.EffectID, idempotencyKey string, request MemorySnapshotEffectRequest) (harness.EffectRequest, error) {
	if !validMemorySnapshotEffectRequest(request) {
		return harness.EffectRequest{}, ErrMemorySnapshotEffectInvalid
	}
	input, err := harness.FreezeInputSnapshot(memorySnapshotEffectInputContract, 1, request)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: memorySnapshotEffectOperationScope, Kind: memorySnapshotEffectOperationKind,
		RunAttempt: uint32(request.RunAttempt), Step: -1, Attempt: 1,
	})
	if err != nil {
		return harness.EffectRequest{}, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindMemory,
		HandlerKey: MemorySnapshotEffectHandlerKey, HandlerVersion: memorySnapshotEffectHandlerVersion,
		Operation: &operation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrMemorySnapshotEffectInvalid
	}
	return effect, nil
}

func DecodeMemorySnapshotEffectRequest(effect harness.EffectRequest) (MemorySnapshotEffectRequest, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindMemory || effect.HandlerKey != MemorySnapshotEffectHandlerKey || effect.HandlerVersion != memorySnapshotEffectHandlerVersion || effect.Input.Contract() != memorySnapshotEffectInputContract || effect.Input.Version() != 1 || effect.Operation == nil {
		return MemorySnapshotEffectRequest{}, ErrMemorySnapshotEffectInvalid
	}
	var request MemorySnapshotEffectRequest
	if err := json.Unmarshal(effect.Input.Payload(), &request); err != nil {
		return MemorySnapshotEffectRequest{}, fmt.Errorf("%w: decode input: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	operation := effect.Operation
	if !validMemorySnapshotEffectRequest(request) || operation.Scope() != memorySnapshotEffectOperationScope || operation.Kind() != memorySnapshotEffectOperationKind || operation.RunAttempt() != uint32(request.RunAttempt) || operation.Step() != -1 || operation.Attempt() != 1 {
		return MemorySnapshotEffectRequest{}, ErrMemorySnapshotEffectInvalid
	}
	return request, nil
}

func (handler *memorySnapshotEffectHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *memorySnapshotEffectHandler) Prepare(ctx context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	request, err := DecodeMemorySnapshotEffectRequest(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	authorization, err := handler.host.AuthorizeConversationMemorySnapshotEffect(ctx, request)
	if err != nil {
		return harness.PreparedEffect{}, classifyMemorySnapshotEffectError("authorize Memory Snapshot Effect", err)
	}
	if !validMemorySnapshotAuthorization(authorization) {
		return harness.PreparedEffect{}, ErrMemorySnapshotEffectInvalid
	}
	auth, err := harness.FreezeInputSnapshot(memorySnapshotEffectAuthContract, 1, authorization)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze authorization: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	plan, err := harness.FreezeInputSnapshot(memorySnapshotEffectPlanContract, 1, request)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, auth, plan)
}

func (handler *memorySnapshotEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Authorization().Contract() != memorySnapshotEffectAuthContract || prepared.Plan().Contract() != memorySnapshotEffectPlanContract {
		return harnessports.EffectResult{}, ErrMemorySnapshotEffectInvalid
	}
	var request MemorySnapshotEffectRequest
	if err := json.Unmarshal(prepared.Plan().Payload(), &request); err != nil || !validMemorySnapshotEffectRequest(request) {
		return harnessports.EffectResult{}, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	authorization, err := handler.host.AuthorizeConversationMemorySnapshotEffect(ctx, request)
	if err != nil {
		return harnessports.EffectResult{}, classifyMemorySnapshotEffectError("reauthorize Memory Snapshot Effect", err)
	}
	if !authorization.Allowed {
		return harnessports.EffectResult{}, newMemoryClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "memory_snapshot_access_denied", ErrMemorySnapshotEffectInvalid)
	}
	snapshot, err := handler.host.ResolveConversationMemorySnapshot(ctx, request)
	if err != nil {
		return harnessports.EffectResult{}, classifyMemorySnapshotEffectError("resolve Memory Snapshot Effect", err)
	}
	if _, err = enterprisememory.ToHarnessSnapshot(snapshot, request.AttemptID); err != nil || snapshot.Consumer != request.Context.Consumer {
		return harnessports.EffectResult{}, newMemoryClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "memory_snapshot_invalid", errors.Join(ErrMemorySnapshotEffectInvalid, err))
	}
	receipt, err := harness.FreezeInputSnapshot(memorySnapshotResultContract, 1, memorySnapshotResultWire{Snapshot: snapshot})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze receipt: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	return harnessports.NewEffectResult(harness.EffectOutcomeSucceeded, receipt)
}

func DecodeMemorySnapshotEffectResult(result harnessports.EffectResult, attemptID string) (agentsdk.MemoryContextSnapshot, error) {
	if !result.Valid() || result.Outcome() != harness.EffectOutcomeSucceeded || result.Receipt().Contract() != memorySnapshotResultContract {
		return agentsdk.MemoryContextSnapshot{}, ErrMemorySnapshotEffectInvalid
	}
	var receipt memorySnapshotResultWire
	if err := json.Unmarshal(result.Receipt().Payload(), &receipt); err != nil {
		return agentsdk.MemoryContextSnapshot{}, fmt.Errorf("%w: decode receipt: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	if _, err := enterprisememory.ToHarnessSnapshot(receipt.Snapshot, attemptID); err != nil {
		return agentsdk.MemoryContextSnapshot{}, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	return receipt.Snapshot, nil
}

func validMemorySnapshotEffectRequest(request MemorySnapshotEffectRequest) bool {
	return request.Authority.Known && stableEnterpriseText(request.ConversationID, 96) && stableEnterpriseText(request.RunID, 255) && request.RunAttempt > 0 &&
		stableEnterpriseText(request.AttemptID, 255) && request.FrozenAt > 0 && request.Context.Consumer == agentsdk.AgentMemoryConsumerConversation &&
		request.Context.ConversationID == request.ConversationID && request.Context.RunID == request.RunID && request.Context.TenantID == request.Authority.TenantID &&
		request.Context.UserID == request.Authority.UserID && request.Context.Policy.Enabled && request.Context.Policy.ReferenceSaved
}

func validMemorySnapshotAuthorization(value MemorySnapshotEffectAuthorization) bool {
	return value.Allowed && value.Reason == "" || !value.Allowed && stableEnterpriseText(value.Reason, 128)
}

func classifyMemorySnapshotEffectError(operation string, cause error) error {
	class, code, outcome := harness.FailureClassRetryable, "memory_snapshot_resolution_failed", harness.EffectOutcomeFailed
	if errors.Is(cause, context.Canceled) {
		class, code, outcome = harness.FailureClassCanceled, "memory_snapshot_cancelled", harness.EffectOutcomeCancelled
	} else if errors.Is(cause, context.DeadlineExceeded) {
		class, code, outcome = harness.FailureClassDeadline, "memory_snapshot_timeout", harness.EffectOutcomeFailed
	}
	return newMemoryClassifiedError(outcome, class, code, fmt.Errorf("%s: %w", operation, cause))
}

var _ harnessports.EffectHandler = (*memorySnapshotEffectHandler)(nil)
