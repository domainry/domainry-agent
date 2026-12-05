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
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	MemoryCandidateEffectHandlerKey = "task.memory.candidates"
	memoryCandidateEffectVersion    = "1"
	memoryCandidateInputContract    = "enterprise.task.memory-candidates-input"
	memoryCandidatePlanContract     = "enterprise.task.memory-candidates-plan"
	memoryCandidateReceiptContract  = "enterprise.task.memory-candidates-receipt"
	memoryCandidateOperationScope   = "task.memory"
	memoryCandidateOperationKind    = "candidate-delivery"
)

var ErrMemoryCandidateEffectInvalid = errors.New("task Memory Candidate Effect invalid")

type MemoryCandidateEffectRequest struct {
	Reference  ProviderEffectReference         `json:"reference"`
	Candidates []agentsdk.AgentMemoryCandidate `json:"candidates"`
}

type TaskMemoryCandidateSubmitter interface {
	SubmitTaskMemoryCandidates(context.Context, ProviderEffectReference, modulehost.TaskAuthorization, []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error)
}

type memoryCandidateReceiptWire struct {
	Receipts []agentsdk.AgentMemoryCandidateReceipt `json:"receipts"`
}

type memoryCandidateEffectHandler struct {
	descriptor harnessports.EffectDescriptor
	host       modulehost.TaskHost
	submitter  TaskMemoryCandidateSubmitter
}

func NewMemoryCandidateEffectHandler(host modulehost.TaskHost, submitter TaskMemoryCandidateSubmitter) (harnessports.EffectHandler, error) {
	if host == nil || submitter == nil {
		return nil, ErrMemoryCandidateEffectInvalid
	}
	descriptor, err := memoryCandidateEffectDescriptor()
	if err != nil {
		return nil, errors.Join(ErrMemoryCandidateEffectInvalid, err)
	}
	return &memoryCandidateEffectHandler{descriptor: descriptor, host: host, submitter: submitter}, nil
}

func NewMemoryCandidateEffectRequest(effectID harness.EffectID, idempotencyKey string, request MemoryCandidateEffectRequest) (harness.EffectRequest, error) {
	request.Reference = cloneProviderEffectReference(request.Reference)
	request.Candidates = append([]agentsdk.AgentMemoryCandidate(nil), request.Candidates...)
	if !validTaskMemoryCandidateEffectRequest(request) {
		return harness.EffectRequest{}, ErrMemoryCandidateEffectInvalid
	}
	input, err := harness.FreezeInputSnapshot(memoryCandidateInputContract, 1, request)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrMemoryCandidateEffectInvalid, err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: memoryCandidateOperationScope, Kind: memoryCandidateOperationKind,
		RunAttempt: uint32(request.Reference.RunAttempt), Step: 0, Attempt: 1,
	})
	if err != nil {
		return harness.EffectRequest{}, errors.Join(ErrMemoryCandidateEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindMemory,
		HandlerKey: MemoryCandidateEffectHandlerKey, HandlerVersion: memoryCandidateEffectVersion,
		Operation: &operation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrMemoryCandidateEffectInvalid
	}
	return effect, nil
}

func DecodeMemoryCandidateEffectRequest(effect harness.EffectRequest) (MemoryCandidateEffectRequest, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindMemory || effect.HandlerKey != MemoryCandidateEffectHandlerKey || effect.HandlerVersion != memoryCandidateEffectVersion || effect.Input.Contract() != memoryCandidateInputContract || effect.Input.Version() != 1 || effect.Operation == nil {
		return MemoryCandidateEffectRequest{}, ErrMemoryCandidateEffectInvalid
	}
	var request MemoryCandidateEffectRequest
	if err := json.Unmarshal(effect.Input.Payload(), &request); err != nil {
		return MemoryCandidateEffectRequest{}, fmt.Errorf("%w: decode input: %w", ErrMemoryCandidateEffectInvalid, err)
	}
	operation := effect.Operation
	if !validTaskMemoryCandidateEffectRequest(request) || operation.Scope() != memoryCandidateOperationScope || operation.Kind() != memoryCandidateOperationKind || operation.RunAttempt() != uint32(request.Reference.RunAttempt) || operation.Step() != 0 || operation.Attempt() != 1 {
		return MemoryCandidateEffectRequest{}, ErrMemoryCandidateEffectInvalid
	}
	return request, nil
}

func (handler *memoryCandidateEffectHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *memoryCandidateEffectHandler) Prepare(ctx context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	request, err := DecodeMemoryCandidateEffectRequest(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	authorization, err := handler.authorize(ctx, request.Reference)
	if err != nil {
		return harness.PreparedEffect{}, classifyTaskMemoryCandidateAuthorization("authorize Task Memory Candidate Effect", err)
	}
	authorizationSnapshot, err := freezeProviderAuthorization(authorization)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	plan, err := harness.FreezeInputSnapshot(memoryCandidatePlanContract, 1, request)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrMemoryCandidateEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorizationSnapshot, plan)
}

func (handler *memoryCandidateEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.execute(ctx, prepared)
}

func (handler *memoryCandidateEffectHandler) Reconcile(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.execute(ctx, prepared)
}

func (handler *memoryCandidateEffectHandler) execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	request, expected, err := handler.decodePlan(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	current, err := handler.authorize(ctx, request.Reference)
	if err != nil {
		return harnessports.EffectResult{}, classifyTaskMemoryCandidateAuthorization("reauthorize Task Memory Candidate Effect", err)
	}
	if !equalProviderAuthorization(expected, current) {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "task_memory_candidate_authorization_changed", ErrMemoryCandidateEffectInvalid)
	}
	receipts, err := handler.submitter.SubmitTaskMemoryCandidates(ctx, request.Reference, current, request.Candidates)
	if err != nil {
		return harnessports.EffectResult{}, classifyTaskMemoryCandidateSubmission("submit Task Memory candidate collection", err)
	}
	if !validTaskMemoryCandidateEffectReceipts(receipts, request.Candidates) {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "task_memory_candidate_receipt_invalid", ErrMemoryCandidateEffectInvalid)
	}
	receipt, err := harness.FreezeInputSnapshot(memoryCandidateReceiptContract, 1, memoryCandidateReceiptWire{Receipts: receipts})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze receipt: %w", ErrMemoryCandidateEffectInvalid, err)
	}
	return harnessports.NewEffectResult(harness.EffectOutcomeSucceeded, receipt)
}

func (handler *memoryCandidateEffectHandler) decodePlan(prepared harness.PreparedEffect) (MemoryCandidateEffectRequest, modulehost.TaskAuthorization, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Authorization().Contract() != providerEffectAuthorization || prepared.Plan().Contract() != memoryCandidatePlanContract {
		return MemoryCandidateEffectRequest{}, modulehost.TaskAuthorization{}, ErrMemoryCandidateEffectInvalid
	}
	var request MemoryCandidateEffectRequest
	if err := json.Unmarshal(prepared.Plan().Payload(), &request); err != nil || !validTaskMemoryCandidateEffectRequest(request) {
		return MemoryCandidateEffectRequest{}, modulehost.TaskAuthorization{}, errors.Join(ErrMemoryCandidateEffectInvalid, err)
	}
	authorization, err := decodeTaskMemorySnapshotAuthorization(prepared.Authorization(), request.Reference)
	if err != nil {
		return MemoryCandidateEffectRequest{}, modulehost.TaskAuthorization{}, err
	}
	return request, authorization, nil
}

func (handler *memoryCandidateEffectHandler) authorize(ctx context.Context, reference ProviderEffectReference) (modulehost.TaskAuthorization, error) {
	authorization, err := handler.host.AuthorizeTask(ctx, modulehost.TaskAuthorizationRequest{
		TaskRunID: reference.TaskRunID, TenantID: reference.TenantID, ProcessID: reference.ProcessID, NodeInstanceID: reference.NodeInstanceID,
		TaskKey: reference.TaskKey, TaskVersion: reference.TaskVersion, Identity: reference.Identity,
		PreviousEvidence: append([]agentmodel.AgentAuthorizationEvidence(nil), reference.PreviousEvidence...),
	})
	if err != nil {
		return modulehost.TaskAuthorization{}, err
	}
	if !authorization.Principal.Known || authorization.Principal.TenantID != reference.TenantID || authorization.Task.Key != reference.TaskKey || authorization.Task.Version != reference.TaskVersion {
		return modulehost.TaskAuthorization{}, ErrMemoryCandidateEffectInvalid
	}
	return authorization, nil
}

func DecodeMemoryCandidateEffectResult(result harnessports.EffectResult) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	if !result.Valid() || result.Outcome() != harness.EffectOutcomeSucceeded || result.Receipt().Contract() != memoryCandidateReceiptContract {
		return nil, ErrMemoryCandidateEffectInvalid
	}
	var wire memoryCandidateReceiptWire
	if err := json.Unmarshal(result.Receipt().Payload(), &wire); err != nil {
		return nil, fmt.Errorf("%w: decode receipt: %w", ErrMemoryCandidateEffectInvalid, err)
	}
	return append([]agentsdk.AgentMemoryCandidateReceipt(nil), wire.Receipts...), nil
}

func validTaskMemoryCandidateEffectRequest(request MemoryCandidateEffectRequest) bool {
	if !validProviderEffectReference(request.Reference) || len(request.Candidates) == 0 || len(request.Candidates) > 8 {
		return false
	}
	seen := make(map[string]bool, len(request.Candidates))
	for _, candidate := range request.Candidates {
		if !stableTaskText(candidate.ID, 128) || seen[candidate.ID] || !stableTaskText(candidate.Kind, 64) || !stableTaskText(candidate.Scope, 64) || !stableTaskText(candidate.Title, 128) || strings.TrimSpace(candidate.Content) == "" || len(candidate.Content) > 512 || strings.TrimSpace(candidate.Source.ProviderKey) == "" || strings.TrimSpace(candidate.Source.SourceID) == "" {
			return false
		}
		seen[candidate.ID] = true
	}
	return true
}

func validTaskMemoryCandidateEffectReceipts(receipts []agentsdk.AgentMemoryCandidateReceipt, candidates []agentsdk.AgentMemoryCandidate) bool {
	if len(receipts) != len(candidates) {
		return false
	}
	for index, receipt := range receipts {
		if receipt.CandidateID != candidates[index].ID || len(receipt.MemoryID) > 256 || len(receipt.Revision) > 128 || len(receipt.Reason) > 512 {
			return false
		}
		switch receipt.Disposition {
		case agentsdk.AgentMemoryCandidateDuplicate, agentsdk.AgentMemoryCandidateAutoApproved, agentsdk.AgentMemoryCandidateReviewRequired:
			if strings.TrimSpace(receipt.MemoryID) == "" || strings.TrimSpace(receipt.Revision) == "" {
				return false
			}
		case agentsdk.AgentMemoryCandidateNotSubmitted, agentsdk.AgentMemoryCandidateFailed:
			if receipt.MemoryID != "" || receipt.Revision != "" || strings.TrimSpace(receipt.Reason) == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func classifyTaskMemoryCandidateAuthorization(operation string, cause error) error {
	return newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "task_memory_candidate_authorization_failed", fmt.Errorf("%s: %w", operation, cause))
}

func classifyTaskMemoryCandidateSubmission(operation string, cause error) error {
	return newProviderClassifiedError(harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "task_memory_candidate_submission_uncertain", fmt.Errorf("%s: %w", operation, cause))
}

var _ harnessports.EffectHandler = (*memoryCandidateEffectHandler)(nil)
var _ harnessports.EffectReconciler = (*memoryCandidateEffectHandler)(nil)
