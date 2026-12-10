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
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
)

type conversationCodeEffectHost struct {
	service conversationCodeEffectDependencies
}

type conversationCodeEffectDependencies interface {
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	conversationOptions() ConversationOptions
	conversationRepository() persistence.ConversationRepository
	executeConversationCode(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall) (agentsdk.ConversationToolResult, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	repositoryCapabilities() *conversationRepositoryPorts
}

type conversationEffectClaimContextKey struct{}
type conversationKernelSessionContextKey struct{}

func withConversationEffectClaim(ctx context.Context, claim persistence.ConversationClaim) context.Context {
	return context.WithValue(ctx, conversationEffectClaimContextKey{}, claim)
}

func conversationEffectClaim(ctx context.Context) (persistence.ConversationClaim, bool) {
	claim, ok := ctx.Value(conversationEffectClaimContextKey{}).(persistence.ConversationClaim)
	return claim, ok
}

func withConversationKernelSession(ctx context.Context, session *execution.RunSession) context.Context {
	return context.WithValue(ctx, conversationKernelSessionContextKey{}, session)
}

func conversationKernelSession(ctx context.Context) (*execution.RunSession, bool) {
	session, ok := ctx.Value(conversationKernelSessionContextKey{}).(*execution.RunSession)
	return session, ok && session != nil
}

func (host conversationCodeEffectHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{agentsdk.ConversationCodeTool()}, nil
}

func (host conversationCodeEffectHost) AuthorizeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	if host.service == nil || host.service.conversationOptions().PersonalAuthorizer == nil {
		return agentsdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "code_runtime_unavailable")
	}
	claim, ok := conversationEffectClaim(ctx)
	if !ok || claim.Run.ID != request.RunID || claim.Run.ConversationID != request.ConversationID || claim.Authority != request.Authority {
		return agentsdk.ConversationToolAuthorization{}, conversationFailure("conflict", "run_changed")
	}
	request.LeaseOwner, request.Fence = claim.Owner, claim.Fence
	return host.service.authorizeConversationTool(ctx, host.service.conversationOptions().PersonalAuthorizer, request)
}

func (host conversationCodeEffectHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.execute(ctx, request)
}

func (host conversationCodeEffectHost) ReconcileConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	return host.execute(ctx, request)
}

func (host conversationCodeEffectHost) execute(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	service := host.service
	if service == nil || service.conversationRepository() == nil || service.conversationOptions().CodeRuntime == nil || !sameConversationToolDefinition(request.Definition, agentsdk.ConversationCodeTool()) {
		return agentsdk.ConversationToolResult{}, conversationFailure("unavailable", "code_runtime_unavailable")
	}
	claim, ok := conversationEffectClaim(ctx)
	if !ok || claim.Run.ID != request.RunID || claim.Run.ConversationID != request.ConversationID || claim.Authority != request.Authority {
		return agentsdk.ConversationToolResult{}, conversationFailure("conflict", "run_changed")
	}
	repository := service.repositoryCapabilities().execution.execution
	if repository == nil {
		return agentsdk.ConversationToolResult{}, conversationFailure("unavailable", "code_runtime_unavailable")
	}
	step, found, err := repository.ExecutionStep(ctx, claim, request.Step, nil)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("load Code Effect step: %w", err)
	}
	if !found || step.Result == nil {
		return agentsdk.ConversationToolResult{}, conversationFailure("conflict", "tool_result_invalid")
	}
	matched := false
	for _, call := range step.Result.Message.ToolCalls {
		if call.ID == request.Call.ID && mustConversationDigest(call) == mustConversationDigest(request.Call) {
			matched = true
			break
		}
	}
	if !matched {
		return agentsdk.ConversationToolResult{}, conversationFailure("conflict", "tool_result_invalid")
	}
	callCtx, cancel := service.externalCallContext(ctx, time.Duration(request.Definition.TimeoutMillis)*time.Millisecond)
	result, err := service.executeConversationCode(callCtx, claim, step, request.Call)
	timedOut := errors.Is(callCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	cancel()
	if timedOut {
		return personalToolFailure("tool_timeout"), nil
	}
	if err != nil && errors.Is(err, errConversationWaiting) {
		return agentsdk.ConversationToolResult{}, enterpriseconversation.DeferCodeEffect(err)
	}
	return result, err
}

type conversationCodeInput struct {
	Language string `json:"language"`
	Source   string `json:"source"`
}

func conversationCodeCallID(runID, parentCallID string, index int) string {
	digest := mustConversationDigest([]any{"code-dispatch-v1", runID, parentCallID, index})
	return "code_" + digest[:48]
}

func (s *conversationToolUseCases) executeConversationCode(ctx context.Context, claim persistence.ConversationClaim, step persistence.ConversationExecutionStep, parent agentsdk.ConversationToolCall) (agentsdk.ConversationToolResult, error) {
	if s.options.CodeRuntime == nil {
		return agentsdk.ConversationToolResult{}, conversationFailure("unavailable", "code_runtime_unavailable")
	}
	var input conversationCodeInput
	if json.Unmarshal([]byte(parent.Arguments), &input) != nil || input.Language != agentsdk.ConversationCodeLanguageLua || strings.TrimSpace(input.Source) == "" {
		return personalToolFailure("code_input_invalid"), nil
	}
	definitions := make([]agentsdk.ConversationToolDefinition, 0, len(step.Input.Tools))
	byName := make(map[string]agentsdk.ConversationToolDefinition, len(step.Input.Tools))
	for _, definition := range step.Input.Tools {
		if definition.Key == agentsdk.ConversationCodeToolKey {
			continue
		}
		definitions = append(definitions, definition)
		byName[definition.Key] = definition
	}
	expectedIndex := 0
	repository := s.conversationUseCaseState.repositoryCapabilities().execution.code
	dispatch := func(dispatchCtx context.Context, dispatched agentsdk.ConversationCodeDispatch) (agentsdk.ConversationToolResult, error) {
		if err := dispatchCtx.Err(); err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		if dispatched.Index != expectedIndex || dispatched.Index < 0 || dispatched.Index >= step.Input.MaxToolCalls || len(dispatched.Arguments) > step.Input.MaxArgumentBytes || !json.Valid(dispatched.Arguments) {
			return agentsdk.ConversationToolResult{}, &agentsdk.ConversationCodeFailure{Code: "code_dispatch_invalid"}
		}
		definition, exists := byName[dispatched.Name]
		if !exists || dispatched.Name == agentsdk.ConversationCodeToolKey {
			return agentsdk.ConversationToolResult{}, &agentsdk.ConversationCodeFailure{Code: "code_tool_unavailable"}
		}
		call := agentsdk.ConversationToolCall{ID: conversationCodeCallID(claim.Run.ID, parent.ID, dispatched.Index), Name: dispatched.Name, Arguments: string(dispatched.Arguments)}
		record, _, err := repository.PrepareExecutionSubtool(dispatchCtx, claim, step.Number, parent.ID, dispatched.Index, call, definition, step.Input.MaxToolCalls)
		if err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		expectedIndex++
		return s.executeConversationCodeToolEffect(dispatchCtx, claim, step, call, parent.ID, dispatched.Index, record.IdempotencyKey)
	}
	codeResult, err := s.options.CodeRuntime.ExecuteConversationCode(ctx, agentsdk.ConversationCodeExecution{
		ProtocolVersion: agentsdk.ConversationCodeProtocolVersion,
		Language:        input.Language, Source: input.Source, Tools: definitions,
		MaxDispatches: step.Input.MaxToolCalls, MaxOutputBytes: 48 * 1024, MaxLogBytes: 8 * 1024,
	}, dispatch)
	if err != nil {
		if ctx.Err() != nil {
			return agentsdk.ConversationToolResult{}, ctx.Err()
		}
		var failure *agentsdk.ConversationCodeFailure
		if errors.As(err, &failure) {
			code := failure.Code
			if !strings.HasPrefix(code, "code_") {
				code = "code_runtime_failed"
			}
			return personalToolFailure(code), nil
		}
		// Dispatcher errors include durable waits for user confirmation and
		// reconciliation. Preserve the exact error so the outer receipt stays
		// started and the existing run state can resume deterministically.
		return agentsdk.ConversationToolResult{}, err
	}
	if codeResult.Language != input.Language || codeResult.Dispatches != expectedIndex || len(codeResult.Value) == 0 || !json.Valid(codeResult.Value) {
		return personalToolFailure("code_result_invalid"), nil
	}
	content, err := json.Marshal(codeResult)
	logBytes := 0
	for _, line := range codeResult.Logs {
		logBytes += len(line)
		if len(line) > 2048 {
			return personalToolFailure("code_result_invalid"), nil
		}
	}
	if err != nil || len(content) > agentsdk.ConversationCodeTool().MaxOutputBytes || len(codeResult.Logs) > 128 || logBytes > 8*1024 || codeResult.Dispatches > step.Input.MaxToolCalls {
		return personalToolFailure("code_result_invalid"), nil
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: content}, nil
}

func validateConversationCodeReceipt(parent persistence.ConversationToolExecution, children []persistence.ConversationToolExecution) error {
	if parent.Result == nil || parent.Result.Status != "completed" {
		return nil
	}
	var recorded agentsdk.ConversationCodeResult
	if json.Unmarshal(parent.Result.Content, &recorded) != nil || recorded.Dispatches < 0 {
		return conversationFailure("conflict", "tool_result_invalid")
	}
	if len(children) != recorded.Dispatches {
		return conversationFailure("conflict", "tool_result_invalid")
	}
	for index, child := range children {
		if child.ParentCallID != parent.Call.ID || child.Step != parent.Step || child.DispatchIndex != index || child.State != "completed" || child.Result == nil {
			return conversationFailure("conflict", "tool_result_invalid")
		}
	}
	return nil
}
