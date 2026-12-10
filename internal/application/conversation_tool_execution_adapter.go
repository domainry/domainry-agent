package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-foundation/logging"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

type conversationToolExecutionInput struct {
	claim          persistence.ConversationClaim
	step           persistence.ConversationExecutionStep
	request        agentsdk.ConversationToolRequest
	compiled       conversationCompiledTool
	replayed       bool
	recordState    string
	historyRecords []persistence.ConversationToolExecution
	parentID       string
	callIndex      int
}

type conversationToolExecutionOutput struct {
	result       agentsdk.ConversationToolResult
	releaseError error
}

// conversationToolExecutionAdapter owns one external execution protocol. The
// main loop depends only on this interface; Tool identities are immutable
// registration data assembled before workers start.
type conversationToolExecutionAdapter interface {
	Authorizer() agentsdk.ConversationToolAuthorizer
	Execute(context.Context, conversationToolExecutionInput) (conversationToolExecutionOutput, error)
	ValidateReplay(context.Context, conversationToolExecutionInput, persistence.ConversationToolExecution) error
}

type conversationToolExecutionAdapterRegistration struct {
	toolKey string
	adapter conversationToolExecutionAdapter
}

type conversationToolExecutionAdapterRegistry struct {
	fallback  conversationToolExecutionAdapter
	overrides map[string]conversationToolExecutionAdapter
}

func newConversationToolExecutionAdapterRegistry(fallback conversationToolExecutionAdapter, registrations ...conversationToolExecutionAdapterRegistration) (*conversationToolExecutionAdapterRegistry, error) {
	if fallback == nil || fallback.Authorizer() == nil {
		return nil, fmt.Errorf("Conversation Tool execution fallback is incomplete")
	}
	overrides := make(map[string]conversationToolExecutionAdapter, len(registrations))
	for index, registration := range registrations {
		key := strings.TrimSpace(registration.toolKey)
		if key == "" || key != registration.toolKey || len(key) > 64 || registration.adapter == nil || registration.adapter.Authorizer() == nil {
			return nil, fmt.Errorf("Conversation Tool execution adapter registration %d is invalid", index)
		}
		if _, duplicate := overrides[key]; duplicate {
			return nil, fmt.Errorf("Conversation Tool execution adapter %q is duplicated", key)
		}
		overrides[key] = registration.adapter
	}
	return &conversationToolExecutionAdapterRegistry{fallback: fallback, overrides: overrides}, nil
}

func (registry *conversationToolExecutionAdapterRegistry) Resolve(toolKey string) (conversationToolExecutionAdapter, error) {
	if registry == nil || registry.fallback == nil {
		return nil, fmt.Errorf("Conversation Tool execution adapter registry is unavailable")
	}
	if adapter := registry.overrides[toolKey]; adapter != nil {
		return adapter, nil
	}
	return registry.fallback, nil
}

func (s *conversationToolUseCases) assembleConversationToolExecutionAdapters() error {
	if s == nil || s.options.ToolHost == nil {
		return fmt.Errorf("assemble Conversation Tool execution adapters: Tool Host is required")
	}
	registrations := make([]conversationToolExecutionAdapterRegistration, 0, len(agentsdk.ConversationCodingTools())+3)
	if s.options.CodeRuntime != nil {
		registrations = append(registrations, conversationToolExecutionAdapterRegistration{
			toolKey: agentsdk.ConversationCodeToolKey,
			adapter: conversationCodeExecutionAdapter{service: s},
		})
	}
	if s.options.CodingRuntime != nil {
		adapter := conversationCodingExecutionAdapter{service: s}
		for _, definition := range agentsdk.ConversationCodingTools() {
			registrations = append(registrations, conversationToolExecutionAdapterRegistration{toolKey: definition.Key, adapter: adapter})
		}
	}
	registrations = append(registrations,
		conversationToolExecutionAdapterRegistration{toolKey: "execution_read", adapter: conversationExecutionReadAdapter{service: s}},
		conversationToolExecutionAdapterRegistration{toolKey: "tool_result_read", adapter: conversationToolResultReadAdapter{service: s}},
	)
	registry, err := newConversationToolExecutionAdapterRegistry(conversationProductToolExecutionAdapter{service: s}, registrations...)
	if err != nil {
		return fmt.Errorf("assemble Conversation Tool execution adapters: %w", err)
	}
	s.toolExecutionAdapters = registry
	return nil
}

type conversationProductToolExecutionAdapter struct {
	service conversationProductToolExecutionDependencies
}

type conversationProductToolExecutionDependencies interface {
	conversationOptions() ConversationOptions
	conversationRepository() persistence.ConversationRepository
	conversationToolProtocols() *conversationToolProtocolRegistry
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

func (adapter conversationProductToolExecutionAdapter) Authorizer() agentsdk.ConversationToolAuthorizer {
	if adapter.service == nil {
		return nil
	}
	return adapter.service.conversationOptions().ToolHost
}

func (adapter conversationProductToolExecutionAdapter) ValidateReplay(context.Context, conversationToolExecutionInput, persistence.ConversationToolExecution) error {
	return nil
}

func (adapter conversationProductToolExecutionAdapter) Execute(ctx context.Context, input conversationToolExecutionInput) (conversationToolExecutionOutput, error) {
	s := adapter.service
	if s == nil || s.conversationOptions().ToolHost == nil {
		return conversationToolExecutionOutput{}, conversationFailure("unavailable", "tool_host_unavailable")
	}
	// Ordinary top-level product Tools must execute through the durable Tool
	// Effect protocol. Startup-registered dedicated control protocols are local
	// transactional state transitions, not external effects, and deliberately
	// execute here without manufacturing an Effect receipt. The remaining use is
	// a Code Effect's nested subtool; its parent owns reconciliation while the
	// child ledger preserves the exact nested receipt.
	if input.parentID == "" && !s.conversationToolProtocols().DedicatedKey(input.request.Definition.Key) {
		return conversationToolExecutionOutput{}, conversationFailure("unavailable", "tool_effect_required")
	}
	request, frozen, call := input.request, input.request.Definition, input.request.Call
	toolCtx, cancel := s.externalCallContext(ctx, time.Duration(frozen.TimeoutMillis)*time.Millisecond)
	toolCtx = toolsdk.WithProgressReporter(toolCtx, func(progressCtx context.Context, progress toolsdk.Progress) error {
		return s.conversationRepository().AppendEvent(progressCtx, input.claim, "tool.progress", map[string]any{
			"step": input.step.Number, "attempt": input.claim.Run.Attempt, "call_id": call.ID, "tool": call.Name,
			"progress_key": progress.Key, "detail": progress.Detail, "status": progress.Status, "updated_at": time.Now().UTC(),
		})
	})
	invoke := s.conversationOptions().ToolHost.InvokeConversationTool
	if input.replayed && (input.recordState == "uncertain" || input.request.Definition.Idempotency == "reconcile") {
		invoke = s.conversationOptions().ToolHost.ReconcileConversationTool
	}
	result, invokeErr := invoke(toolCtx, request)
	cancel()
	var releaseErr error
	if invokeErr != nil {
		logging.RecordFailure(ctx, "agent_tool_host_failed", invokeErr, logging.Failure{Stage: "tool_execution", Dependency: "tool_host", Retryable: conversationToolRetryable(ctx, invokeErr)})
		code := conversationToolFailureCode(invokeErr)
		if resultAuthorizationFailed(invokeErr) {
			code = conversationModelFailureCode(invokeErr, "tool_access_denied")
			releaseErr = conversationFailure("forbidden", code)
		}
		result = agentsdk.ConversationToolResult{Status: "failed", ErrorCode: code, Content: json.RawMessage(`{"error":"` + code + `"}`)}
		if releaseErr == nil && errors.Is(invokeErr, context.DeadlineExceeded) && ctx.Err() == nil {
			result.ErrorCode, result.Content = "tool_timeout", json.RawMessage(`{"error":"tool_timeout"}`)
		}
		if releaseErr == nil && ctx.Err() != nil {
			result.ErrorCode, result.Content = "execution_interrupted", json.RawMessage(`{"error":"execution_interrupted"}`)
		}
		if frozen.Effect == "write" {
			result.Status, result.ErrorCode = "uncertain", "external_result_unknown"
		}
	}
	if result.Status == "completed" && (len(result.Content) > frozen.MaxOutputBytes || input.compiled.validateOutput(result.Content) != nil) {
		result = agentsdk.ConversationToolResult{Status: "failed", ErrorCode: "tool_output_invalid", Content: json.RawMessage(`{"error":"tool_output_invalid"}`)}
		if frozen.Effect == "write" {
			result.Status = "uncertain"
		}
	}
	result, err := sanitizeExternalConversationToolResult(ctx, result)
	if err != nil {
		return conversationToolExecutionOutput{}, err
	}
	return conversationToolExecutionOutput{result: result, releaseError: releaseErr}, nil
}

type conversationCodeExecutionAdapter struct {
	service conversationCodeExecutionDependencies
}

type conversationCodeExecutionDependencies interface {
	conversationOptions() ConversationOptions
	executeConversationCode(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall) (agentsdk.ConversationToolResult, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	repositoryCapabilities() *conversationRepositoryPorts
}

func (adapter conversationCodeExecutionAdapter) Authorizer() agentsdk.ConversationToolAuthorizer {
	if adapter.service == nil {
		return nil
	}
	return adapter.service.conversationOptions().PersonalAuthorizer
}

func (adapter conversationCodeExecutionAdapter) ValidateReplay(ctx context.Context, input conversationToolExecutionInput, record persistence.ConversationToolExecution) error {
	if input.historyRecords != nil {
		return validateConversationCodeReceipt(record, executionHistoryChildren(input.historyRecords, input.request.Call.ID))
	}
	repo := adapter.service.repositoryCapabilities().execution.code
	if repo == nil {
		return conversationFailure("unavailable", "code_runtime_unavailable")
	}
	children, err := repo.ExecutionSubtools(ctx, input.claim, input.step.Number, input.request.Call.ID)
	if err != nil {
		return fmt.Errorf("read Conversation Code child receipts: %w", err)
	}
	return validateConversationCodeReceipt(record, children)
}

func (adapter conversationCodeExecutionAdapter) Execute(ctx context.Context, input conversationToolExecutionInput) (conversationToolExecutionOutput, error) {
	s := adapter.service
	toolCtx, cancel := s.externalCallContext(ctx, time.Duration(input.request.Definition.TimeoutMillis)*time.Millisecond)
	result, err := s.executeConversationCode(toolCtx, input.claim, input.step, input.request.Call)
	timedOut := errors.Is(toolCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if timedOut {
		return conversationToolExecutionOutput{result: personalToolFailure("tool_timeout")}, nil
	}
	if err != nil {
		return conversationToolExecutionOutput{}, err
	}
	return conversationToolExecutionOutput{result: result}, nil
}

type conversationCodingExecutionAdapter struct {
	service conversationCodingExecutionDependencies
}

type conversationCodingExecutionDependencies interface {
	conversationCodingAuthorizationDependencies
	executeConversationCoding(context.Context, agentsdk.ConversationToolRequest, bool) (agentsdk.ConversationToolResult, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

func (adapter conversationCodingExecutionAdapter) Authorizer() agentsdk.ConversationToolAuthorizer {
	return conversationCodingAuthorizer{s: adapter.service}
}

func (conversationCodingExecutionAdapter) ValidateReplay(context.Context, conversationToolExecutionInput, persistence.ConversationToolExecution) error {
	return nil
}

func (adapter conversationCodingExecutionAdapter) Execute(ctx context.Context, input conversationToolExecutionInput) (conversationToolExecutionOutput, error) {
	s, frozen := adapter.service, input.request.Definition
	toolCtx, cancel := s.externalCallContext(ctx, time.Duration(frozen.TimeoutMillis)*time.Millisecond)
	result, err := s.executeConversationCoding(toolCtx, input.request, input.replayed && (input.recordState == "uncertain" || frozen.Idempotency == "reconcile"))
	timedOut := errors.Is(toolCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if err != nil {
		logging.RecordFailure(ctx, "agent_coding_runtime_failed", err, logging.Failure{Stage: "coding_runtime", Dependency: "coding_runtime"})
		result = agentsdk.ConversationToolResult{Status: "failed", ErrorCode: "coding_runtime_failed", Content: json.RawMessage(`{"error":"coding_runtime_failed"}`)}
		if timedOut {
			result.ErrorCode, result.Content = "coding_timeout", json.RawMessage(`{"error":"coding_timeout"}`)
		}
		if frozen.Effect == "write" {
			result.Status, result.ErrorCode = "uncertain", "coding_result_unknown"
		}
	}
	validStatus := result.Status == "completed" || result.Status == "failed" || result.Status == "pending" || result.Status == "uncertain"
	validContent := len(result.Content) == 0 || json.Valid(result.Content)
	if !validStatus || !validContent || len(result.Content) > frozen.MaxOutputBytes || result.Status == "completed" && input.compiled.validateOutput(result.Content) != nil {
		result = agentsdk.ConversationToolResult{Status: "failed", ErrorCode: "coding_result_invalid", Content: json.RawMessage(`{"error":"coding_result_invalid"}`)}
		if frozen.Effect == "write" {
			result.Status, result.ErrorCode = "uncertain", "coding_result_unknown"
		}
	}
	result, err = sanitizeExternalConversationToolResult(ctx, result)
	if err != nil {
		return conversationToolExecutionOutput{}, err
	}
	return conversationToolExecutionOutput{result: result}, nil
}

type conversationExecutionReadAdapter struct {
	service conversationExecutionReadDependencies
}

type conversationExecutionReadDependencies interface {
	conversationOptions() ConversationOptions
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	readConversationExecution(context.Context, agentsdk.ConversationToolRequest) agentsdk.ConversationToolResult
}

func (adapter conversationExecutionReadAdapter) Authorizer() agentsdk.ConversationToolAuthorizer {
	return adapter.service.conversationOptions().ToolHost
}
func (conversationExecutionReadAdapter) ValidateReplay(context.Context, conversationToolExecutionInput, persistence.ConversationToolExecution) error {
	return nil
}
func (adapter conversationExecutionReadAdapter) Execute(ctx context.Context, input conversationToolExecutionInput) (conversationToolExecutionOutput, error) {
	toolCtx, cancel := adapter.service.externalCallContext(ctx, time.Duration(input.request.Definition.TimeoutMillis)*time.Millisecond)
	result := adapter.service.readConversationExecution(toolCtx, input.request)
	cancel()
	return conversationToolExecutionOutput{result: result}, nil
}

type conversationToolResultReadAdapter struct {
	service conversationToolResultReadDependencies
}

type conversationToolResultReadDependencies interface {
	conversationOptions() ConversationOptions
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	readConversationToolResult(context.Context, agentsdk.ConversationToolRequest) agentsdk.ConversationToolResult
}

func (adapter conversationToolResultReadAdapter) Authorizer() agentsdk.ConversationToolAuthorizer {
	return adapter.service.conversationOptions().ToolHost
}
func (conversationToolResultReadAdapter) ValidateReplay(context.Context, conversationToolExecutionInput, persistence.ConversationToolExecution) error {
	return nil
}
func (adapter conversationToolResultReadAdapter) Execute(ctx context.Context, input conversationToolExecutionInput) (conversationToolExecutionOutput, error) {
	toolCtx, cancel := adapter.service.externalCallContext(ctx, time.Duration(input.request.Definition.TimeoutMillis)*time.Millisecond)
	result := adapter.service.readConversationToolResult(toolCtx, input.request)
	cancel()
	return conversationToolExecutionOutput{result: result}, nil
}
