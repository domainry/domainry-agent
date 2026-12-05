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
)

const CodeEffectHandlerKey = "conversation_code"

var (
	ErrCodeEffectInvalid  = errors.New("conversation Code Effect invalid")
	ErrCodeEffectDeferred = errors.New("conversation Code Effect deferred")
)

type codeEffectDeferredError struct{ cause error }

func (err *codeEffectDeferredError) Error() string { return ErrCodeEffectDeferred.Error() }
func (err *codeEffectDeferredError) Unwrap() error { return err.cause }
func (err *codeEffectDeferredError) Is(target error) bool {
	return target == ErrCodeEffectDeferred
}

// DeferCodeEffect preserves the application-owned wait/reconciliation cause
// while giving the Handler a stable classification that can be recovered by
// rerunning the deterministic sandbox against already committed child receipts.
func DeferCodeEffect(cause error) error {
	if cause == nil {
		return ErrCodeEffectInvalid
	}
	return &codeEffectDeferredError{cause: cause}
}

type codeEffectHandler struct{ *toolEffectHandler }

func NewCodeEffectHandler(authorizer agentsdk.ConversationToolAuthorizer, host agentsdk.ConversationToolHost) (harnessports.EffectHandler, error) {
	if authorizer == nil || host == nil {
		return nil, ErrCodeEffectInvalid
	}
	registered := agentsdk.ConversationCodeTool()
	normalized, err := normalizeToolDefinition(registered)
	if err != nil || !validToolEffectDefinition(normalized) {
		return nil, errors.Join(ErrCodeEffectInvalid, err)
	}
	inputContract, err := execution.CompileJSONContract(normalized.InputSchema)
	if err != nil {
		return nil, fmt.Errorf("%w: input contract: %w", ErrCodeEffectInvalid, err)
	}
	outputContract, err := execution.CompileHandlerOutputJSONContract(normalized.OutputSchema, normalized.MaxOutputBytes)
	if err != nil {
		return nil, fmt.Errorf("%w: output contract: %w", ErrCodeEffectInvalid, err)
	}
	descriptor, err := harnessports.NewEffectDescriptor(harnessports.EffectDescriptorSpec{
		Kind: harness.EffectKindCode, HandlerKey: CodeEffectHandlerKey, Version: registered.Version,
		ResourcePool: harness.EffectResourcePoolCode, ResourceClass: "code.sandbox", ExecutionTimeoutMillis: int64(registered.TimeoutMillis),
		MaxResultBytes: registered.MaxOutputBytes + (16 << 10), CPUTimeMilliseconds: int64(registered.TimeoutMillis), MemoryBytes: 256 << 20,
		FilesystemPolicy: harness.EffectFilesystemNone, NetworkPolicy: harness.EffectNetworkNone,
		Mutability: harnessports.EffectMutabilityRead, Idempotency: harnessports.EffectIdempotencyNatural,
		CommitPoint: "sandbox_started", Cancellation: harnessports.EffectCancellationCooperative, Timeout: harnessports.EffectTimeoutCooperative,
		SupportsReconcile: true,
	})
	if err != nil {
		return nil, fmt.Errorf("%w: descriptor: %w", ErrCodeEffectInvalid, err)
	}
	base := &toolEffectHandler{
		descriptor: descriptor, definition: registered, definitionDigest: toolDefinitionDigest(normalized),
		inputContract: inputContract, outputContract: outputContract, authorizer: authorizer, host: host,
	}
	if !base.definitionDigest.Valid() {
		return nil, ErrCodeEffectInvalid
	}
	return &codeEffectHandler{toolEffectHandler: base}, nil
}

func NewCodeEffectRequest(effectID harness.EffectID, idempotencyKey string, request agentsdk.ConversationToolRequest) (harness.EffectRequest, error) {
	registered := agentsdk.ConversationCodeTool()
	if !sameToolDefinition(request.Definition, registered) || !validToolEffectRequest(request) {
		return harness.EffectRequest{}, ErrCodeEffectInvalid
	}
	wire := toolEffectRequestWire{Request: cloneToolRequest(request), SourceAttachments: cloneSourceAttachments(request.SourceAttachments)}
	wire.Request.SourceAttachments = nil
	input, err := harness.FreezeInputSnapshot(toolEffectInputContract, 1, wire)
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: freeze input: %w", ErrCodeEffectInvalid, err)
	}
	reservation, err := harness.NewBudgetUsage(harness.BudgetUsageSpec{ToolCalls: 1})
	if err != nil {
		return harness.EffectRequest{}, fmt.Errorf("%w: compile budget reservation: %w", ErrCodeEffectInvalid, err)
	}
	effect := harness.EffectRequest{
		ID: effectID, IdempotencyKey: strings.TrimSpace(idempotencyKey), Kind: harness.EffectKindCode,
		HandlerKey: CodeEffectHandlerKey, HandlerVersion: registered.Version, Reservation: reservation, Input: input,
	}
	if !effect.Valid() {
		return harness.EffectRequest{}, ErrCodeEffectInvalid
	}
	return effect, nil
}

func DecodeCodeEffectRequest(effect harness.EffectRequest) (agentsdk.ConversationToolRequest, error) {
	registered := agentsdk.ConversationCodeTool()
	if !effect.Valid() || effect.Kind != harness.EffectKindCode || effect.HandlerKey != CodeEffectHandlerKey || effect.HandlerVersion != registered.Version || effect.Input.Contract() != toolEffectInputContract || effect.Input.Version() != 1 {
		return agentsdk.ConversationToolRequest{}, ErrCodeEffectInvalid
	}
	var wire toolEffectRequestWire
	if err := json.Unmarshal(effect.Input.Payload(), &wire); err != nil {
		return agentsdk.ConversationToolRequest{}, fmt.Errorf("%w: decode input: %w", ErrCodeEffectInvalid, err)
	}
	wire.Request.SourceAttachments = cloneSourceAttachments(wire.SourceAttachments)
	wire.Request.IdempotencyKey = effect.IdempotencyKey
	if !validToolEffectRequest(wire.Request) || !sameToolDefinition(wire.Request.Definition, registered) {
		return agentsdk.ConversationToolRequest{}, ErrCodeEffectInvalid
	}
	return cloneToolRequest(wire.Request), nil
}

func (handler *codeEffectHandler) Execute(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.execute(ctx, prepared, false)
}

func (handler *codeEffectHandler) Reconcile(ctx context.Context, prepared harness.PreparedEffect) (harnessports.EffectResult, error) {
	return handler.execute(ctx, prepared, true)
}

func (handler *codeEffectHandler) execute(ctx context.Context, prepared harness.PreparedEffect, reconcile bool) (harnessports.EffectResult, error) {
	request, err := handler.decodePreparedPlan(prepared)
	if err != nil {
		return harnessports.EffectResult{}, err
	}
	if err = handler.reauthorize(ctx, request); err != nil {
		return harnessports.EffectResult{}, err
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(handler.definition.TimeoutMillis)*time.Millisecond)
	var result agentsdk.ConversationToolResult
	if reconcile {
		result, err = handler.host.ReconcileConversationTool(callCtx, request)
	} else {
		result, err = handler.host.InvokeConversationTool(callCtx, request)
	}
	timedOut := errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if err != nil {
		if errors.Is(err, ErrCodeEffectDeferred) {
			deferred, deferredErr := harnessports.NewDeferredEffectError(err)
			if deferredErr != nil {
				return harnessports.EffectResult{}, errors.Join(err, deferredErr)
			}
			return harnessports.EffectResult{}, deferred
		}
		if timedOut {
			return handler.compileResult(agentsdk.ConversationToolResult{Status: "failed", ErrorCode: "tool_timeout", Content: []byte(`{"error":"tool_timeout"}`)})
		}
		return harnessports.EffectResult{}, handler.classifyInvocationError("execute Code Effect", err)
	}
	return handler.compileResult(result)
}

func DecodeCodeEffectResult(result harnessports.EffectResult) (agentsdk.ConversationToolResult, error) {
	return DecodeToolEffectResult(result)
}

var _ harnessports.EffectHandler = (*codeEffectHandler)(nil)
var _ harnessports.EffectReconciler = (*codeEffectHandler)(nil)
