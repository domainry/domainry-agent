package interactive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/enterprise/effectusage"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	ModelEffectHandlerKey     = "interactive.model"
	modelEffectVersion        = "1"
	modelEffectInputContract  = "enterprise.interactive.model-input"
	modelEffectAuthorization  = "enterprise.interactive.model-authorization"
	modelEffectPlanContract   = "enterprise.interactive.model-plan"
	modelEffectResultContract = "enterprise.interactive.model-result"
	modelEffectUsageContract  = "enterprise.interactive.model-usage"
	modelEffectOperationScope = "interactive.model"
	modelEffectOperationKind  = "run"
)

var ErrModelEffectInvalid = errors.New("interactive Model Effect invalid")

// ModelEffectAuthority is the stable authorization identity needed to
// reauthorize one admitted Interactive model call. Request/causation IDs and
// credentials are deliberately excluded from the durable Effect input.
type ModelEffectAuthority struct {
	TenantID              string `json:"tenant_id"`
	UserID                string `json:"user_id"`
	RoleKey               string `json:"role_key"`
	AuthorizationRevision string `json:"authorization_revision,omitempty"`
	ActionKey             string `json:"action_key,omitempty"`
}

type ModelEffectRequest struct {
	RunID          string                      `json:"run_id"`
	RunAttempt     int                         `json:"run_attempt"`
	ModelAttempt   int                         `json:"model_attempt"`
	Authority      ModelEffectAuthority        `json:"authority"`
	Model          harness.SnapshotRef         `json:"model"`
	TimeoutSeconds int                         `json:"timeout_seconds"`
	Request        agentsdk.InteractiveRequest `json:"request"`
}

// ModelEffectHost owns the current product authorization check. The Handler
// owns Provider invocation and cannot execute it before the frozen plan has
// been committed by EffectRuntime.
type ModelEffectHost interface {
	AuthorizeInteractiveModelEffect(context.Context, ModelEffectRequest) error
}

type modelEffectAuthorizationWire struct {
	Granted     bool           `json:"granted"`
	ModelDigest harness.Digest `json:"model_digest"`
}

type modelEffectResultWire struct {
	Result agentsdk.InteractiveResult `json:"result"`
}

type modelEffectHandler struct {
	descriptor harnessports.EffectDescriptor
	runner     agentsdk.InteractiveRunner
	models     ModelSnapshotProvider
	host       ModelEffectHost
}

func NewModelEffectHandler(runner agentsdk.InteractiveRunner, host ModelEffectHost) (harnessports.EffectHandler, error) {
	models, ok := runner.(ModelSnapshotProvider)
	if runner == nil || host == nil || !ok {
		return nil, ErrModelEffectInvalid
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindModel, HandlerKey: ModelEffectHandlerKey, Version: modelEffectVersion,
		ResourceClass: "model.interactive", Mutability: harnessports.EffectMutabilityRead,
		Idempotency: harnessports.EffectIdempotencyKey, CommitPoint: "provider_request_sent",
		Cancellation: harnessports.EffectCancellationCooperative, Timeout: harnessports.EffectTimeoutCooperative,
	})
	if err != nil {
		return nil, errors.Join(ErrModelEffectInvalid, err)
	}
	return &modelEffectHandler{descriptor: descriptor, runner: runner, models: models, host: host}, nil
}

func NewModelEffectRequest(effectID harness.EffectID, idempotencyKey string, request ModelEffectRequest) (harness.EffectRequest, error) {
	if !validModelEffectRequest(request) {
		return harness.EffectRequest{}, ErrModelEffectInvalid
	}
	input, err := harness.FreezeInputSnapshot(modelEffectInputContract, 1, request)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrModelEffectInvalid, err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: modelEffectOperationScope, Kind: modelEffectOperationKind,
		RunAttempt: uint32(request.RunAttempt), Step: 0, Attempt: uint32(request.ModelAttempt),
	})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile operation: %w", ErrModelEffectInvalid, err)
	}
	reservation, err := harness.NewBudgetUsage(harness.BudgetUsageSpec{Steps: int64(request.Request.MaxSteps), ModelAttempts: 1})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile budget reservation: %w", ErrModelEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindModel,
		HandlerKey: ModelEffectHandlerKey, HandlerVersion: modelEffectVersion, Operation: &operation, Reservation: reservation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrModelEffectInvalid
	}
	return effect, nil
}

func DecodeModelEffectRequest(effect harness.EffectRequest) (ModelEffectRequest, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindModel || effect.HandlerKey != ModelEffectHandlerKey || effect.HandlerVersion != modelEffectVersion ||
		effect.Operation == nil || effect.Input.Contract() != modelEffectInputContract || effect.Input.Version() != 1 {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	var request ModelEffectRequest
	if err := json.Unmarshal(effect.Input.Payload(), &request); err != nil {
		return ModelEffectRequest{}, fmt.Errorf("%w: decode input: %w", ErrModelEffectInvalid, err)
	}
	if !validModelEffectRequest(request) || !modelEffectOperationMatches(*effect.Operation, request) {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	return request, nil
}

func (handler *modelEffectHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *modelEffectHandler) Prepare(ctx context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	request, err := DecodeModelEffectRequest(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	if err = handler.validateCurrentModel(ctx, request.Model); err != nil {
		return harness.PreparedEffect{}, classifyModelEffectError("validate Interactive Model", err)
	}
	if err = handler.host.AuthorizeInteractiveModelEffect(ctx, request); err != nil {
		return harness.PreparedEffect{}, classifyModelEffectError("authorize Interactive Model Effect", err)
	}
	authorization, err := harness.FreezeInputSnapshot(modelEffectAuthorization, 1, modelEffectAuthorizationWire{Granted: true, ModelDigest: request.Model.Digest})
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze authorization: %w", ErrModelEffectInvalid, err)
	}
	plan, err := harness.FreezeInputSnapshot(modelEffectPlanContract, 1, request)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrModelEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorization, plan)
}

func (handler *modelEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	request, err := handler.decodePlan(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	if err = handler.validateCurrentModel(ctx, request.Model); err != nil {
		return harnessports.EffectResult{}, classifyModelEffectError("revalidate Interactive Model", err)
	}
	if err = handler.host.AuthorizeInteractiveModelEffect(ctx, request); err != nil {
		return harnessports.EffectResult{}, classifyModelEffectError("reauthorize Interactive Model Effect", err)
	}
	result, err := handler.runner.Run(ctx, request.Request)
	if err != nil {
		return harnessports.EffectResult{}, classifyModelEffectError("invoke Interactive Model Effect", err)
	}
	if strings.TrimSpace(result.RunID) == "" {
		result.RunID = request.RunID
	}
	return compileModelEffectResult(request.RunID, result)
}

func (handler *modelEffectHandler) validateCurrentModel(ctx context.Context, expected harness.SnapshotRef) error {
	actual, err := handler.models.InteractiveModelSnapshot(ctx)
	if err != nil {
		return fmt.Errorf("describe Interactive Model: %w", err)
	}
	if !actual.Valid() || actual != expected {
		return fmt.Errorf("Interactive Model snapshot changed: %w", ErrModelEffectInvalid)
	}
	return nil
}

func (handler *modelEffectHandler) decodePlan(prepared harness.PreparedEffect) (ModelEffectRequest, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Authorization().Contract() != modelEffectAuthorization || prepared.Authorization().Version() != 1 ||
		prepared.Plan().Contract() != modelEffectPlanContract || prepared.Plan().Version() != 1 {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	var authorization modelEffectAuthorizationWire
	if err := json.Unmarshal(prepared.Authorization().Payload(), &authorization); err != nil {
		return ModelEffectRequest{}, fmt.Errorf("%w: decode authorization: %w", ErrModelEffectInvalid, err)
	}
	var request ModelEffectRequest
	if err := json.Unmarshal(prepared.Plan().Payload(), &request); err != nil {
		return ModelEffectRequest{}, fmt.Errorf("%w: decode plan: %w", ErrModelEffectInvalid, err)
	}
	if !authorization.Granted || authorization.ModelDigest != request.Model.Digest || !validModelEffectRequest(request) {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	if !bytes.Equal(prepared.Request().Input.Payload(), prepared.Plan().Payload()) || prepared.Request().Operation == nil || !modelEffectOperationMatches(*prepared.Request().Operation, request) {
		return ModelEffectRequest{}, ErrModelEffectInvalid
	}
	return request, nil
}

func compileModelEffectResult(runID string, result agentsdk.InteractiveResult) (harnessports.EffectResult, error) {
	if strings.TrimSpace(runID) == "" || strings.TrimSpace(result.RunID) != strings.TrimSpace(runID) || strings.TrimSpace(result.Status) == "" {
		return harnessports.EffectResult{}, newModelClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "interactive_model_result_invalid", ErrModelEffectInvalid)
	}
	usage := result.Usage
	result.Usage = nil
	receipt, err := harness.FreezeInputSnapshot(modelEffectResultContract, 1, modelEffectResultWire{Result: result})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze result: %w", ErrModelEffectInvalid, err)
	}
	usageSnapshot, usageErr := effectusage.FromMapWithBase(modelEffectUsageContract, usage, harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1})
	if usageErr != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze usage: %w", ErrModelEffectInvalid, usageErr)
	}
	return harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{Outcome: harness.EffectOutcomeSucceeded, Receipt: receipt, Usage: usageSnapshot})
}

func DecodeModelEffectResult(result harnessports.EffectResult) (agentsdk.InteractiveResult, error) {
	if !result.Valid() || result.Outcome() != harness.EffectOutcomeSucceeded || result.Receipt().Contract() != modelEffectResultContract || result.Receipt().Version() != 1 {
		return agentsdk.InteractiveResult{}, ErrModelEffectInvalid
	}
	var wire modelEffectResultWire
	if err := json.Unmarshal(result.Receipt().Payload(), &wire); err != nil {
		return agentsdk.InteractiveResult{}, fmt.Errorf("%w: decode result: %w", ErrModelEffectInvalid, err)
	}
	if usage := result.Usage(); usage != nil {
		value, err := effectusage.DecodeMap(usage, modelEffectUsageContract)
		if err != nil {
			return agentsdk.InteractiveResult{}, fmt.Errorf("%w: decode usage: %w", ErrModelEffectInvalid, err)
		}
		wire.Result.Usage = value
	}
	if strings.TrimSpace(wire.Result.RunID) == "" || strings.TrimSpace(wire.Result.Status) == "" {
		return agentsdk.InteractiveResult{}, ErrModelEffectInvalid
	}
	return wire.Result, nil
}

func validModelEffectRequest(request ModelEffectRequest) bool {
	authority, modelRequest := request.Authority, request.Request
	return stableModelText(request.RunID, 255) && stableModelText(authority.TenantID, 255) && stableModelText(authority.UserID, 255) &&
		stableModelText(authority.RoleKey, 255) && stableOptionalModelText(authority.AuthorizationRevision, 255) && stableOptionalModelText(authority.ActionKey, 255) &&
		request.RunAttempt > 0 && request.RunAttempt <= 1_000_000 && request.ModelAttempt > 0 && request.ModelAttempt <= 1_000_000 &&
		request.Model.Valid() && request.TimeoutSeconds > 0 && request.TimeoutSeconds <= 86400 && modelRequest.RunID == request.RunID &&
		stableModelText(modelRequest.SessionID, 255) && stableModelText(modelRequest.IdempotencyKey, 255) && strings.TrimSpace(modelRequest.Message) != "" &&
		modelRequest.ExecutionCredential == "" && !modelRequest.Deadline.IsZero() && modelRequest.Context.Principal.TenantID == authority.TenantID &&
		modelRequest.Context.Principal.UserID == authority.UserID && modelRequest.Context.Principal.RoleKey == authority.RoleKey &&
		modelRequest.Context.Principal.AuthorizationRevision == authority.AuthorizationRevision
}

func modelEffectOperationMatches(operation harness.EffectOperation, request ModelEffectRequest) bool {
	return operation.Valid() && operation.Scope() == modelEffectOperationScope && operation.Kind() == modelEffectOperationKind &&
		operation.RunAttempt() == uint32(request.RunAttempt) && operation.Step() == 0 && operation.Attempt() == uint32(request.ModelAttempt)
}

func classifyModelEffectError(operation string, cause error) error {
	if cause == nil {
		return nil
	}
	outcome, class, code := harness.EffectOutcomeFailed, harness.FailureClassTerminal, "interactive_model_failed"
	switch {
	case errors.Is(cause, context.Canceled):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassCanceled, "interactive_model_cancelled"
	case errors.Is(cause, context.DeadlineExceeded):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassDeadline, "interactive_model_timeout"
	default:
		var coded *agentsdk.Error
		if errors.As(cause, &coded) {
			switch coded.Class {
			case "bad_request", "conflict":
				class, code = harness.FailureClassInvalidContract, "interactive_model_request_invalid"
			case "forbidden":
				class, code = harness.FailureClassAuthorization, "interactive_model_access_denied"
			case "unavailable", "rate_limited":
				class, code = harness.FailureClassRetryable, "interactive_model_unavailable"
			}
		}
	}
	return newModelClassifiedError(outcome, class, code, fmt.Errorf("%s: %w", operation, cause))
}

func newModelClassifiedError(outcome harness.EffectOutcome, class harness.FailureClass, code string, cause error) error {
	failure, err := harness.NewEffectFailure(class, code)
	if err != nil {
		return errors.Join(ErrModelEffectInvalid, cause, err)
	}
	classified, err := harnessports.NewClassifiedEffectError(outcome, failure, cause)
	if err != nil {
		return errors.Join(ErrModelEffectInvalid, cause, err)
	}
	return classified
}

func stableModelText(value string, maxBytes int) bool {
	return value != "" && len(value) <= maxBytes && strings.TrimSpace(value) == value && !strings.ContainsAny(value, "\x00\r\n\t")
}

func stableOptionalModelText(value string, maxBytes int) bool {
	return value == "" || stableModelText(value, maxBytes)
}

var _ harnessports.EffectHandler = (*modelEffectHandler)(nil)
