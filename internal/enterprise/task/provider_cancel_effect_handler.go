package task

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
	ProviderCancelEffectHandlerKey     = "task.provider.cancel"
	providerCancelEffectVersion        = "1"
	providerCancelInputContract        = "enterprise.task.provider-cancel-input"
	providerCancelAuthorization        = "enterprise.task.provider-cancel-authorization"
	providerCancelPlanContract         = "enterprise.task.provider-cancel-plan"
	providerCancelResultContract       = "enterprise.task.provider-cancel-result"
	providerCancelOperationScope       = "task.provider.cancel"
	providerCancelOperationKind        = "cancel"
	providerCancelUncertainFailure     = "task_provider_cancel_result_unknown"
	providerCancelBeforeRequestFailure = "task_provider_cancel_before_request"
)

var ErrProviderCancelEffectInvalid = errors.New("task provider Cancel Effect invalid")

// ProviderCancelReference is the complete, bounded cancellation intent frozen
// before TaskRunner.Cancel may cross the external side-effect boundary. The
// reason itself stays in the Task projection; only its digest enters Journal.
type ProviderCancelReference struct {
	TaskRunID, TenantID, ExternalRunID string
	RunAttempt, CancelAttempt             int
	ProviderCancelIdempotencyKey          string
	CancelRequestedAtUnixMilli            int64
	CancelReasonDigest                    harness.Digest
}

type providerCancelAuthorizationWire struct {
	TaskRunID, TenantID     string
	CancelRequestedAtUnixMilli int64
	CancelReasonDigest         harness.Digest
}

type providerCancelPlanWire struct {
	ExternalRunID, ProviderCancelIdempotencyKey string
}

type ProviderCancelOutcome struct {
	Status        agentsdk.ProviderRunStatus `json:"status"`
	ExternalRunID string                     `json:"external_run_id"`
	ErrorClass    string                     `json:"error_class,omitempty"`
	ErrorCode     string                     `json:"error_code,omitempty"`
	Retryable     bool                       `json:"retryable,omitempty"`
}

type providerCancelEffectHandler struct {
	descriptor harnessports.EffectDescriptor
	runner     agentsdk.TaskRunner
}

func NewProviderCancelEffectHandler(runner agentsdk.TaskRunner) (harnessports.EffectHandler, error) {
	if runner == nil {
		return nil, ErrProviderCancelEffectInvalid
	}
	descriptor, err := providerCancelEffectDescriptor()
	if err != nil {
		return nil, fmt.Errorf("%w: descriptor: %w", ErrProviderCancelEffectInvalid, err)
	}
	return &providerCancelEffectHandler{descriptor: descriptor, runner: runner}, nil
}

func NewProviderCancelEffectRequest(effectID harness.EffectID, reference ProviderCancelReference) (harness.EffectRequest, error) {
	if !validProviderCancelReference(reference) {
		return harness.EffectRequest{}, ErrProviderCancelEffectInvalid
	}
	input, err := harness.FreezeInputSnapshot(providerCancelInputContract, 1, reference)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrProviderCancelEffectInvalid, err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: providerCancelOperationScope, Kind: providerCancelOperationKind,
		RunAttempt: uint32(reference.RunAttempt), Step: 0, Attempt: uint32(reference.CancelAttempt),
	})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile operation: %w", ErrProviderCancelEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: reference.ProviderCancelIdempotencyKey, Kind: harness.EffectKindReconciliation,
		HandlerKey: ProviderCancelEffectHandlerKey, HandlerVersion: providerCancelEffectVersion, Operation: &operation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrProviderCancelEffectInvalid
	}
	return effect, nil
}

func DecodeProviderCancelEffectOutcome(result harnessports.EffectResult) (ProviderCancelOutcome, error) {
	if !result.Valid() || result.Receipt().Contract() != providerCancelResultContract || result.Receipt().Version() != 1 {
		return ProviderCancelOutcome{}, ErrProviderCancelEffectInvalid
	}
	var outcome ProviderCancelOutcome
	if err := json.Unmarshal(result.Receipt().Payload(), &outcome); err != nil {
		return ProviderCancelOutcome{}, fmt.Errorf("%w: decode result: %w", ErrProviderCancelEffectInvalid, err)
	}
	outcome.ExternalRunID = strings.TrimSpace(outcome.ExternalRunID)
	if !validProviderCancelOutcome(outcome) || outcome.ExternalRunID != result.ProviderOperationID() || result.IdempotencyReceipt() == "" {
		return ProviderCancelOutcome{}, ErrProviderCancelEffectInvalid
	}
	return outcome, nil
}

func (handler *providerCancelEffectHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *providerCancelEffectHandler) Prepare(_ context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	reference, err := decodeProviderCancelReference(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	authorization, err := harness.FreezeInputSnapshot(providerCancelAuthorization, 1, providerCancelAuthorizationWire{
		TaskRunID: reference.TaskRunID, TenantID: reference.TenantID,
		CancelRequestedAtUnixMilli: reference.CancelRequestedAtUnixMilli, CancelReasonDigest: reference.CancelReasonDigest,
	})
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze authorization: %w", ErrProviderCancelEffectInvalid, err)
	}
	plan, err := harness.FreezeInputSnapshot(providerCancelPlanContract, 1, providerCancelPlanWire{
		ExternalRunID: reference.ExternalRunID, ProviderCancelIdempotencyKey: reference.ProviderCancelIdempotencyKey,
	})
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrProviderCancelEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorization, plan)
}

func (handler *providerCancelEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.invoke(ctx, prepared, false)
}

func (handler *providerCancelEffectHandler) Reconcile(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.invoke(ctx, prepared, true)
}

func (handler *providerCancelEffectHandler) invoke(ctx context.Context, prepared harness.PreparedEffect, reconciling bool) (harnessports.EffectResult, error) {
	reference, err := handler.decodePrepared(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	if err = ctx.Err(); err != nil {
		// The Provider was not called, but a settled cancelled Effect could never
		// be retried by EffectRuntime. Preserve a reconciliation obligation with
		// the same idempotency key so the next lease holder can issue Cancel.
		result := agentsdk.TaskResult{Status: agentsdk.ProviderRunUnknown, ExternalRunID: reference.ExternalRunID}
		failure, failureErr := providerFailure(harness.FailureClassUncertain, providerCancelBeforeRequestFailure)
		if failureErr != nil {
			return harnessports.EffectResult{}, errors.Join(err, failureErr)
		}
		compiled, compileErr := compileProviderCancelResult(reference, result, harness.EffectOutcomeUncertain, &failure)
		if compileErr != nil {
			return harnessports.EffectResult{}, errors.Join(err, compileErr)
		}
		return compiled, newProviderClassifiedError(harness.EffectOutcomeUncertain, harness.FailureClassUncertain, failure.Code(), fmt.Errorf("cancel Task provider before request: %w", err))
	}
	result, cancelErr := handler.runner.Cancel(ctx, reference.ExternalRunID, reference.ProviderCancelIdempotencyKey)
	returnedID := strings.TrimSpace(result.ExternalRunID)
	if returnedID != "" && returnedID != reference.ExternalRunID {
		identityErr := fmt.Errorf("%w: provider changed external operation identity", ErrProviderCancelEffectInvalid)
		return handler.uncertain(reference, result, errors.Join(cancelErr, identityErr), reconciling)
	}
	result.ExternalRunID = reference.ExternalRunID
	if cancelErr == nil && result.Status == agentsdk.ProviderRunCancelled {
		return compileProviderCancelResult(reference, result, harness.EffectOutcomeSucceeded, nil)
	}
	if cancelErr == nil {
		cancelErr = fmt.Errorf("%w: provider returned cancellation status %q", ErrProviderCancelEffectInvalid, result.Status)
	}
	return handler.uncertain(reference, result, cancelErr, reconciling)
}

func (handler *providerCancelEffectHandler) uncertain(reference ProviderCancelReference, result agentsdk.TaskResult, cause error, reconciling bool) (harnessports.EffectResult, error) {
	if !validProviderResultStatus(result.Status) {
		result.Status = agentsdk.ProviderRunUnknown
	}
	result.ExternalRunID = reference.ExternalRunID
	failure, failureErr := providerFailure(harness.FailureClassUncertain, providerCancelUncertainFailure)
	if failureErr != nil {
		return harnessports.EffectResult{}, errors.Join(cause, failureErr)
	}
	compiled, compileErr := compileProviderCancelResult(reference, result, harness.EffectOutcomeUncertain, &failure)
	if compileErr != nil {
		return harnessports.EffectResult{}, errors.Join(cause, compileErr)
	}
	operation := "execute Task provider Cancel Effect"
	if reconciling {
		operation = "reconcile Task provider Cancel Effect"
	}
	return compiled, newProviderClassifiedError(harness.EffectOutcomeUncertain, harness.FailureClassUncertain, failure.Code(), fmt.Errorf("%s: %w", operation, cause))
}

func (handler *providerCancelEffectHandler) decodePrepared(prepared harness.PreparedEffect) (ProviderCancelReference, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Authorization().Contract() != providerCancelAuthorization || prepared.Authorization().Version() != 1 ||
		prepared.Plan().Contract() != providerCancelPlanContract || prepared.Plan().Version() != 1 {
		return ProviderCancelReference{}, ErrProviderCancelEffectInvalid
	}
	request := prepared.Request()
	reference, err := decodeProviderCancelReference(request)
	if err != nil {
		return ProviderCancelReference{}, err
	}
	var authorization providerCancelAuthorizationWire
	if err = json.Unmarshal(prepared.Authorization().Payload(), &authorization); err != nil {
		return ProviderCancelReference{}, fmt.Errorf("%w: decode authorization: %w", ErrProviderCancelEffectInvalid, err)
	}
	var plan providerCancelPlanWire
	if err = json.Unmarshal(prepared.Plan().Payload(), &plan); err != nil {
		return ProviderCancelReference{}, fmt.Errorf("%w: decode plan: %w", ErrProviderCancelEffectInvalid, err)
	}
	if authorization.TaskRunID != reference.TaskRunID || authorization.TenantID != reference.TenantID ||
		authorization.CancelRequestedAtUnixMilli != reference.CancelRequestedAtUnixMilli || authorization.CancelReasonDigest != reference.CancelReasonDigest ||
		plan.ExternalRunID != reference.ExternalRunID || plan.ProviderCancelIdempotencyKey != reference.ProviderCancelIdempotencyKey {
		return ProviderCancelReference{}, ErrProviderCancelEffectInvalid
	}
	return reference, nil
}

func decodeProviderCancelReference(effect harness.EffectRequest) (ProviderCancelReference, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindReconciliation || effect.HandlerKey != ProviderCancelEffectHandlerKey || effect.HandlerVersion != providerCancelEffectVersion ||
		effect.Operation == nil || effect.Input.Contract() != providerCancelInputContract || effect.Input.Version() != 1 {
		return ProviderCancelReference{}, ErrProviderCancelEffectInvalid
	}
	var reference ProviderCancelReference
	if err := json.Unmarshal(effect.Input.Payload(), &reference); err != nil {
		return ProviderCancelReference{}, fmt.Errorf("%w: decode input: %w", ErrProviderCancelEffectInvalid, err)
	}
	if !validProviderCancelReference(reference) || effect.IdempotencyKey != reference.ProviderCancelIdempotencyKey || !providerCancelOperationMatches(*effect.Operation, reference) {
		return ProviderCancelReference{}, ErrProviderCancelEffectInvalid
	}
	return reference, nil
}

func compileProviderCancelResult(reference ProviderCancelReference, result agentsdk.TaskResult, outcome harness.EffectOutcome, failure *harness.EffectFailure) (harnessports.EffectResult, error) {
	value := ProviderCancelOutcome{
		Status: result.Status, ExternalRunID: reference.ExternalRunID,
		ErrorClass: strings.TrimSpace(result.ErrorClass), ErrorCode: strings.TrimSpace(result.ErrorCode), Retryable: result.Retryable,
	}
	if !validProviderCancelOutcome(value) {
		return harnessports.EffectResult{}, ErrProviderCancelEffectInvalid
	}
	receipt, err := harness.FreezeInputSnapshot(providerCancelResultContract, 1, value)
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze result: %w", ErrProviderCancelEffectInvalid, err)
	}
	return harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
		Outcome: outcome, Receipt: receipt, ProviderOperation: reference.ExternalRunID,
		IdempotencyReceipt: reference.ProviderCancelIdempotencyKey, Failure: failure,
	})
}

func validProviderCancelReference(reference ProviderCancelReference) bool {
	return stableProviderText(reference.TaskRunID, 255) && stableProviderText(reference.TenantID, 255) &&
		stableProviderText(reference.ExternalRunID, 255) && stableProviderText(reference.ProviderCancelIdempotencyKey, 255) &&
		reference.RunAttempt > 0 && reference.RunAttempt <= 1_000_000 && reference.CancelAttempt > 0 && reference.CancelAttempt <= 1_000_000 &&
		reference.CancelRequestedAtUnixMilli > 0 && reference.CancelReasonDigest.Valid()
}

func providerCancelOperationMatches(operation harness.EffectOperation, reference ProviderCancelReference) bool {
	return operation.Valid() && operation.Scope() == providerCancelOperationScope && operation.Kind() == providerCancelOperationKind &&
		operation.RunAttempt() == uint32(reference.RunAttempt) && operation.Step() == 0 && operation.Attempt() == uint32(reference.CancelAttempt)
}

func validProviderCancelOutcome(outcome ProviderCancelOutcome) bool {
	return validProviderResultStatus(outcome.Status) && stableProviderText(outcome.ExternalRunID, 255) &&
		stableProviderOptionalText(outcome.ErrorClass, 128) && stableProviderOptionalText(outcome.ErrorCode, 128)
}
