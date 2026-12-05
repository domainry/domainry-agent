package task

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-agent/internal/enterprise/effectusage"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	ProviderEffectHandlerKey          = "task.provider"
	providerEffectVersion             = "1"
	providerEffectInputContract       = "enterprise.task.provider-effect-input"
	providerEffectAuthorization       = "enterprise.task.provider-effect-authorization"
	providerEffectPlanContract        = "enterprise.task.provider-effect-plan"
	providerEffectResultContract      = "enterprise.task.provider-effect-result"
	providerEffectUsageContract       = "enterprise.task.provider-effect-usage"
	providerEffectOperationScope      = "task.provider"
	providerEffectOperationKind       = "execute"
	maximumProviderEffectPollInterval = 30 * time.Second
)

var (
	ErrProviderEffectInvalid   = errors.New("task provider Effect invalid")
	ErrProviderEffectUncertain = errors.New("task provider outcome uncertain")
)

// ProviderEffectReference is the small, immutable identity persisted in the
// Effect Journal. Task input, frozen Memory and attachment bytes stay in their
// owning stores and are loaded through ProviderEffectInputLoader only after
// the Effect has been committed. This avoids copying a potentially large Task
// payload into every Journal record.
type ProviderEffectReference struct {
	TaskRunID, TenantID, ProcessID, NodeInstanceID string
	TaskKey, TaskVersion                              string
	RunAttempt, ProviderAttempt                       int
	Identity                                          agentsdk.ExecutionIdentity
	PreviousEvidence                                  []agentmodel.AgentAuthorizationEvidence
	BusinessIdempotencyKey                            string
	ProviderAttemptIdempotencyKey                     string
}

// ProviderEffectInput is an owned execution snapshot returned by the
// application adapter. Attachments contain materialized bytes; the loader must
// verify their stored digest before returning. The Handler never persists this
// value in PreparedEffect.
type ProviderEffectInput struct {
	Input            map[string]any
	Attachments      []agentsdk.TaskAttachment
	MemoryPreference agentsdk.AgentMemoryPreference
	MemoryContext    *agentsdk.MemoryContextSnapshot
	TimeoutSeconds   int
	MaxToolCalls     int
	MaxCostUnits     int
	UsedToolCalls    int
	UsedCostUnits    int
	CredentialTTL    int
}

type ProviderEffectInputLoader interface {
	LoadTaskProviderEffectInput(context.Context, ProviderEffectReference, modulehost.TaskAuthorization) (ProviderEffectInput, error)
}

type providerEffectAuthorizationWire struct {
	Authorization modulehost.TaskAuthorization `json:"authorization"`
}

type providerEffectResultWire struct {
	Result         agentsdk.TaskResult `json:"result"`
	RawEvidenceRef string              `json:"raw_evidence_ref,omitempty"`
}

// ProviderEffectOutcome is the typed receipt consumed by the Enterprise Task
// projection after EffectRuntime has durably settled the external call.
type ProviderEffectOutcome struct {
	Result         agentsdk.TaskResult
	RawEvidenceRef string
	FailureClass   harness.FailureClass
}

type providerEffectHandler struct {
	descriptor   harnessports.EffectDescriptor
	runner       agentsdk.TaskRunner
	host         modulehost.TaskHost
	inputs       ProviderEffectInputLoader
	pollInterval time.Duration
}

func NewProviderEffectHandler(runner agentsdk.TaskRunner, host modulehost.TaskHost, inputs ProviderEffectInputLoader, pollInterval time.Duration) (harnessports.EffectHandler, error) {
	if runner == nil || host == nil || inputs == nil || pollInterval <= 0 || pollInterval > maximumProviderEffectPollInterval {
		return nil, ErrProviderEffectInvalid
	}
	descriptor, err := providerEffectDescriptor()
	if err != nil {
		return nil, fmt.Errorf("%w: descriptor: %w", ErrProviderEffectInvalid, err)
	}
	return &providerEffectHandler{descriptor: descriptor, runner: runner, host: host, inputs: inputs, pollInterval: pollInterval}, nil
}

func NewProviderEffectRequest(effectID harness.EffectID, reference ProviderEffectReference) (harness.EffectRequest, error) {
	reference = cloneProviderEffectReference(reference)
	if !validProviderEffectReference(reference) {
		return harness.EffectRequest{}, ErrProviderEffectInvalid
	}
	input, err := harness.FreezeInputSnapshot(providerEffectInputContract, 1, reference)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrProviderEffectInvalid, err)
	}
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{
		Scope: providerEffectOperationScope, Kind: providerEffectOperationKind,
		RunAttempt: uint32(reference.RunAttempt), Step: 0, Attempt: uint32(reference.ProviderAttempt),
	})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile operation: %w", ErrProviderEffectInvalid, err)
	}
	reservation, err := harness.NewBudgetUsage(harness.BudgetUsageSpec{ModelAttempts: 1})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile budget reservation: %w", ErrProviderEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: reference.ProviderAttemptIdempotencyKey, Kind: harness.EffectKindModel,
		HandlerKey: ProviderEffectHandlerKey, HandlerVersion: providerEffectVersion, Operation: &operation, Reservation: reservation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrProviderEffectInvalid
	}
	return effect, nil
}

func DecodeProviderEffectOutcome(result harnessports.EffectResult) (ProviderEffectOutcome, error) {
	if !result.Valid() || result.Receipt().Contract() != providerEffectResultContract || result.Receipt().Version() != 1 {
		return ProviderEffectOutcome{}, ErrProviderEffectInvalid
	}
	var wire providerEffectResultWire
	if err := json.Unmarshal(result.Receipt().Payload(), &wire); err != nil {
		return ProviderEffectOutcome{}, fmt.Errorf("%w: decode result: %w", ErrProviderEffectInvalid, err)
	}
	if usage := result.Usage(); usage != nil {
		usageMap, err := effectusage.DecodeMap(usage, providerEffectUsageContract)
		if err != nil {
			return ProviderEffectOutcome{}, fmt.Errorf("%w: decode usage: %w", ErrProviderEffectInvalid, err)
		}
		wire.Result.Usage = cloneProviderMap(usageMap)
	}
	wire.Result.ExternalRunID = strings.TrimSpace(result.ProviderOperationID())
	if !validProviderResultStatus(wire.Result.Status) || len(wire.RawEvidenceRef) > 64 {
		return ProviderEffectOutcome{}, ErrProviderEffectInvalid
	}
	failureClass := harness.FailureClass("")
	if failure := result.Failure(); failure != nil {
		failureClass = failure.Class()
	}
	if !providerResultSettlementMatches(wire.Result.Status, result.Outcome(), failureClass) {
		return ProviderEffectOutcome{}, ErrProviderEffectInvalid
	}
	return ProviderEffectOutcome{Result: cloneProviderResult(wire.Result), RawEvidenceRef: wire.RawEvidenceRef, FailureClass: failureClass}, nil
}

// DecodeProviderEffectAuthorization returns the immutable authorization
// snapshot already committed with PreparedEffect. Projection code must reuse
// this snapshot instead of issuing a third authorization request after the
// provider call.
func DecodeProviderEffectAuthorization(prepared harness.PreparedEffect) (modulehost.TaskAuthorization, error) {
	request := prepared.Request()
	if !prepared.Valid() || request.HandlerKey != ProviderEffectHandlerKey || request.HandlerVersion != providerEffectVersion {
		return modulehost.TaskAuthorization{}, ErrProviderEffectInvalid
	}
	return DecodeProviderEffectAuthorizationSnapshots(prepared.Authorization(), prepared.Plan())
}

// DecodeProviderEffectAuthorizationSnapshots validates the two immutable
// prepared values needed by Task read-model projection. It avoids loading the
// unrelated Effect input/result columns while preserving the same Enterprise
// authorization/reference binding as full PreparedEffect recovery.
func DecodeProviderEffectAuthorizationSnapshots(authorization, plan harness.InputSnapshot) (modulehost.TaskAuthorization, error) {
	_, value, err := DecodeProviderEffectPreparedSnapshots(authorization, plan)
	return value, err
}

// DecodeProviderEffectPreparedSnapshots restores the frozen provider
// coordinate and its authorization as one typed value. Persistence read
// models use both values to cross-check physical operation columns instead of
// treating the generic Kernel attempt number as a product attempt.
func DecodeProviderEffectPreparedSnapshots(authorization, plan harness.InputSnapshot) (ProviderEffectReference, modulehost.TaskAuthorization, error) {
	return decodeProviderEffectAuthorizationSnapshots(authorization, plan)
}

func (handler *providerEffectHandler) Describe() harnessports.EffectDescriptor {
	return handler.descriptor
}

func (handler *providerEffectHandler) Prepare(ctx context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	reference, err := decodeProviderEffectReference(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	authorization, err := handler.authorize(ctx, reference)
	if err != nil {
		return harness.PreparedEffect{}, classifyProviderEffectError("authorize Task provider Effect", err, false)
	}
	authorizationSnapshot, err := freezeProviderAuthorization(authorization)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	plan, err := harness.FreezeInputSnapshot(providerEffectPlanContract, 1, reference)
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrProviderEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorizationSnapshot, plan)
}

func (handler *providerEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.invoke(ctx, prepared, false)
}

// Reconcile deliberately repeats Start with the same provider-attempt key.
// TaskRunner implementations use that key as their remote idempotency key, so
// this resolves a lost Start response without creating a second operation.
func (handler *providerEffectHandler) Reconcile(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.invoke(ctx, prepared, true)
}

func (handler *providerEffectHandler) invoke(ctx context.Context, prepared harness.PreparedEffect, reconciling bool) (harnessports.EffectResult, error) {
	reference, expectedAuthorization, err := handler.decodePrepared(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	authorization, err := handler.authorize(ctx, reference)
	if err != nil {
		return harnessports.EffectResult{}, classifyProviderEffectError("reauthorize Task provider Effect", err, false)
	}
	if !equalProviderAuthorization(expectedAuthorization, authorization) {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "task_provider_authorization_changed", ErrProviderEffectInvalid)
	}
	input, err := handler.inputs.LoadTaskProviderEffectInput(ctx, reference, authorization)
	if err != nil {
		return harnessports.EffectResult{}, classifyProviderEffectError("load Task provider input", err, false)
	}
	if !validProviderEffectInput(input) {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "task_provider_input_invalid", ErrProviderEffectInvalid)
	}
	credential, err := handler.host.IssueTaskCredential(ctx, modulehost.TaskCredentialRequest{
		TenantID: reference.TenantID, ProcessID: reference.ProcessID, TaskRunID: reference.TaskRunID,
		Principal: authorization.Principal, AllowedTools: append([]string(nil), authorization.AllowedTools...), TTLSeconds: input.CredentialTTL,
	})
	if err != nil {
		return harnessports.EffectResult{}, classifyProviderEffectError("issue Task provider credential", err, false)
	}
	if strings.TrimSpace(credential) == "" {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInternal, "task_provider_credential_invalid", ErrProviderEffectInvalid)
	}
	request := agentsdk.TaskRequest{
		TaskRunID: reference.TaskRunID, ProcessID: reference.ProcessID, NodeInstanceID: reference.NodeInstanceID, TenantID: reference.TenantID,
		Task: authorization.Task, Identity: authorization.Identity, Input: cloneProviderMap(input.Input), Attachments: cloneProviderAttachments(input.Attachments),
		AllowedObjects: append([]string(nil), authorization.Evidence.AllowedObjects...), AllowedActions: append([]string(nil), authorization.Evidence.AllowedActions...),
		AllowedOutcomes: append([]string(nil), authorization.Evidence.AllowedOutcomes...), AllowedTools: append([]string(nil), authorization.AllowedTools...),
		ReadTools: cloneProviderToolDefinitions(authorization.ReadTools), ExecutionCredential: credential,
		IdempotencyKey: reference.BusinessIdempotencyKey, ProviderAttemptIdempotencyKey: reference.ProviderAttemptIdempotencyKey,
		MemoryPreference: input.MemoryPreference, MemoryContext: cloneProviderMemoryContext(input.MemoryContext),
	}
	budgetPolicy, err := harness.NewToolBudgetPolicy(int64(input.MaxToolCalls), int64(input.MaxCostUnits))
	if err != nil {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "task_provider_budget_invalid", errors.Join(ErrProviderEffectInvalid, err))
	}
	budgetUsage, err := harness.NewToolBudgetUsage(int64(input.UsedToolCalls), int64(input.UsedCostUnits))
	if err != nil {
		return harnessports.EffectResult{}, newProviderClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "task_provider_budget_invalid", errors.Join(ErrProviderEffectInvalid, err))
	}
	providerCtx := execution.WithTaskBudget(ctx, execution.TaskBudget{Policy: budgetPolicy, Used: budgetUsage})
	result, invokeErr := handler.runner.Start(providerCtx, request)
	acceptedBeforePoll := invokeErr == nil && (result.Status == agentsdk.ProviderRunAccepted || result.Status == agentsdk.ProviderRunRunning)
	if invokeErr == nil {
		result, invokeErr = handler.await(providerCtx, result, reference.ProviderAttemptIdempotencyKey)
	}
	// A terminal provider failure is still a definite Effect receipt. The Task
	// projection, not EffectRuntime, owns retry/dead-letter policy for that
	// business result. Preserve ErrorClass/ErrorCode/Retryable in the typed
	// receipt instead of incorrectly turning an explicit rejection into an
	// uncertain external write.
	if !providerResultUncertain(result) && !(acceptedBeforePoll && invokeErr != nil) {
		outcome, failure, classifyErr := classifyProviderResult(result)
		if classifyErr != nil {
			return harnessports.EffectResult{}, classifyErr
		}
		return compileProviderEffectResult(result, reference.ProviderAttemptIdempotencyKey, outcome, failure)
	}
	if invokeErr == nil {
		invokeErr = ErrProviderEffectUncertain
	}
	failure, failureErr := providerFailure(harness.FailureClassUncertain, "task_provider_result_unknown")
	if failureErr != nil {
		return harnessports.EffectResult{}, errors.Join(invokeErr, failureErr)
	}
	compiled, compileErr := compileProviderEffectResult(result, reference.ProviderAttemptIdempotencyKey, harness.EffectOutcomeUncertain, &failure)
	if compileErr != nil {
		return harnessports.EffectResult{}, errors.Join(invokeErr, compileErr)
	}
	operation := "execute Task provider Effect"
	if reconciling {
		operation = "reconcile Task provider Effect"
	}
	return compiled, newProviderClassifiedError(harness.EffectOutcomeUncertain, harness.FailureClassUncertain, failure.Code(), fmt.Errorf("%s: %w", operation, invokeErr))
}

func (handler *providerEffectHandler) await(ctx context.Context, result agentsdk.TaskResult, idempotencyKey string) (agentsdk.TaskResult, error) {
	externalRunID := strings.TrimSpace(result.ExternalRunID)
	for result.Status == agentsdk.ProviderRunAccepted || result.Status == agentsdk.ProviderRunRunning {
		if externalRunID == "" {
			return result, ErrProviderEffectUncertain
		}
		timer := time.NewTimer(handler.pollInterval)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return result, ctx.Err()
		case <-timer.C:
		}
		polled, err := handler.runner.Poll(ctx, externalRunID, idempotencyKey)
		if returned := strings.TrimSpace(polled.ExternalRunID); returned != "" && returned != externalRunID {
			return polled, fmt.Errorf("%w: provider changed external operation identity", ErrProviderEffectInvalid)
		}
		polled.ExternalRunID = externalRunID
		if err != nil {
			return polled, err
		}
		result = polled
	}
	return result, nil
}

func (handler *providerEffectHandler) authorize(ctx context.Context, reference ProviderEffectReference) (modulehost.TaskAuthorization, error) {
	if err := ctx.Err(); err != nil {
		return modulehost.TaskAuthorization{}, err
	}
	authorization, err := handler.host.AuthorizeTask(ctx, modulehost.TaskAuthorizationRequest{
		TaskRunID: reference.TaskRunID, TenantID: reference.TenantID, ProcessID: reference.ProcessID, NodeInstanceID: reference.NodeInstanceID,
		TaskKey: reference.TaskKey, TaskVersion: reference.TaskVersion, Identity: reference.Identity,
		PreviousEvidence: append([]agentmodel.AgentAuthorizationEvidence(nil), reference.PreviousEvidence...),
	})
	if err != nil {
		return modulehost.TaskAuthorization{}, err
	}
	if !authorization.Principal.Known || strings.TrimSpace(authorization.Principal.UserID) == "" || authorization.Principal.TenantID != reference.TenantID ||
		authorization.Task.Key != reference.TaskKey || authorization.Task.Version != reference.TaskVersion || strings.TrimSpace(authorization.Identity.Execution.UserID) == "" {
		return modulehost.TaskAuthorization{}, fmt.Errorf("%w: authorization scope denied", ErrProviderEffectInvalid)
	}
	return cloneProviderAuthorization(authorization), nil
}

func (handler *providerEffectHandler) decodePrepared(prepared harness.PreparedEffect) (ProviderEffectReference, modulehost.TaskAuthorization, error) {
	if !handler.descriptor.Accepts(prepared) {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, ErrProviderEffectInvalid
	}
	requested, err := decodeProviderEffectReference(prepared.Request())
	if err != nil {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, err
	}
	planned, authorization, err := decodeProviderEffectAuthorizationSnapshots(prepared.Authorization(), prepared.Plan())
	if err != nil {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, err
	}
	if !bytes.Equal(prepared.Request().Input.Payload(), prepared.Plan().Payload()) || !providerEffectOperationMatches(*prepared.Request().Operation, planned) ||
		requested.ProviderAttemptIdempotencyKey != planned.ProviderAttemptIdempotencyKey {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, ErrProviderEffectInvalid
	}
	return planned, authorization, nil
}

func decodeProviderEffectAuthorizationSnapshots(authorizationSnapshot, planSnapshot harness.InputSnapshot) (ProviderEffectReference, modulehost.TaskAuthorization, error) {
	if authorizationSnapshot.Contract() != providerEffectAuthorization || authorizationSnapshot.Version() != 1 ||
		planSnapshot.Contract() != providerEffectPlanContract || planSnapshot.Version() != 1 {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, ErrProviderEffectInvalid
	}
	var reference ProviderEffectReference
	if err := json.Unmarshal(planSnapshot.Payload(), &reference); err != nil {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, fmt.Errorf("%w: decode plan: %w", ErrProviderEffectInvalid, err)
	}
	var authorization providerEffectAuthorizationWire
	if err := json.Unmarshal(authorizationSnapshot.Payload(), &authorization); err != nil {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, fmt.Errorf("%w: decode authorization: %w", ErrProviderEffectInvalid, err)
	}
	reference = cloneProviderEffectReference(reference)
	if !validProviderEffectReference(reference) || !validProviderAuthorization(authorization.Authorization, reference) {
		return ProviderEffectReference{}, modulehost.TaskAuthorization{}, ErrProviderEffectInvalid
	}
	return reference, cloneProviderAuthorization(authorization.Authorization), nil
}

func decodeProviderEffectReference(effect harness.EffectRequest) (ProviderEffectReference, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindModel || effect.HandlerKey != ProviderEffectHandlerKey || effect.HandlerVersion != providerEffectVersion ||
		effect.Operation == nil || effect.Input.Contract() != providerEffectInputContract || effect.Input.Version() != 1 {
		return ProviderEffectReference{}, ErrProviderEffectInvalid
	}
	var reference ProviderEffectReference
	if err := json.Unmarshal(effect.Input.Payload(), &reference); err != nil {
		return ProviderEffectReference{}, fmt.Errorf("%w: decode input: %w", ErrProviderEffectInvalid, err)
	}
	reference = cloneProviderEffectReference(reference)
	if !validProviderEffectReference(reference) || effect.IdempotencyKey != reference.ProviderAttemptIdempotencyKey || !providerEffectOperationMatches(*effect.Operation, reference) {
		return ProviderEffectReference{}, ErrProviderEffectInvalid
	}
	return reference, nil
}

func freezeProviderAuthorization(authorization modulehost.TaskAuthorization) (harness.InputSnapshot, error) {
	snapshot, err := harness.FreezeInputSnapshot(providerEffectAuthorization, 1, providerEffectAuthorizationWire{Authorization: cloneProviderAuthorization(authorization)})
	if err != nil {
		return harness.InputSnapshot{}, fmt.Errorf("%w: freeze authorization: %w", ErrProviderEffectInvalid, err)
	}
	return snapshot, nil
}

func equalProviderAuthorization(left, right modulehost.TaskAuthorization) bool {
	leftRaw, leftErr := json.Marshal(cloneProviderAuthorization(left))
	rightRaw, rightErr := json.Marshal(cloneProviderAuthorization(right))
	return leftErr == nil && rightErr == nil && harness.NewDigest(leftRaw) == harness.NewDigest(rightRaw)
}

func compileProviderEffectResult(result agentsdk.TaskResult, idempotencyKey string, outcome harness.EffectOutcome, failure *harness.EffectFailure) (harnessports.EffectResult, error) {
	result = cloneProviderResult(result)
	if !validProviderResultStatus(result.Status) {
		return harnessports.EffectResult{}, ErrProviderEffectInvalid
	}
	rawEvidenceRef := ""
	if len(result.RawEvidence) != 0 {
		digest := sha256.Sum256(result.RawEvidence)
		rawEvidenceRef = hex.EncodeToString(digest[:])
	}
	result.RawEvidence = nil
	usageValue := cloneProviderMap(result.Usage)
	result.Usage = nil
	receipt, err := harness.FreezeInputSnapshot(providerEffectResultContract, 1, providerEffectResultWire{Result: result, RawEvidenceRef: rawEvidenceRef})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze result: %w", ErrProviderEffectInvalid, err)
	}
	usage, usageErr := effectusage.FromMapWithBase(providerEffectUsageContract, usageValue, harness.EffectUsageSpec{ModelAttempts: 1})
	if usageErr != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze usage: %w", ErrProviderEffectInvalid, usageErr)
	}
	return harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
		Outcome: outcome, Receipt: receipt, ProviderOperation: strings.TrimSpace(result.ExternalRunID),
		IdempotencyReceipt: strings.TrimSpace(idempotencyKey), Usage: usage, Failure: failure,
	})
}

func providerResultUncertain(result agentsdk.TaskResult) bool {
	switch result.Status {
	case agentsdk.ProviderRunCompleted, agentsdk.ProviderRunFailed, agentsdk.ProviderRunCancelled, agentsdk.ProviderRunWaitingApproval:
		return false
	default:
		return true
	}
}

func classifyProviderResult(result agentsdk.TaskResult) (harness.EffectOutcome, *harness.EffectFailure, error) {
	switch result.Status {
	case agentsdk.ProviderRunCompleted, agentsdk.ProviderRunWaitingApproval:
		return harness.EffectOutcomeSucceeded, nil, nil
	case agentsdk.ProviderRunCancelled:
		failure, err := providerFailure(harness.FailureClassCanceled, stableProviderFailureCode(result.ErrorCode, "task_provider_cancelled"))
		return harness.EffectOutcomeCancelled, &failure, err
	case agentsdk.ProviderRunFailed:
		class := harness.FailureClassTerminal
		if result.Retryable {
			class = harness.FailureClassRetryable
		} else {
			switch strings.TrimSpace(result.ErrorClass) {
			case string(agentsdk.ErrorClassBadRequest), string(agentsdk.ErrorClassConflict), "provider_contract", "request_contract", "validation":
				class = harness.FailureClassInvalidContract
			case string(agentsdk.ErrorClassForbidden), "authorization":
				class = harness.FailureClassAuthorization
			case string(agentsdk.ErrorClassUnavailable), string(agentsdk.ErrorClassRateLimited):
				class = harness.FailureClassRetryable
			case string(agentsdk.ErrorClassInternal), "configuration":
				class = harness.FailureClassInternal
			}
		}
		failure, err := providerFailure(class, stableProviderFailureCode(result.ErrorCode, "task_provider_failed"))
		return harness.EffectOutcomeFailed, &failure, err
	default:
		return "", nil, ErrProviderEffectInvalid
	}
}

func stableProviderFailureCode(code, fallback string) string {
	code = strings.TrimSpace(code)
	if code != "" {
		if _, err := harness.NewEffectFailure(harness.FailureClassTerminal, code); err == nil {
			return code
		}
	}
	return fallback
}

func providerResultSettlementMatches(status agentsdk.ProviderRunStatus, outcome harness.EffectOutcome, class harness.FailureClass) bool {
	if outcome == harness.EffectOutcomeUncertain {
		return class == harness.FailureClassUncertain
	}
	switch status {
	case agentsdk.ProviderRunCompleted, agentsdk.ProviderRunWaitingApproval:
		return outcome == harness.EffectOutcomeSucceeded && class == ""
	case agentsdk.ProviderRunFailed:
		return outcome == harness.EffectOutcomeFailed && class.Valid() && class != harness.FailureClassCanceled && class != harness.FailureClassDeadline && class != harness.FailureClassUncertain
	case agentsdk.ProviderRunCancelled:
		return outcome == harness.EffectOutcomeCancelled && class == harness.FailureClassCanceled
	case agentsdk.ProviderRunAccepted, agentsdk.ProviderRunRunning, agentsdk.ProviderRunUnknown:
		return false
	default:
		return false
	}
}

func classifyProviderEffectError(operation string, cause error, afterCommit bool) error {
	if cause == nil {
		return nil
	}
	if afterCommit {
		return newProviderClassifiedError(harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "task_provider_result_unknown", fmt.Errorf("%s: %w", operation, cause))
	}
	outcome, class, code := harness.EffectOutcomeFailed, harness.FailureClassInternal, "task_provider_internal"
	switch {
	case errors.Is(cause, context.Canceled):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassCanceled, "task_provider_cancelled"
	case errors.Is(cause, context.DeadlineExceeded):
		outcome, class, code = harness.EffectOutcomeCancelled, harness.FailureClassDeadline, "task_provider_deadline"
	default:
		var coded *agentsdk.Error
		if errors.As(cause, &coded) {
			switch coded.Class {
			case agentsdk.ErrorClassBadRequest, agentsdk.ErrorClassConflict:
				class, code = harness.FailureClassInvalidContract, "task_provider_request_invalid"
			case agentsdk.ErrorClassForbidden:
				class, code = harness.FailureClassAuthorization, "task_provider_access_denied"
			case agentsdk.ErrorClassUnavailable, agentsdk.ErrorClassRateLimited:
				class, code = harness.FailureClassRetryable, "task_provider_unavailable"
			}
			if coded.Retryable {
				class, code = harness.FailureClassRetryable, "task_provider_unavailable"
			}
		}
	}
	return newProviderClassifiedError(outcome, class, code, fmt.Errorf("%s: %w", operation, cause))
}

func newProviderClassifiedError(outcome harness.EffectOutcome, class harness.FailureClass, code string, cause error) error {
	failure, failureErr := providerFailure(class, code)
	if failureErr != nil {
		return errors.Join(ErrProviderEffectInvalid, cause, failureErr)
	}
	classified, err := harnessports.NewClassifiedEffectError(outcome, failure, cause)
	if err != nil {
		return errors.Join(ErrProviderEffectInvalid, cause, err)
	}
	return classified
}

func providerFailure(class harness.FailureClass, code string) (harness.EffectFailure, error) {
	failure, err := harness.NewEffectFailure(class, strings.TrimSpace(code))
	if err != nil {
		return harness.EffectFailure{}, fmt.Errorf("build Task provider Effect failure: %w", err)
	}
	return failure, nil
}

func validProviderEffectReference(reference ProviderEffectReference) bool {
	return stableProviderText(reference.TaskRunID, 255) && stableProviderText(reference.TenantID, 255) &&
		stableProviderOptionalText(reference.ProcessID, 255) && stableProviderOptionalText(reference.NodeInstanceID, 255) &&
		stableProviderText(reference.TaskKey, 96) && stableProviderText(reference.TaskVersion, 128) &&
		reference.RunAttempt > 0 && reference.RunAttempt <= 1_000_000 && reference.ProviderAttempt > 0 && reference.ProviderAttempt <= 1_000_000 &&
		stableProviderText(reference.BusinessIdempotencyKey, 255) && stableProviderText(reference.ProviderAttemptIdempotencyKey, 255) &&
		strings.TrimSpace(reference.Identity.Execution.UserID) != ""
}

func providerEffectOperationMatches(operation harness.EffectOperation, reference ProviderEffectReference) bool {
	return operation.Valid() && operation.Scope() == providerEffectOperationScope && operation.Kind() == providerEffectOperationKind &&
		operation.RunAttempt() == uint32(reference.RunAttempt) && operation.Step() == 0 && operation.Attempt() == uint32(reference.ProviderAttempt)
}

func validProviderEffectInput(input ProviderEffectInput) bool {
	return input.Input != nil && input.TimeoutSeconds >= 0 && input.MaxToolCalls > 0 && input.MaxCostUnits >= 0 &&
		input.UsedToolCalls >= 0 && input.UsedToolCalls <= input.MaxToolCalls && input.UsedCostUnits >= 0 && input.UsedCostUnits <= input.MaxCostUnits &&
		input.CredentialTTL > 0 && input.CredentialTTL <= 900
}

func validProviderAuthorization(authorization modulehost.TaskAuthorization, reference ProviderEffectReference) bool {
	return authorization.Principal.Known && authorization.Principal.TenantID == reference.TenantID && strings.TrimSpace(authorization.Principal.UserID) != "" &&
		authorization.Task.Key == reference.TaskKey && authorization.Task.Version == reference.TaskVersion && strings.TrimSpace(authorization.Identity.Execution.UserID) != ""
}

func validProviderResultStatus(status agentsdk.ProviderRunStatus) bool {
	switch status {
	case agentsdk.ProviderRunAccepted, agentsdk.ProviderRunRunning, agentsdk.ProviderRunWaitingApproval, agentsdk.ProviderRunCompleted, agentsdk.ProviderRunFailed, agentsdk.ProviderRunCancelled, agentsdk.ProviderRunUnknown:
		return true
	default:
		return false
	}
}

func stableProviderText(value string, maximum int) bool {
	return strings.TrimSpace(value) == value && value != "" && len(value) <= maximum
}

func stableProviderOptionalText(value string, maximum int) bool {
	return value == "" || stableProviderText(value, maximum)
}

func cloneProviderEffectReference(value ProviderEffectReference) ProviderEffectReference {
	value.PreviousEvidence = append([]agentmodel.AgentAuthorizationEvidence(nil), value.PreviousEvidence...)
	return value
}

func cloneProviderAuthorization(value modulehost.TaskAuthorization) modulehost.TaskAuthorization {
	value.AllowedTools = append([]string(nil), value.AllowedTools...)
	value.ReadTools = cloneProviderToolDefinitions(value.ReadTools)
	value.Evidence.AllowedObjects = append([]string(nil), value.Evidence.AllowedObjects...)
	value.Evidence.AllowedActions = append([]string(nil), value.Evidence.AllowedActions...)
	value.Evidence.AllowedOutcomes = append([]string(nil), value.Evidence.AllowedOutcomes...)
	value.Evidence.AllowedTools = append([]string(nil), value.Evidence.AllowedTools...)
	return value
}

func cloneProviderResult(value agentsdk.TaskResult) agentsdk.TaskResult {
	value.Output = cloneProviderMap(value.Output)
	value.Usage = cloneProviderMap(value.Usage)
	value.RawEvidence = append([]byte(nil), value.RawEvidence...)
	value.MemoryCandidates = append([]agentsdk.AgentMemoryCandidate(nil), value.MemoryCandidates...)
	return value
}

func cloneProviderMap(value map[string]any) map[string]any {
	if value == nil {
		return nil
	}
	out := make(map[string]any, len(value))
	for key, item := range value {
		out[key] = item
	}
	return out
}

func cloneProviderAttachments(values []agentsdk.TaskAttachment) []agentsdk.TaskAttachment {
	out := make([]agentsdk.TaskAttachment, len(values))
	for index, value := range values {
		value.Data = append([]byte(nil), value.Data...)
		out[index] = value
	}
	return out
}

func cloneProviderToolDefinitions(values []agentsdk.ConversationToolDefinition) []agentsdk.ConversationToolDefinition {
	return append([]agentsdk.ConversationToolDefinition(nil), values...)
}

func cloneProviderMemoryContext(value *agentsdk.MemoryContextSnapshot) *agentsdk.MemoryContextSnapshot {
	if value == nil {
		return nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	var out agentsdk.MemoryContextSnapshot
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return &out
}
