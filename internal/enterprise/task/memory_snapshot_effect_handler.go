package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	MemorySnapshotEffectHandlerKey      = "task.memory.snapshot"
	memorySnapshotEffectVersion         = "1"
	memorySnapshotInputContract         = "enterprise.task.memory-snapshot-input"
	memorySnapshotAuthorizationContract = "enterprise.task.memory-snapshot-authorization"
	memorySnapshotPlanContract          = "enterprise.task.memory-snapshot-plan"
	memorySnapshotResultContract        = "enterprise.task.memory-snapshot-result"
	memorySnapshotOperationScope        = "task.memory"
	memorySnapshotOperationKind         = "snapshot"
)

var ErrMemorySnapshotEffectInvalid = errors.New("task Memory Snapshot Effect invalid")

type MemorySnapshotEffectRequest struct {
	Reference ProviderEffectReference `json:"reference"`
	AttemptID string                  `json:"attempt_id"`
	FrozenAt  int64                   `json:"frozen_at"`
}

type TaskMemorySnapshotResolver interface {
	ResolveTaskMemorySnapshot(context.Context, ProviderEffectReference, modulehost.TaskAuthorization, string, int64) (*agentsdk.MemoryContextSnapshot, error)
}

type taskMemorySnapshotResultWire struct {
	Snapshot *agentsdk.MemoryContextSnapshot `json:"snapshot,omitempty"`
}

type memorySnapshotEffectHandler struct {
	descriptor harnessports.EffectDescriptor
	host       modulehost.TaskHost
	resolver   TaskMemorySnapshotResolver
}

func NewMemorySnapshotEffectHandler(host modulehost.TaskHost, resolver TaskMemorySnapshotResolver) (harnessports.EffectHandler, error) {
	if host == nil || resolver == nil {
		return nil, ErrMemorySnapshotEffectInvalid
	}
	descriptor, err := memorySnapshotEffectDescriptor()
	if err != nil {
		return nil, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	return &memorySnapshotEffectHandler{descriptor: descriptor, host: host, resolver: resolver}, nil
}

func NewMemorySnapshotEffectRequest(effectID harness.EffectID, idempotencyKey string, request MemorySnapshotEffectRequest) (harness.EffectRequest, error) {
	request.Reference = cloneProviderEffectReference(request.Reference)
	if !validTaskMemorySnapshotRequest(request) {
		return harness.EffectRequest{}, ErrMemorySnapshotEffectInvalid
	}
	input, err := harness.FreezeInputSnapshot(memorySnapshotInputContract, 1, request)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: memorySnapshotOperationScope, Kind: memorySnapshotOperationKind,
		RunAttempt: uint32(request.Reference.RunAttempt), Step: 0, Attempt: 1,
	})
	if err != nil {
		return harness.EffectRequest{}, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindMemory,
		HandlerKey: MemorySnapshotEffectHandlerKey, HandlerVersion: memorySnapshotEffectVersion,
		Operation: &operation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrMemorySnapshotEffectInvalid
	}
	return effect, nil
}

func DecodeMemorySnapshotEffectRequest(effect harness.EffectRequest) (MemorySnapshotEffectRequest, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindMemory || effect.HandlerKey != MemorySnapshotEffectHandlerKey || effect.HandlerVersion != memorySnapshotEffectVersion || effect.Input.Contract() != memorySnapshotInputContract || effect.Input.Version() != 1 || effect.Operation == nil {
		return MemorySnapshotEffectRequest{}, ErrMemorySnapshotEffectInvalid
	}
	var request MemorySnapshotEffectRequest
	if err := json.Unmarshal(effect.Input.Payload(), &request); err != nil {
		return MemorySnapshotEffectRequest{}, fmt.Errorf("%w: decode input: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	operation := effect.Operation
	if !validTaskMemorySnapshotRequest(request) || operation.Scope() != memorySnapshotOperationScope || operation.Kind() != memorySnapshotOperationKind || operation.RunAttempt() != uint32(request.Reference.RunAttempt) || operation.Step() != 0 || operation.Attempt() != 1 {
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
	authorization, err := handler.authorize(ctx, request.Reference)
	if err != nil {
		return harness.PreparedEffect{}, classifyTaskMemorySnapshotError("authorize Task Memory Snapshot Effect", err)
	}
	authorizationSnapshot, err := freezeProviderAuthorization(authorization)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	plan, err := harness.FreezeInputSnapshot(memorySnapshotPlanContract, 1, request)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorizationSnapshot, plan)
}

func (handler *memorySnapshotEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Authorization().Contract() != providerEffectAuthorization || prepared.Plan().Contract() != memorySnapshotPlanContract {
		return harnessports.EffectResult{}, ErrMemorySnapshotEffectInvalid
	}
	var request MemorySnapshotEffectRequest
	if err := json.Unmarshal(prepared.Plan().Payload(), &request); err != nil || !validTaskMemorySnapshotRequest(request) {
		return harnessports.EffectResult{}, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	expected, err := decodeTaskMemorySnapshotAuthorization(prepared.Authorization(), request.Reference)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	current, err := handler.authorize(ctx, request.Reference)
	if err != nil {
		return harnessports.EffectResult{}, classifyTaskMemorySnapshotError("reauthorize Task Memory Snapshot Effect", err)
	}
	if !equalProviderAuthorization(expected, current) {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "task_memory_authorization_changed", ErrMemorySnapshotEffectInvalid)
	}
	snapshot, err := handler.resolver.ResolveTaskMemorySnapshot(ctx, request.Reference, current, request.AttemptID, request.FrozenAt)
	if err != nil {
		return harnessports.EffectResult{}, classifyTaskMemorySnapshotError("resolve Task Memory Snapshot Effect", err)
	}
	if snapshot != nil {
		if _, err = enterprisememory.ToHarnessSnapshot(*snapshot, request.AttemptID); err != nil || snapshot.Consumer != agentsdk.AgentMemoryConsumerTask {
			return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "task_memory_snapshot_invalid", errors.Join(ErrMemorySnapshotEffectInvalid, err))
		}
		copy := *snapshot
		snapshot = &copy
	}
	result, err := harness.FreezeInputSnapshot(memorySnapshotResultContract, 1, taskMemorySnapshotResultWire{Snapshot: snapshot})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze result: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	return harnessports.NewEffectResult(harness.EffectOutcomeSucceeded, result)
}

func DecodeMemorySnapshotEffectResult(result harnessports.EffectResult, attemptID string) (*agentsdk.MemoryContextSnapshot, error) {
	if !result.Valid() || result.Outcome() != harness.EffectOutcomeSucceeded || result.Receipt().Contract() != memorySnapshotResultContract {
		return nil, ErrMemorySnapshotEffectInvalid
	}
	var wire taskMemorySnapshotResultWire
	if err := json.Unmarshal(result.Receipt().Payload(), &wire); err != nil {
		return nil, fmt.Errorf("%w: decode result: %w", ErrMemorySnapshotEffectInvalid, err)
	}
	if wire.Snapshot == nil {
		return nil, nil
	}
	if _, err := enterprisememory.ToHarnessSnapshot(*wire.Snapshot, attemptID); err != nil || wire.Snapshot.Consumer != agentsdk.AgentMemoryConsumerTask {
		return nil, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	copy := *wire.Snapshot
	return &copy, nil
}

func (handler *memorySnapshotEffectHandler) authorize(ctx context.Context, reference ProviderEffectReference) (modulehost.TaskAuthorization, error) {
	authorization, err := handler.host.AuthorizeTask(ctx, modulehost.TaskAuthorizationRequest{
		TaskRunID: reference.TaskRunID, TenantID: reference.TenantID, ProcessID: reference.ProcessID, NodeInstanceID: reference.NodeInstanceID,
		TaskKey: reference.TaskKey, TaskVersion: reference.TaskVersion, Identity: reference.Identity,
		PreviousEvidence: append([]agentmodel.AgentAuthorizationEvidence(nil), reference.PreviousEvidence...),
	})
	if err != nil {
		return modulehost.TaskAuthorization{}, err
	}
	if !authorization.Principal.Known || authorization.Principal.TenantID != reference.TenantID || authorization.Task.Key != reference.TaskKey || authorization.Task.Version != reference.TaskVersion {
		return modulehost.TaskAuthorization{}, ErrMemorySnapshotEffectInvalid
	}
	return authorization, nil
}

func validTaskMemorySnapshotRequest(request MemorySnapshotEffectRequest) bool {
	return validProviderEffectReference(request.Reference) && strings.TrimSpace(request.AttemptID) != "" && len(request.AttemptID) <= 255 && request.FrozenAt > 0
}

func decodeTaskMemorySnapshotAuthorization(snapshot harness.InputSnapshot, reference ProviderEffectReference) (modulehost.TaskAuthorization, error) {
	if !snapshot.Valid() || snapshot.Contract() != providerEffectAuthorization || snapshot.Version() != 1 {
		return modulehost.TaskAuthorization{}, ErrMemorySnapshotEffectInvalid
	}
	var wire providerEffectAuthorizationWire
	if err := json.Unmarshal(snapshot.Payload(), &wire); err != nil {
		return modulehost.TaskAuthorization{}, errors.Join(ErrMemorySnapshotEffectInvalid, err)
	}
	if !validProviderAuthorization(wire.Authorization, reference) {
		return modulehost.TaskAuthorization{}, ErrMemorySnapshotEffectInvalid
	}
	return cloneProviderAuthorization(wire.Authorization), nil
}

func classifyTaskMemorySnapshotError(operation string, cause error) error {
	class, code, outcome := harness.FailureClassRetryable, "task_memory_snapshot_failed", harness.EffectOutcomeFailed
	if errors.Is(cause, context.Canceled) {
		class, code, outcome = harness.FailureClassCanceled, "task_memory_snapshot_cancelled", harness.EffectOutcomeCancelled
	} else if errors.Is(cause, context.DeadlineExceeded) {
		class, code = harness.FailureClassDeadline, "task_memory_snapshot_timeout"
	}
	return newProviderClassifiedError(outcome, class, code, fmt.Errorf("%s: %w", operation, cause))
}

var _ harnessports.EffectHandler = (*memorySnapshotEffectHandler)(nil)
