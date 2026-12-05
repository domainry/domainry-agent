package conversation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-agent/internal/observability"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

const (
	toolEffectInputContract         = "enterprise.conversation.tool-effect-input"
	toolEffectAuthorizationContract = "enterprise.conversation.tool-effect-authorization"
	toolEffectPlanContract          = "enterprise.conversation.tool-effect-plan"
	toolResultContract              = "enterprise.conversation.tool-result"
	toolEffectInputSchemaContract   = "enterprise.conversation.tool-input-schema"
	toolEffectOutputSchemaContract  = "enterprise.conversation.tool-output-schema"
)

var (
	ErrToolEffectInvalid              = errors.New("conversation Tool Effect invalid")
	ErrToolEffectAuthorizationDenied  = errors.New("conversation Tool Effect authorization denied")
	ErrToolEffectConfirmationRequired = errors.New("conversation Tool Effect confirmation required")
	ErrToolEffectBatchInvalid         = errors.New("conversation Tool Effect batch result invalid")
)

// ToolBatchAuthorizer is an optional real collection port. Its method uses
// only public SDK types so an Enterprise host can satisfy it structurally
// without importing Agent internals. Item errors retain input order; the final
// error means the whole authorization batch is unavailable.
type ToolBatchAuthorizer interface {
	AuthorizeConversationTools(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolAuthorization, []error, error)
}

// ToolBatchInvoker is the matching external collection port. Implementations
// must make one backend batch call; looping over InvokeConversationTool does
// not satisfy this contract.
type ToolBatchInvoker interface {
	InvokeConversationTools(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error)
}

// ToolBatchReconciler is separate from invocation: an executing write may have
// committed remotely before its response was lost, so recovery must query the
// idempotency receipt instead of sending the mutation again.
type ToolBatchReconciler interface {
	ReconcileConversationTools(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error)
}

type toolEffectRequestWire struct {
	Request           agentsdk.ConversationToolRequest        `json:"request"`
	SourceAttachments []agentsdk.ConversationSourceAttachment `json:"source_attachments,omitempty"`
}

type toolEffectAuthorizationWire struct {
	Authorization agentsdk.ConversationToolAuthorization `json:"authorization"`
}

type toolResultWire struct {
	Result agentsdk.ConversationToolResult `json:"result"`
}

type toolEffectHandler struct {
	descriptor       harnessports.EffectDescriptor
	definition       agentsdk.ConversationToolDefinition
	definitionDigest harness.Digest
	inputContract    *execution.JSONContract
	outputContract   *execution.JSONContract
	authorizer       agentsdk.ConversationToolAuthorizer
	host             agentsdk.ConversationToolHost
}

type toolEffectBatchPreparer struct{ *toolEffectHandler }

type toolEffectBatchHandler struct{ *toolEffectHandler }

type toolEffectFullBatchHandler struct{ *toolEffectBatchHandler }

func ToolEffectHandlerKey(toolKey string) string {
	return "conversation_tool." + strings.TrimSpace(toolKey)
}

func NewToolEffectHandler(definition agentsdk.ConversationToolDefinition, authorizer agentsdk.ConversationToolAuthorizer, host agentsdk.ConversationToolHost) (harnessports.EffectHandler, error) {
	results := compileToolEffectHandlerBatch([]toolEffectHandlerRegistration{{definition: definition, authorizer: authorizer, host: host}})
	if len(results) != 1 || results[0].Err != nil {
		if len(results) == 1 {
			return nil, results[0].Err
		}
		return nil, ErrToolEffectInvalid
	}
	return results[0].Handler, nil
}

// ToolEffectHandlerCompilation preserves every batch item's original index and
// key. Assembly can report all invalid descriptors without publishing a
// partial Handler registry or calling the singular constructor in a loop.
type ToolEffectHandlerCompilation struct {
	Index   int
	ToolKey string
	Handler harnessports.EffectHandler
	Err     error
}

type toolEffectHandlerRegistration struct {
	definition   agentsdk.ConversationToolDefinition
	authorizer   agentsdk.ConversationToolAuthorizer
	host         agentsdk.ConversationToolHost
	resourcePool harness.EffectResourcePool
	filesystem   harness.EffectFilesystemPolicy
	network      harness.EffectNetworkPolicy
}

func CompileToolEffectHandlers(definitions []agentsdk.ConversationToolDefinition, authorizer agentsdk.ConversationToolAuthorizer, host agentsdk.ConversationToolHost) []ToolEffectHandlerCompilation {
	registrations := make([]toolEffectHandlerRegistration, len(definitions))
	for index, definition := range definitions {
		registrations[index] = toolEffectHandlerRegistration{definition: definition, authorizer: authorizer, host: host}
	}
	return compileToolEffectHandlerBatch(registrations)
}

func NewToolEffectHandlers(definitions []agentsdk.ConversationToolDefinition, authorizer agentsdk.ConversationToolAuthorizer, host agentsdk.ConversationToolHost) ([]harnessports.EffectHandler, error) {
	results := CompileToolEffectHandlers(definitions, authorizer, host)
	handlers := make([]harnessports.EffectHandler, 0, len(results))
	diagnostics := make([]error, 0)
	for _, result := range results {
		if result.Err != nil {
			diagnostics = append(diagnostics, result.Err)
			continue
		}
		handlers = append(handlers, result.Handler)
	}
	if len(diagnostics) != 0 {
		return nil, errors.Join(append([]error{ErrToolEffectInvalid}, diagnostics...)...)
	}
	return handlers, nil
}

func compileToolEffectHandlerBatch(registrations []toolEffectHandlerRegistration) []ToolEffectHandlerCompilation {
	results := make([]ToolEffectHandlerCompilation, len(registrations))
	for index, registration := range registrations {
		definition, authorizer, host := registration.definition, registration.authorizer, registration.host
		result := ToolEffectHandlerCompilation{Index: index, ToolKey: definition.Key}
		fail := func(err error) {
			result.Err = fmt.Errorf("tool_handlers[%d].%s: %w", index, definition.Key, errors.Join(ErrToolEffectInvalid, err))
			results[index] = result
		}
		if authorizer == nil || host == nil {
			fail(errors.New("authorizer and host are required"))
			continue
		}
		registered := cloneToolDefinition(definition)
		normalized, err := normalizeToolDefinition(definition)
		if err != nil || !validToolEffectDefinition(normalized) {
			fail(err)
			continue
		}
		definition = normalized
		inputContract, err := execution.CompileJSONContract(definition.InputSchema)
		if err != nil {
			fail(fmt.Errorf("input contract: %w", err))
			continue
		}
		outputContract, err := execution.CompileHandlerOutputJSONContract(definition.OutputSchema, definition.MaxOutputBytes)
		if err != nil {
			fail(fmt.Errorf("output contract: %w", err))
			continue
		}
		_, batchPrepare := authorizer.(ToolBatchAuthorizer)
		_, batchInvoke := host.(ToolBatchInvoker)
		_, batchReconcile := host.(ToolBatchReconciler)
		// Progress callbacks carry call identity and therefore deliberately stay
		// on the singular execution port even though registration is batched.
		if len(definition.ExecutionPlan) > 0 {
			batchPrepare, batchInvoke, batchReconcile = false, false, false
		}
		mutability := harnessports.EffectMutabilityRead
		cancellation, timeout := harnessports.EffectCancellationCooperative, harnessports.EffectTimeoutCooperative
		if definition.Effect == "write" {
			mutability = harnessports.EffectMutabilityWrite
			cancellation, timeout = harnessports.EffectCancellationUncertain, harnessports.EffectTimeoutUncertain
		}
		descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
			Kind: harness.EffectKindTool, HandlerKey: ToolEffectHandlerKey(definition.Key), Version: definition.Version,
			ResourcePool: registration.resourcePool, ResourceClass: definition.ActionKey, ExecutionTimeoutMillis: int64(definition.TimeoutMillis),
			MaxResultBytes: min(16<<20, definition.MaxOutputBytes+(64<<10)), FilesystemPolicy: registration.filesystem, NetworkPolicy: registration.network,
			Mutability: mutability, Idempotency: harnessports.EffectIdempotency(definition.Idempotency), CommitPoint: "request_sent",
			Cancellation: cancellation, Timeout: timeout, SupportsReconcile: true,
			SupportsBatchPrepare: batchPrepare, SupportsBatchExecute: batchPrepare && batchInvoke,
			SupportsBatchReconcile: batchPrepare && batchInvoke && batchReconcile,
		})
		if err != nil {
			fail(fmt.Errorf("descriptor: %w", err))
			continue
		}
		definitionDigest := toolDefinitionDigest(definition)
		if !definitionDigest.Valid() {
			fail(errors.New("definition digest is invalid"))
			continue
		}
		base := &toolEffectHandler{descriptor: descriptor, definition: registered, definitionDigest: definitionDigest, inputContract: inputContract, outputContract: outputContract, authorizer: authorizer, host: host}
		switch {
		case batchPrepare && batchInvoke && batchReconcile:
			result.Handler = &toolEffectFullBatchHandler{toolEffectBatchHandler: &toolEffectBatchHandler{toolEffectHandler: base}}
		case batchPrepare && batchInvoke:
			result.Handler = &toolEffectBatchHandler{toolEffectHandler: base}
		case batchPrepare:
			result.Handler = &toolEffectBatchPreparer{toolEffectHandler: base}
		default:
			result.Handler = base
		}
		results[index] = result
	}
	return results
}

func NewToolEffectRequest(effectID harness.EffectID, idempotencyKey string, request agentsdk.ConversationToolRequest) (harness.EffectRequest, error) {
	normalized, err := normalizeToolDefinition(request.Definition)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: normalize Tool definition: %w", ErrToolEffectInvalid, err)
	}
	if !validToolEffectDefinition(normalized) || !validToolEffectRequest(request) {
		return harness.EffectRequest{}, ErrToolEffectInvalid
	}
	wire := toolEffectRequestWire{Request: cloneToolRequest(request), SourceAttachments: cloneSourceAttachments(request.SourceAttachments)}
	wire.Request.SourceAttachments = nil
	input, err := harness.FreezeInputSnapshot(toolEffectInputContract, 1, wire)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrToolEffectInvalid, err)
	}
	reservation, err := harness.NewBudgetUsage(harness.BudgetUsageSpec{ToolCalls: 1})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile budget reservation: %w", ErrToolEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindTool,
		HandlerKey: ToolEffectHandlerKey(request.Definition.Key), HandlerVersion: request.Definition.Version, Reservation: reservation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrToolEffectInvalid
	}
	return effect, nil
}

func DecodeToolEffectRequest(effect harness.EffectRequest) (agentsdk.ConversationToolRequest, error) {
	if !effect.Valid() || effect.Kind != harness.EffectKindTool || effect.Input.Contract() != toolEffectInputContract || effect.Input.Version() != 1 {
		return agentsdk.ConversationToolRequest{}, ErrToolEffectInvalid
	}
	var wire toolEffectRequestWire
	if err := json.Unmarshal(effect.Input.Payload(), &wire); err != nil {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decode input: %w", ErrToolEffectInvalid, err)
	}
	wire.Request.SourceAttachments = cloneSourceAttachments(wire.SourceAttachments)
	wire.Request.IdempotencyKey = effect.IdempotencyKey
	if !validToolEffectRequest(wire.Request) || effect.HandlerKey != ToolEffectHandlerKey(wire.Request.Definition.Key) || effect.HandlerVersion != wire.Request.Definition.Version {
		return agentsdk.ConversationToolRequest{}, ErrToolEffectInvalid
	}
	return cloneToolRequest(wire.Request), nil
}

func (handler *toolEffectHandler) Describe() harnessports.EffectDescriptor { return handler.descriptor }

func (handler *toolEffectHandler) Prepare(ctx context.Context, effect harness.EffectRequest) (harness.PreparedEffect, error) {
	request, err := handler.decodeEffectRequest(effect)
	if err != nil {
		return harness.PreparedEffect{}, err
	}
	authorization, err := handler.authorizer.AuthorizeConversationTool(ctx, request)
	if err != nil {
		return harness.PreparedEffect{}, classifyToolEffectError("authorize Tool Effect", err)
	}
	return handler.prepareAuthorized(effect, request, authorization)
}

func (handler *toolEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	request, err := handler.decodePreparedPlan(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	if err = handler.reauthorize(ctx, request); err != nil {
		return harnessports.EffectResult{}, err
	}
	invokeCtx, finishTrace := startToolEffectTrace(ctx, "agent.conversation.tool", request)
	result, invokeErr := handler.invokeOnce(invokeCtx, request)
	if invokeErr != nil {
		classified := handler.classifyInvocationError("invoke Tool Effect", invokeErr)
		finishTrace(harnessports.EffectResult{}, classified)
		return harnessports.EffectResult{}, classified
	}
	compiled, compileErr := handler.compileResult(result)
	finishTrace(compiled, compileErr)
	return compiled, compileErr
}

// invokeOnce deliberately performs one external call. Retry classification is
// returned to the Effect Runtime; an Adapter may not sleep and repeat work
// before the failed receipt and Kernel retry/Ready Queue times are durable.
func (handler *toolEffectHandler) invokeOnce(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(handler.definition.TimeoutMillis)*time.Millisecond)
	result, err := handler.host.InvokeConversationTool(callCtx, request)
	timedOut := errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if timedOut && err != nil {
		err = errors.Join(context.DeadlineExceeded, err)
	}
	return result, err
}

func (handler *toolEffectHandler) Reconcile(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	request, err := handler.decodePreparedPlan(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	if err = handler.reauthorize(ctx, request); err != nil {
		return harnessports.EffectResult{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(handler.definition.TimeoutMillis)*time.Millisecond)
	result, reconcileErr := handler.host.ReconcileConversationTool(callCtx, request)
	timedOut := errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if reconcileErr != nil {
		if timedOut {
			reconcileErr = errors.Join(context.DeadlineExceeded, reconcileErr)
		}
		return harnessports.EffectResult{}, classifyToolEffectError("reconcile Tool Effect", reconcileErr)
	}
	return handler.compileResult(result)
}

func (handler *toolEffectBatchPreparer) PrepareBatch(ctx context.Context, effects []harness.EffectRequest) ([]harnessports.EffectPreparationOutcome, error) {
	return handler.toolEffectHandler.prepareBatch(ctx, effects)
}

func (handler *toolEffectBatchHandler) PrepareBatch(ctx context.Context, effects []harness.EffectRequest) ([]harnessports.EffectPreparationOutcome, error) {
	return handler.toolEffectHandler.prepareBatch(ctx, effects)
}

func (handler *toolEffectBatchHandler) ExecuteBatch(ctx context.Context, prepared []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	return handler.executePreparedBatch(ctx, prepared, "invoke", handler.host.(ToolBatchInvoker).InvokeConversationTools)
}

func (handler *toolEffectFullBatchHandler) ReconcileBatch(ctx context.Context, prepared []harness.PreparedEffect) ([]harnessports.EffectExecutionOutcome, error) {
	return handler.executePreparedBatch(ctx, prepared, "reconcile", handler.host.(ToolBatchReconciler).ReconcileConversationTools)
}

func (handler *toolEffectHandler) executePreparedBatch(ctx context.Context, prepared []harness.PreparedEffect, operation string, invoke func(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error)) ([]harnessports.EffectExecutionOutcome, error) {
	if len(prepared) == 0 {
		return nil, ErrToolEffectInvalid
	}
	outcomes := make([]harnessports.EffectExecutionOutcome, len(prepared))
	requests := make([]agentsdk.ConversationToolRequest, 0, len(prepared))
	indexes := make([]int, 0, len(prepared))
	for index, effect := range prepared {
		request := effect.Request()
		outcomes[index] = harnessports.EffectExecutionOutcome{Index: index, EffectID: request.ID}
		plan, err := handler.decodePreparedPlan(effect)
		if err != nil {
			outcomes[index].Err = err
			continue
		}
		requests = append(requests, plan)
		indexes = append(indexes, index)
	}
	if len(requests) == 0 {
		return outcomes, nil
	}
	authorizations, authorizationErrors, err := handler.authorizer.(ToolBatchAuthorizer).AuthorizeConversationTools(ctx, cloneToolRequests(requests))
	if err != nil {
		return nil, fmt.Errorf("authorize Tool Effect batch: %w", err)
	}
	if !validBatchCardinality(len(requests), len(authorizations), authorizationErrors) {
		return nil, ErrToolEffectBatchInvalid
	}
	invocations := make([]agentsdk.ConversationToolRequest, 0, len(requests))
	invocationIndexes := make([]int, 0, len(requests))
	for localIndex, request := range requests {
		globalIndex := indexes[localIndex]
		if itemErr := batchItemError(authorizationErrors, localIndex); itemErr != nil {
			outcomes[globalIndex].Err = classifyToolEffectError("reauthorize Tool Effect", itemErr)
			continue
		}
		if itemErr := validateToolAuthorization(authorizations[localIndex]); itemErr != nil {
			outcomes[globalIndex].Err = itemErr
			continue
		}
		invocations = append(invocations, request)
		invocationIndexes = append(invocationIndexes, globalIndex)
	}
	if len(invocations) == 0 {
		return outcomes, nil
	}
	finishTraces := make([]func(harnessports.EffectResult, error), len(invocations))
	for index, request := range invocations {
		_, finishTraces[index] = startToolEffectTrace(ctx, "agent.conversation.tool", request)
	}
	finishAllWithError := func(cause error) {
		for _, finishTrace := range finishTraces {
			finishTrace(harnessports.EffectResult{}, cause)
		}
	}
	results, executionErrors, err := handler.invokeBatchOnce(ctx, invocations, invoke)
	if err != nil {
		classified := classifyToolEffectError(operation+" Tool Effect batch", err)
		if operation == "invoke" {
			classified = handler.classifyInvocationError(operation+" Tool Effect batch", err)
		}
		finishAllWithError(classified)
		return nil, fmt.Errorf("%s Tool Effect batch: %w", operation, err)
	}
	if !validBatchCardinality(len(invocations), len(results), executionErrors) {
		finishAllWithError(ErrToolEffectBatchInvalid)
		return nil, ErrToolEffectBatchInvalid
	}
	for localIndex, result := range results {
		globalIndex := invocationIndexes[localIndex]
		if itemErr := batchItemError(executionErrors, localIndex); itemErr != nil {
			if operation == "invoke" {
				outcomes[globalIndex].Err = handler.classifyInvocationError(operation+" Tool Effect", itemErr)
			} else {
				outcomes[globalIndex].Err = classifyToolEffectError(operation+" Tool Effect", itemErr)
			}
			finishTraces[localIndex](harnessports.EffectResult{}, outcomes[globalIndex].Err)
			continue
		}
		compiled, compileErr := handler.compileResult(result)
		if compileErr != nil {
			outcomes[globalIndex].Err = compileErr
			finishTraces[localIndex](harnessports.EffectResult{}, compileErr)
			continue
		}
		outcomes[globalIndex].Result = compiled
		finishTraces[localIndex](compiled, nil)
	}
	return outcomes, nil
}

func startToolEffectTrace(ctx context.Context, operation string, request agentsdk.ConversationToolRequest) (context.Context, func(harnessports.EffectResult, error)) {
	traceCtx, span := observability.StartTool(
		ctx,
		operation,
		request.RunID,
		observability.ContentReference("tool", request.RunID, request.Step, request.Call.ID),
		request.Definition.Key,
		request.Step,
		0,
	)
	return traceCtx, func(result harnessports.EffectResult, err error) {
		outcome, code := toolEffectTraceResult(result, err)
		observability.Finish(span, outcome, code, err)
	}
}

func toolEffectTraceResult(result harnessports.EffectResult, err error) (string, string) {
	if err != nil {
		var classified harnessports.EffectExecutionError
		if errors.As(err, &classified) {
			return toolEffectTraceOutcome(classified.EffectOutcome()), classified.EffectFailure().Code()
		}
		return "failed", "tool_execution_failed"
	}
	failure := result.Failure()
	if failure != nil {
		return toolEffectTraceOutcome(result.Outcome()), failure.Code()
	}
	return toolEffectTraceOutcome(result.Outcome()), ""
}

func toolEffectTraceOutcome(outcome harness.EffectOutcome) string {
	switch outcome {
	case harness.EffectOutcomeSucceeded:
		return "completed"
	case harness.EffectOutcomeUncertain:
		return "uncertain"
	case harness.EffectOutcomeCancelled:
		return "cancelled"
	case harness.EffectOutcomeFailed:
		return "failed"
	default:
		return "failed"
	}
}

// invokeBatchOnce preserves the real collection boundary and performs exactly
// one backend batch call. Item failures remain associated with their indexes;
// retryable outcomes are not reissued inside the Handler.
func (handler *toolEffectHandler) invokeBatchOnce(
	ctx context.Context,
	requests []agentsdk.ConversationToolRequest,
	invoke func(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, []error, error),
) ([]agentsdk.ConversationToolResult, []error, error) {
	if len(requests) == 0 {
		return nil, nil, ErrToolEffectBatchInvalid
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(handler.definition.TimeoutMillis)*time.Millisecond)
	results, itemErrors, err := invoke(callCtx, cloneToolRequests(requests))
	timedOut := errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if timedOut && err != nil {
		err = errors.Join(context.DeadlineExceeded, err)
	}
	if err != nil {
		return nil, nil, err
	}
	if !validBatchCardinality(len(requests), len(results), itemErrors) {
		return nil, nil, ErrToolEffectBatchInvalid
	}
	return results, itemErrors, nil
}

func (handler *toolEffectHandler) prepareBatch(ctx context.Context, effects []harness.EffectRequest) ([]harnessports.EffectPreparationOutcome, error) {
	if len(effects) == 0 {
		return nil, ErrToolEffectInvalid
	}
	outcomes := make([]harnessports.EffectPreparationOutcome, len(effects))
	requests := make([]agentsdk.ConversationToolRequest, 0, len(effects))
	indexes := make([]int, 0, len(effects))
	for index, effect := range effects {
		outcomes[index] = harnessports.EffectPreparationOutcome{Index: index, EffectID: effect.ID}
		request, err := handler.decodeEffectRequest(effect)
		if err != nil {
			outcomes[index].Err = err
			continue
		}
		requests = append(requests, request)
		indexes = append(indexes, index)
	}
	if len(requests) == 0 {
		return outcomes, nil
	}
	authorizations, itemErrors, err := handler.authorizer.(ToolBatchAuthorizer).AuthorizeConversationTools(ctx, cloneToolRequests(requests))
	if err != nil {
		return nil, fmt.Errorf("authorize Tool Effect batch: %w", err)
	}
	if !validBatchCardinality(len(requests), len(authorizations), itemErrors) {
		return nil, ErrToolEffectBatchInvalid
	}
	for localIndex, request := range requests {
		globalIndex := indexes[localIndex]
		if itemErr := batchItemError(itemErrors, localIndex); itemErr != nil {
			outcomes[globalIndex].Err = classifyToolEffectError("authorize Tool Effect", itemErr)
			continue
		}
		prepared, prepareErr := handler.prepareAuthorized(effects[globalIndex], request, authorizations[localIndex])
		if prepareErr != nil {
			outcomes[globalIndex].Err = prepareErr
			continue
		}
		outcomes[globalIndex].Prepared = prepared
	}
	return outcomes, nil
}

func (handler *toolEffectHandler) prepareAuthorized(effect harness.EffectRequest, request agentsdk.ConversationToolRequest, authorization agentsdk.ConversationToolAuthorization) (harness.PreparedEffect, error) {
	if err := validateToolAuthorization(authorization); err != nil {
		return harness.PreparedEffect{}, err
	}
	authorizationSnapshot, err := harness.FreezeInputSnapshot(toolEffectAuthorizationContract, 1, toolEffectAuthorizationWire{Authorization: authorization})
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze authorization: %w", ErrToolEffectInvalid, err)
	}
	plan, err := harness.FreezeInputSnapshot(toolEffectPlanContract, 1, toolEffectRequestWire{Request: request, SourceAttachments: cloneSourceAttachments(request.SourceAttachments)})
	if err != nil {
		return harness.PreparedEffect{}, fmt.Errorf("%w: freeze plan: %w", ErrToolEffectInvalid, err)
	}
	return harnessports.NewPreparedEffect(effect, handler.descriptor, authorizationSnapshot, plan)
}

func (handler *toolEffectHandler) reauthorize(ctx context.Context, request agentsdk.ConversationToolRequest) error {
	authorization, err := handler.authorizer.AuthorizeConversationTool(ctx, request)
	if err != nil {
		return classifyToolEffectError("reauthorize Tool Effect", err)
	}
	return validateToolAuthorization(authorization)
}

func validateToolAuthorization(authorization agentsdk.ConversationToolAuthorization) error {
	if !authorization.Granted {
		return newToolClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "tool_access_denied", ErrToolEffectAuthorizationDenied)
	}
	if authorization.ConfirmationRequired {
		return newToolClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassAuthorization, "tool_confirmation_required", ErrToolEffectConfirmationRequired)
	}
	return nil
}

func (handler *toolEffectHandler) decodeEffectRequest(effect harness.EffectRequest) (agentsdk.ConversationToolRequest, error) {
	if !effect.Valid() {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: invalid Effect request envelope", ErrToolEffectInvalid)
	}
	if effect.Kind != handler.descriptor.Kind() || effect.HandlerKey != handler.descriptor.HandlerKey() || effect.HandlerVersion != handler.descriptor.Version() || effect.Input.Contract() != toolEffectInputContract || effect.Input.Version() != 1 {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: Effect handler identity or input contract mismatch", ErrToolEffectInvalid)
	}
	var wire toolEffectRequestWire
	if err := json.Unmarshal(effect.Input.Payload(), &wire); err != nil {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decode input: %w", ErrToolEffectInvalid, err)
	}
	wire.Request.SourceAttachments = cloneSourceAttachments(wire.SourceAttachments)
	wire.Request.IdempotencyKey = effect.IdempotencyKey
	if !validToolEffectRequest(wire.Request) {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decoded Tool request contract", ErrToolEffectInvalid)
	}
	if handler.inputContract == nil || handler.inputContract.Validate([]byte(wire.Request.Call.Arguments), len(wire.Request.Call.Arguments)) != nil {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decoded Tool arguments violate input contract", ErrToolEffectInvalid)
	}
	if digest := toolDefinitionDigest(wire.Request.Definition); digest != handler.definitionDigest {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decoded Tool definition digest %s differs from registered digest %s", ErrToolEffectInvalid, digest, handler.definitionDigest)
	}
	return cloneToolRequest(wire.Request), nil
}

func (handler *toolEffectHandler) decodePreparedPlan(prepared harness.PreparedEffect) (agentsdk.ConversationToolRequest, error) {
	if !handler.descriptor.Accepts(prepared) || prepared.Plan().Contract() != toolEffectPlanContract || prepared.Plan().Version() != 1 || prepared.Authorization().Contract() != toolEffectAuthorizationContract || prepared.Authorization().Version() != 1 {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: Prepared Effect descriptor or snapshot contract mismatch", ErrToolEffectInvalid)
	}
	var wire toolEffectRequestWire
	if err := json.Unmarshal(prepared.Plan().Payload(), &wire); err != nil {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decode plan: %w", ErrToolEffectInvalid, err)
	}
	wire.Request.SourceAttachments = cloneSourceAttachments(wire.SourceAttachments)
	if !validToolEffectRequest(wire.Request) {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decoded call plan request contract", ErrToolEffectInvalid)
	}
	if handler.inputContract == nil || handler.inputContract.Validate([]byte(wire.Request.Call.Arguments), len(wire.Request.Call.Arguments)) != nil {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: prepared Tool arguments violate input contract", ErrToolEffectInvalid)
	}
	if digest := toolDefinitionDigest(wire.Request.Definition); digest != handler.definitionDigest {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: call plan Tool definition digest %s differs from registered digest %s", ErrToolEffectInvalid, digest, handler.definitionDigest)
	}
	if wire.Request.IdempotencyKey != prepared.Request().IdempotencyKey {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: call plan idempotency key mismatch", ErrToolEffectInvalid)
	}
	return cloneToolRequest(wire.Request), nil
}

func (handler *toolEffectHandler) acceptsRequest(request agentsdk.ConversationToolRequest) bool {
	return validToolEffectRequest(request) && sameToolDefinition(request.Definition, handler.definition)
}

func (handler *toolEffectHandler) compileResult(result agentsdk.ConversationToolResult) (harnessports.EffectResult, error) {
	result, outcome, failure, err := normalizeToolEffectResult(result, handler.definition.MaxOutputBytes)
	if err != nil {
		if handler.definition.Effect == "write" {
			return harnessports.EffectResult{}, handler.classifyInvocationError("validate Tool Effect receipt", err)
		}
		return harnessports.EffectResult{}, err
	}
	if result.Status == "completed" && (handler.outputContract == nil || handler.outputContract.Validate(result.Content, handler.definition.MaxOutputBytes) != nil) {
		contractErr := newToolClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "tool_output_invalid", ErrToolEffectInvalid)
		if handler.definition.Effect == "write" {
			return harnessports.EffectResult{}, handler.classifyInvocationError("validate Tool Effect output contract", contractErr)
		}
		return harnessports.EffectResult{}, contractErr
	}
	receipt, err := harness.FreezeInputSnapshot(toolResultContract, 1, toolResultWire{Result: result})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: freeze receipt: %w", ErrToolEffectInvalid, err)
	}
	usage, err := harness.NewEffectUsage(harness.EffectUsageSpec{ToolCalls: 1})
	if err != nil {
		return harnessports.EffectResult{}, fmt.Errorf("%w: compile Tool Effect usage: %w", ErrToolEffectInvalid, err)
	}
	return harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{Outcome: outcome, Receipt: receipt, Usage: &usage, Failure: failure})
}

func (handler *toolEffectHandler) classifyInvocationError(operation string, cause error) error {
	if handler != nil && handler.definition.Effect == "write" {
		return newToolClassifiedError(harness.EffectOutcomeUncertain, harness.FailureClassUncertain, "external_result_unknown", fmt.Errorf("%s: %w", operation, cause))
	}
	return classifyToolEffectError(operation, cause)
}

func normalizeToolEffectResult(result agentsdk.ConversationToolResult, maxOutputBytes int) (agentsdk.ConversationToolResult, harness.EffectOutcome, *harness.EffectFailure, error) {
	if maxOutputBytes < 1 || len(result.Content) > maxOutputBytes || len(result.Content) > 0 && !json.Valid(result.Content) {
		return agentsdk.ConversationToolResult{}, "", nil, newToolClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "tool_result_invalid", ErrToolEffectInvalid)
	}
	switch result.Status {
	case "completed", "pending":
		if result.ErrorCode != "" || result.Status == "pending" && result.Completion != "" {
			return agentsdk.ConversationToolResult{}, "", nil, newToolClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "tool_result_invalid", ErrToolEffectInvalid)
		}
		return cloneToolResult(result), harness.EffectOutcomeSucceeded, nil, nil
	case "failed", "uncertain":
		class, outcome := harness.FailureClassTerminal, harness.EffectOutcomeFailed
		if result.Status == "uncertain" {
			class, outcome = harness.FailureClassUncertain, harness.EffectOutcomeUncertain
		}
		failure := validToolFailure(class, result.ErrorCode, "tool_failed")
		sanitized := agentsdk.ConversationToolResult{Status: result.Status, ErrorCode: failure.Code(), Content: json.RawMessage(`{"error":"` + failure.Code() + `"}`)}
		return sanitized, outcome, &failure, nil
	default:
		return agentsdk.ConversationToolResult{}, "", nil, newToolClassifiedError(harness.EffectOutcomeFailed, harness.FailureClassInvalidContract, "tool_result_invalid", ErrToolEffectInvalid)
	}
}

func classifyToolEffectError(operation string, cause error) error {
	if cause == nil {
		return nil
	}
	class, code, outcome := harness.FailureClassInternal, "tool_execution_failed", harness.EffectOutcomeFailed
	switch {
	case errors.Is(cause, context.Canceled):
		class, code, outcome = harness.FailureClassCanceled, "tool_cancelled", harness.EffectOutcomeCancelled
	case errors.Is(cause, context.DeadlineExceeded):
		class, code, outcome = harness.FailureClassDeadline, "tool_timeout", harness.EffectOutcomeCancelled
	default:
		var toolError *toolsdk.Error
		if errors.As(cause, &toolError) {
			switch toolError.Class {
			case toolsdk.ErrorClassForbidden:
				class, code = harness.FailureClassAuthorization, "tool_access_denied"
			case toolsdk.ErrorClassBadRequest:
				class, code = harness.FailureClassInvalidContract, "tool_arguments_invalid"
			case toolsdk.ErrorClassRateLimited, toolsdk.ErrorClassUnavailable:
				class, code = harness.FailureClassRetryable, "tool_unavailable"
			case toolsdk.ErrorClassNotFound, toolsdk.ErrorClassConflict:
				class, code = harness.FailureClassTerminal, "tool_rejected"
			}
			if toolError.Retryable {
				class, code = harness.FailureClassRetryable, "tool_unavailable"
			}
		}
	}
	return newToolClassifiedError(outcome, class, code, fmt.Errorf("%s: %w", operation, cause))
}

func newToolClassifiedError(outcome harness.EffectOutcome, class harness.FailureClass, code string, cause error) error {
	failure := validToolFailure(class, code, "tool_execution_failed")
	classified, err := harnessports.NewClassifiedEffectError(outcome, failure, cause)
	if err != nil {
		return errors.Join(ErrToolEffectInvalid, cause, err)
	}
	return classified
}

func validToolFailure(class harness.FailureClass, code, fallback string) harness.EffectFailure {
	failure, err := harness.NewEffectFailure(class, strings.TrimSpace(code))
	if err == nil {
		return failure
	}
	failure, err = harness.NewEffectFailure(class, fallback)
	if err != nil {
		return harness.EffectFailure{}
	}
	return failure
}

func validToolEffectDefinition(definition agentsdk.ConversationToolDefinition) bool {
	if strings.TrimSpace(definition.Key) == "" || strings.TrimSpace(definition.Key) != definition.Key || len(definition.Key) > 64 || strings.TrimSpace(definition.Version) == "" || len(definition.Version) > 64 || strings.TrimSpace(definition.ActionKey) == "" || len(definition.ActionKey) > 128 || definition.TimeoutMillis < 1 || definition.TimeoutMillis > int((5*time.Minute)/time.Millisecond) || definition.MaxOutputBytes < 1 || definition.MaxOutputBytes > 16<<20 {
		return false
	}
	if definition.Effect != "read" && definition.Effect != "write" {
		return false
	}
	switch definition.Idempotency {
	case "none", "natural", "key", "reconcile":
	default:
		return false
	}
	return definition.Effect != "write" || definition.Idempotency != "natural"
}

func validToolEffectRequest(request agentsdk.ConversationToolRequest) bool {
	return request.Authority.Known && strings.TrimSpace(request.Authority.RuntimeID) != "" && strings.TrimSpace(request.Authority.TenantID) != "" && strings.TrimSpace(request.Authority.UserID) != "" &&
		strings.TrimSpace(request.ConversationID) != "" && strings.TrimSpace(request.RunID) != "" && request.Step >= 0 && strings.TrimSpace(request.Call.ID) != "" && request.Call.Name == request.Definition.Key && len(request.Call.Arguments) > 0 && json.Valid([]byte(request.Call.Arguments)) && validToolEffectDefinition(request.Definition)
}

func sameToolDefinition(left, right agentsdk.ConversationToolDefinition) bool {
	leftDigest, rightDigest := toolDefinitionDigest(left), toolDefinitionDigest(right)
	return leftDigest.Valid() && rightDigest.Valid() && leftDigest == rightDigest
}

func toolDefinitionDigest(value agentsdk.ConversationToolDefinition) harness.Digest {
	digest, err := ToolDefinitionDigest(value)
	if err != nil {
		// Callers use Valid to fail closed on malformed definitions.
		return ""
	}
	return digest
}

// ToolDefinitionDigest is the single cross-layer identity for a Tool contract.
// RawMessage object-key order is not semantic, so both Schemas are canonicalized
// before hashing. Persistence projections and Handler registration must use
// this function rather than hashing their local JSON encoding.
func ToolDefinitionDigest(value agentsdk.ConversationToolDefinition) (harness.Digest, error) {
	normalized, err := normalizeToolDefinition(value)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(normalized)
	if err != nil {
		return "", fmt.Errorf("encode canonical Tool definition: %w", err)
	}
	return harness.NewDigest(raw), nil
}

func normalizeToolDefinition(value agentsdk.ConversationToolDefinition) (agentsdk.ConversationToolDefinition, error) {
	value = cloneToolDefinition(value)
	input, _, err := execution.CanonicalJSONContract(value.InputSchema)
	if err != nil {
		return agentsdk.ConversationToolDefinition{}, fmt.Errorf("normalize input Schema: %w", err)
	}
	output, _, err := execution.CanonicalHandlerOutputJSONContract(value.OutputSchema, value.MaxOutputBytes)
	if err != nil {
		return agentsdk.ConversationToolDefinition{}, fmt.Errorf("normalize output Schema: %w", err)
	}
	value.InputSchema = input
	value.OutputSchema = output
	return value, nil
}

func cloneToolDefinition(value agentsdk.ConversationToolDefinition) agentsdk.ConversationToolDefinition {
	value.InputSchema = append(json.RawMessage(nil), value.InputSchema...)
	value.OutputSchema = append(json.RawMessage(nil), value.OutputSchema...)
	value.ExecutionPlan = append([]toolsdk.ProgressStep(nil), value.ExecutionPlan...)
	return value
}

func cloneToolRequest(value agentsdk.ConversationToolRequest) agentsdk.ConversationToolRequest {
	value.Definition = cloneToolDefinition(value.Definition)
	value.SourceAttachments = cloneSourceAttachments(value.SourceAttachments)
	if value.ResultProducer != nil {
		producer := *value.ResultProducer
		value.ResultProducer = &producer
	}
	if value.Confirmation != nil {
		confirmation := *value.Confirmation
		value.Confirmation = &confirmation
	}
	return value
}

func cloneToolRequests(values []agentsdk.ConversationToolRequest) []agentsdk.ConversationToolRequest {
	cloned := make([]agentsdk.ConversationToolRequest, len(values))
	for index, value := range values {
		cloned[index] = cloneToolRequest(value)
	}
	return cloned
}

func cloneSourceAttachments(values []agentsdk.ConversationSourceAttachment) []agentsdk.ConversationSourceAttachment {
	return append([]agentsdk.ConversationSourceAttachment(nil), values...)
}

func cloneToolResult(value agentsdk.ConversationToolResult) agentsdk.ConversationToolResult {
	value.Content = append(json.RawMessage(nil), value.Content...)
	value.Citations = append([]toolsdk.Citation(nil), value.Citations...)
	return value
}

func validBatchCardinality(requests, values int, itemErrors []error) bool {
	return requests == values && (len(itemErrors) == 0 || len(itemErrors) == requests)
}

func batchItemError(itemErrors []error, index int) error {
	if len(itemErrors) == 0 {
		return nil
	}
	return itemErrors[index]
}

func CompileToolStartProjection(scope ToolProjectionScope, prepared []harness.PreparedEffect) (ToolStartProjection, error) {
	projection := ToolStartProjection{Scope: scope, Items: make([]ToolStartProjectionItem, len(prepared))}
	for index, effect := range prepared {
		if !effect.Valid() || effect.Plan().Contract() != toolEffectPlanContract || effect.Plan().Version() != 1 || effect.Authorization().Contract() != toolEffectAuthorizationContract || effect.Authorization().Version() != 1 {
			return ToolStartProjection{}, ErrToolEffectInvalid
		}
		var plan toolEffectRequestWire
		if err := json.Unmarshal(effect.Plan().Payload(), &plan); err != nil {
			return ToolStartProjection{}, fmt.Errorf("decode Tool Effect projection plan: %w", err)
		}
		var authorization toolEffectAuthorizationWire
		if err := json.Unmarshal(effect.Authorization().Payload(), &authorization); err != nil {
			return ToolStartProjection{}, fmt.Errorf("decode Tool Effect projection authorization: %w", err)
		}
		request := effect.Request()
		projection.Items[index] = ToolStartProjectionItem{
			EffectID: request.ID, Call: plan.Request.Call, Definition: plan.Request.Definition,
			Authorization: authorization.Authorization, IdempotencyKey: request.IdempotencyKey,
		}
	}
	if !projection.Valid() {
		return ToolStartProjection{}, ErrToolEffectInvalid
	}
	return projection, nil
}

func CompileToolSettleProjection(scope ToolProjectionScope, prepared []harness.PreparedEffect, outcomes []harnessports.EffectExecutionOutcome, settlements []harness.EffectSettlement) (ToolSettleProjection, error) {
	if len(prepared) == 0 || len(prepared) != len(outcomes) || len(prepared) != len(settlements) {
		return ToolSettleProjection{}, ErrToolEffectInvalid
	}
	projection := ToolSettleProjection{Scope: scope, Items: make([]ToolSettleProjectionItem, len(prepared))}
	for index, effect := range prepared {
		request := effect.Request()
		if outcomes[index].Index != index || outcomes[index].EffectID != request.ID || settlements[index].EffectID != request.ID || effect.Plan().Contract() != toolEffectPlanContract {
			return ToolSettleProjection{}, ErrToolEffectInvalid
		}
		var plan toolEffectRequestWire
		if err := json.Unmarshal(effect.Plan().Payload(), &plan); err != nil {
			return ToolSettleProjection{}, fmt.Errorf("decode Tool Effect settle plan: %w", err)
		}
		var result agentsdk.ConversationToolResult
		if outcomes[index].Err == nil {
			if outcomes[index].Result.Receipt().Contract() != toolResultContract || outcomes[index].Result.Receipt().Version() != 1 {
				return ToolSettleProjection{}, ErrToolEffectInvalid
			}
			var receipt toolResultWire
			if err := json.Unmarshal(outcomes[index].Result.Receipt().Payload(), &receipt); err != nil {
				return ToolSettleProjection{}, fmt.Errorf("decode Tool Effect receipt: %w", err)
			}
			result = receipt.Result
		} else {
			failure := settlements[index].Failure
			if failure == nil || !failure.Valid() {
				return ToolSettleProjection{}, ErrToolEffectInvalid
			}
			status := "failed"
			if settlements[index].Outcome == harness.EffectOutcomeUncertain {
				status = "uncertain"
			}
			result = agentsdk.ConversationToolResult{Status: status, ErrorCode: failure.Code(), Content: json.RawMessage(`{"error":"` + failure.Code() + `"}`)}
		}
		projection.Items[index] = ToolSettleProjectionItem{EffectID: request.ID, CallID: plan.Request.Call.ID, IdempotencyKey: request.IdempotencyKey, Result: result}
	}
	if !projection.Valid() {
		return ToolSettleProjection{}, ErrToolEffectInvalid
	}
	return projection, nil
}

func DecodeToolEffectResult(result harnessports.EffectResult) (agentsdk.ConversationToolResult, error) {
	if !result.Valid() || result.Receipt().Contract() != toolResultContract || result.Receipt().Version() != 1 {
		return agentsdk.ConversationToolResult{}, ErrToolEffectInvalid
	}
	var receipt toolResultWire
	if err := json.Unmarshal(result.Receipt().Payload(), &receipt); err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("decode Tool Effect result: %w", err)
	}
	return cloneToolResult(receipt.Result), nil
}
