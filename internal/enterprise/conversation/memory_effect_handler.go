package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	MemoryEffectHandlerKey        = "conversation_memory_candidates"
	memoryEffectInputContract     = "enterprise.conversation.memory-candidates-input"
	memoryEffectAuthContract      = "enterprise.conversation.memory-candidates-authorization"
	memoryEffectPlanContract      = "enterprise.conversation.memory-candidates-plan"
	memoryDeliveryReceiptContract = "enterprise.conversation.memory-candidates-receipt"
	memoryEffectHandlerVersion    = "1"
)

var ErrMemoryEffectInvalid = errors.New("conversation Memory Effect invalid")

type MemoryEffectRequest struct {
	Authority      agentsdk.ConversationAuthority  `json:"authority"`
	ConversationID string                          `json:"conversation_id"`
	RunID          string                          `json:"run_id"`
	Context        agentsdk.MemoryContextRequest   `json:"context"`
	Candidates     []agentsdk.AgentMemoryCandidate `json:"candidates"`
}

type MemoryEffectAuthorization struct {
	Allowed bool   `json:"allowed"`
	Reason  string `json:"reason,omitempty"`
}

type MemoryEffectHost interface {
	AuthorizeConversationMemoryEffect(context.Context, MemoryEffectRequest) (MemoryEffectAuthorization, error)
	SubmitConversationMemoryCandidates(context.Context, MemoryEffectRequest) ([]agentsdk.AgentMemoryCandidateReceipt, error)
}

type memoryDeliveryReceiptWire struct {
	Receipts []agentsdk.AgentMemoryCandidateReceipt `json:"receipts"`
}

type memoryEffectHandler struct {
	descriptor harnessports.EffectDescriptor
	host       MemoryEffectHost
}

func NewMemoryEffectHandler(host MemoryEffectHost) (harnessports.EffectHandler, error) {
	if host == nil {
		return nil, ErrMemoryEffectInvalid
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindMemory, HandlerKey: MemoryEffectHandlerKey, Version: memoryEffectHandlerVersion,
		ResourceClass: "memory.candidates", Mutability: harnessports.EffectMutabilityWrite, Idempotency: harnessports.EffectIdempotencyKey,
		CommitPoint: "candidate_batch_submitted", Cancellation: harnessports.EffectCancellationUncertain, Timeout: harnessports.EffectTimeoutUncertain,
		SupportsReconcile: true,
	})
	if err != nil {
		return nil, errors.Join(ErrMemoryEffectInvalid, err)
	}
	return &memoryEffectHandler{descriptor: descriptor, host: host}, nil
}

func NewMemoryEffectRequest(effectID harness.EffectID, idempotencyKey string, request MemoryEffectRequest) (harness.EffectRequest, error) {
	if !validMemoryEffectRequest(request) {
		return harness.EffectRequest{}, ErrMemoryEffectInvalid
	}
	input, err := harness.FreezeInputSnapshot(memoryEffectInputContract, 1, request)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrMemoryEffectInvalid, err)
	}
	effect := harness.EffectRequest{ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindMemory, HandlerKey: MemoryEffectHandlerKey, HandlerVersion: memoryEffectHandlerVersion, Input: input}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrMemoryEffectInvalid
	}
	return effect, nil
}

func DecodeMemoryEffectRequest(effect harness.EffectRequest) (MemoryEffectRequest, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindMemory || effect.HandlerKey != MemoryEffectHandlerKey || effect.HandlerVersion != memoryEffectHandlerVersion || effect.Input.Contract() != memoryEffectInputContract || effect.Input.Version() != 1 {
		return MemoryEffectRequest{}, ErrMemoryEffectInvalid
	}
	var request MemoryEffectRequest
	if err := json.Unmarshal(effect.Input.Payload(), &request); err != nil {
		return MemoryEffectRequest{}, fmt.Errorf("%w: decode input: %w", ErrMemoryEffectInvalid, err)
	}
	if !validMemoryEffectRequest(request) {
		return MemoryEffectRequest{}, ErrMemoryEffectInvalid
	}
	return request, nil
}

func (handler *memoryEffectHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *memoryEffectHandler) Prepare(ctx context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	request, err := DecodeMemoryEffectRequest(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	authorization, err := handler.host.AuthorizeConversationMemoryEffect(ctx, request)
	if err != nil {
		return harness.PreparedEffect{}, classifyMemoryEffectError("authorize Memory Effect", err)
	}
	if !validMemoryEffectAuthorization(authorization) {
		return harness.PreparedEffect{}, ErrMemoryEffectInvalid
	}
	auth, err := harness.FreezeInputSnapshot(memoryEffectAuthContract, 1, authorization)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze authorization: %w", ErrMemoryEffectInvalid, err)
	}
	plan, err := harness.FreezeInputSnapshot(memoryEffectPlanContract, 1, request)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrMemoryEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, auth, plan)
}

func (handler *memoryEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.execute(ctx, prepared)
}

func (handler *memoryEffectHandler) Reconcile(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.execute(ctx, prepared)
}

func (handler *memoryEffectHandler) execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	request, err := handler.decodePlan(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	authorization, err := handler.host.AuthorizeConversationMemoryEffect(ctx, request)
	if err != nil {
		return harnessports.EffectResult{}, classifyMemoryEffectError("reauthorize Memory Effect", err)
	}
	if !validMemoryEffectAuthorization(authorization) {
		return harnessports.EffectResult{}, ErrMemoryEffectInvalid
	}
	var receipts []agentsdk.AgentMemoryCandidateReceipt
	if authorization.Allowed {
		receipts, err = handler.host.SubmitConversationMemoryCandidates(ctx, request)
		if err != nil {
			return harnessports.EffectResult{}, classifyMemoryEffectError("submit Memory candidates", err)
		}
	} else {
		receipts = memoryEffectDisposition(request.Candidates, agentsdk.AgentMemoryCandidateNotSubmitted, authorization.Reason)
	}
	if !validMemoryEffectReceipts(receipts, request.Candidates) {
		return harnessports.EffectResult{}, newMemoryClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "memory_candidate_receipt_invalid", ErrMemoryEffectInvalid)
	}
	receipt, err := harness.FreezeInputSnapshot(memoryDeliveryReceiptContract, 1, memoryDeliveryReceiptWire{Receipts: receipts})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze receipt: %w", ErrMemoryEffectInvalid, err)
	}
	return harnessports.NewEffectResult(harness.EffectOutcomeSucceeded, receipt)
}

func (handler *memoryEffectHandler) decodePlan(prepared harness.PreparedEffect) (MemoryEffectRequest, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Authorization().Contract() != memoryEffectAuthContract || prepared.Plan().Contract() != memoryEffectPlanContract {
		return MemoryEffectRequest{}, ErrMemoryEffectInvalid
	}
	var request MemoryEffectRequest
	if err := json.Unmarshal(prepared.Plan().Payload(), &request); err != nil || !validMemoryEffectRequest(request) {
		return MemoryEffectRequest{}, errors.Join(ErrMemoryEffectInvalid, err)
	}
	return request, nil
}

func DecodeMemoryEffectResult(result harnessports.EffectResult) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	if !result.Valid() || result.Outcome() != harness.EffectOutcomeSucceeded || result.Receipt().Contract() != memoryDeliveryReceiptContract {
		return nil, ErrMemoryEffectInvalid
	}
	var wire memoryDeliveryReceiptWire
	if err := json.Unmarshal(result.Receipt().Payload(), &wire); err != nil {
		return nil, fmt.Errorf("%w: decode receipt: %w", ErrMemoryEffectInvalid, err)
	}
	return append([]agentsdk.AgentMemoryCandidateReceipt(nil), wire.Receipts...), nil
}

func validMemoryEffectRequest(request MemoryEffectRequest) bool {
	if !request.Authority.Known || !stableEnterpriseText(request.ConversationID, 96) || !stableEnterpriseText(request.RunID, 255) || request.Context.Consumer != agentsdk.AgentMemoryConsumerConversation || request.Context.ConversationID != request.ConversationID || request.Context.RunID != request.RunID || len(request.Candidates) == 0 || len(request.Candidates) > 8 {
		return false
	}
	seen := make(map[string]bool, len(request.Candidates))
	for _, candidate := range request.Candidates {
		if !stableEnterpriseText(candidate.ID, 128) || seen[candidate.ID] || !stableEnterpriseText(candidate.Kind, 64) || !stableEnterpriseText(candidate.Scope, 64) || !stableEnterpriseText(candidate.Title, 128) || len(candidate.Content) == 0 || len(candidate.Content) > 512 {
			return false
		}
		seen[candidate.ID] = true
	}
	return true
}

func validMemoryEffectAuthorization(value MemoryEffectAuthorization) bool {
	return value.Allowed && value.Reason == "" || !value.Allowed && stableEnterpriseText(value.Reason, 128)
}

func validMemoryEffectReceipts(receipts []agentsdk.AgentMemoryCandidateReceipt, candidates []agentsdk.AgentMemoryCandidate) bool {
	if len(receipts) != len(candidates) {
		return false
	}
	for index, receipt := range receipts {
		if receipt.CandidateID != candidates[index].ID {
			return false
		}
		switch receipt.Disposition {
		case agentsdk.AgentMemoryCandidateDuplicate, agentsdk.AgentMemoryCandidateAutoApproved, agentsdk.AgentMemoryCandidateReviewRequired, agentsdk.AgentMemoryCandidateNotSubmitted, agentsdk.AgentMemoryCandidateFailed:
		default:
			return false
		}
	}
	return true
}

func memoryEffectDisposition(candidates []agentsdk.AgentMemoryCandidate, disposition, reason string) []agentsdk.AgentMemoryCandidateReceipt {
	receipts := make([]agentsdk.AgentMemoryCandidateReceipt, len(candidates))
	for index, candidate := range candidates {
		receipts[index] = agentsdk.AgentMemoryCandidateReceipt{CandidateID: candidate.ID, Disposition: disposition, Reason: reason}
	}
	return receipts
}

func classifyMemoryEffectError(operation string, cause error) error {
	class, code, outcome := harness.FailureClassTerminal, "memory_candidate_delivery_failed", harness.EffectOutcomeFailed
	if errors.Is(cause, context.Canceled) {
		class, code, outcome = harness.FailureClassCanceled, "memory_candidate_delivery_cancelled", harness.EffectOutcomeCancelled
	} else if errors.Is(cause, context.DeadlineExceeded) {
		class, code, outcome = harness.FailureClassUncertain, "memory_candidate_delivery_unknown", harness.EffectOutcomeUncertain
	}
	return newMemoryClassifiedError(outcome, class, code, fmt.Errorf("%s: %w", operation, cause))
}

func newMemoryClassifiedError(outcome harness.EffectOutcome, class harness.FailureClass, code string, cause error) error {
	failure, err := harness.NewEffectFailure(class, code)
	if err != nil {
		return errors.Join(ErrMemoryEffectInvalid, cause, err)
	}
	classified, err := harnessports.NewClassifiedEffectError(outcome, failure, cause)
	if err != nil {
		return errors.Join(ErrMemoryEffectInvalid, cause, err)
	}
	return classified
}

var _ harnessports.EffectHandler = (*memoryEffectHandler)(nil)
var _ harnessports.EffectReconciler = (*memoryEffectHandler)(nil)
