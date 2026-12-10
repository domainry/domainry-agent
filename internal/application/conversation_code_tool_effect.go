package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// executeConversationCodeToolEffect is the dynamic-dispatch boundary used by
// run_code. The product child row reserves deterministic dispatch identity,
// while this method gives the external invocation its own Kernel Effect
// attempt in the same Run Journal as the parent Code Effect.
func (s *conversationToolUseCases) executeConversationCodeToolEffect(
	ctx context.Context,
	claim persistence.ConversationClaim,
	step persistence.ConversationExecutionStep,
	call agentsdk.ConversationToolCall,
	parentCallID string,
	dispatchIndex int,
	idempotencyKey string,
) (agentsdk.ConversationToolResult, error) {
	session, ok := conversationKernelSession(ctx)
	if !ok || s == nil || s.effectRuntime == nil || s.effectRegistry == nil || s.toolEffectAdapters == nil {
		return agentsdk.ConversationToolResult{}, conversationFailure("unavailable", "tool_effect_unavailable")
	}
	if parentCallID == "" || dispatchIndex < 0 || idempotencyKey == "" {
		return agentsdk.ConversationToolResult{}, conversationFailure("conflict", "code_dispatch_invalid")
	}
	if err := s.authorizeConversationClaim(ctx, claim, "tool"); err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("authorize nested Conversation Tool claim: %w", err)
	}
	_, current, err := s.executionCatalogForRun(ctx, claim)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("load nested Conversation Tool catalog: %w", err)
	}
	compiled, exists := current[call.Name]
	if !exists {
		return agentsdk.ConversationToolResult{}, conversationFailure("forbidden", "tool_access_denied")
	}
	var frozen agentsdk.ConversationToolDefinition
	for _, definition := range step.Input.Tools {
		if definition.Key == call.Name {
			frozen = definition
			break
		}
	}
	if !sameConversationToolDefinition(compiled.definition, frozen) || conversationToolUsesDedicatedProtocol(s.toolProtocols, frozen) || call.Name == agentsdk.ConversationCodeToolKey {
		return agentsdk.ConversationToolResult{}, errors.Join(conversationFailure("conflict", "tool_changed"), fmt.Errorf("nested Tool %q does not match an ordinary frozen Effect definition", call.Name))
	}
	if argumentErr := compiled.validateInput([]byte(call.Arguments), s.options.MaxArgumentBytes); argumentErr != nil {
		return s.rejectConversationToolArguments(ctx, claim, step, call, frozen, argumentErr)
	}
	request := agentsdk.ConversationToolRequest{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
		Step: step.Number, Call: call, Definition: frozen,
	}
	if validator := s.options.ToolArgumentValidator; validator != nil {
		validationCtx, cancel := s.externalCallContext(ctx, min(5*time.Second, time.Duration(frozen.TimeoutMillis)*time.Millisecond))
		validationErr := validator.ValidateConversationToolArguments(validationCtx, request)
		if contextErr := validationCtx.Err(); contextErr != nil && ctx.Err() == nil {
			validationErr = errors.Join(validationErr, contextErr)
		}
		cancel()
		if validationErr != nil {
			return s.rejectConversationToolArguments(ctx, claim, step, call, frozen, validationErr)
		}
	}
	interaction, _, err := s.toolInteraction(ctx, claim, step.Number, call, frozen, "confirmation")
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("load nested Conversation Tool confirmation: %w", err)
	}
	if receipt := confirmationReceipt(interaction.Interaction, claim.Authority); receipt != nil {
		request.Confirmation, request.ConfirmationID = receipt, receipt.ID
	}
	request.SourceAttachments, err = s.conversationToolSourceAttachments(ctx, claim, step.Input.Messages)
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	if err = s.dispatchConversationToolBeforeLifecycle(ctx, claim, step, call, frozen); err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("dispatch nested Conversation Tool %q before lifecycle: %w", call.Name, err)
	}

	attempts, err := indexConversationToolEffectAttempts(session.State(), claim.Run.Attempt, []agentsdk.ConversationToolRequest{request})
	if err != nil {
		return agentsdk.ConversationToolResult{}, err
	}
	attempt := attempts[call.ID]
	if attempt.found && attempt.snapshot.State() != harness.EffectStatePrepared && attempt.snapshot.State() != harness.EffectStateExecuting && attempt.snapshot.State() != harness.EffectStateUncertain &&
		!(attempt.snapshot.State() == harness.EffectStateFailed && attempt.snapshot.Failure() != nil && attempt.snapshot.Failure().Class() == harness.FailureClassRetryable && attempt.snapshot.AttemptNumber() < session.State().AttemptNumber()) {
		return s.replayConversationCodeToolEffect(ctx, claim, step, call, parentCallID, dispatchIndex)
	}
	attemptNumber := uint32(1)
	if attempt.found {
		attemptNumber = attempt.number
		if attempt.snapshot.State() == harness.EffectStateFailed && attempt.snapshot.Failure() != nil && attempt.snapshot.Failure().Class() == harness.FailureClassRetryable && attempt.snapshot.AttemptNumber() < session.State().AttemptNumber() {
			attemptNumber++
		}
	}
	effectID := harness.EffectID("tool_" + mustConversationDigest([]any{claim.Run.ID, step.Number, call.ID, attemptNumber}))
	adapter, err := s.toolEffectAdapters.Resolve(call.Name)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("resolve nested Conversation Tool Effect adapter: %w", err)
	}
	effect, err := adapter.Compile(effectID, idempotencyKey, request)
	if err == nil {
		operation, operationErr := harness.NewEffectOperation(harness.EffectOperationSpec{
			Scope: conversationToolEffectOperationScope, Kind: request.Definition.Effect,
			RunAttempt: uint32(claim.Run.Attempt), Step: int32(step.Number), Attempt: attemptNumber,
		})
		if operationErr != nil {
			err = operationErr
		} else {
			effect.Operation = &operation
		}
	}
	if err == nil {
		expected := request
		expected.IdempotencyKey = idempotencyKey
		effect, err = recoverConversationToolEffectRequest(session.State(), effect, expected, adapter)
	}
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("compile nested Conversation Tool Effect %q: %w", call.ID, err)
	}
	resolutions, err := s.effectRegistry.ResolveBatch([]harness.EffectRequest{effect})
	if err != nil || len(resolutions) != 1 || resolutions[0].Err != nil {
		return agentsdk.ConversationToolResult{}, errors.Join(fmt.Errorf("resolve nested Conversation Tool Effect %q", call.ID), err, resolutionError(resolutions))
	}
	compiler := conversationEffectProjectionCompiler{
		scope: enterpriseconversation.ToolProjectionScope{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID,
			LeaseOwner: claim.Owner, Fence: claim.Fence, Step: step.Number,
		},
		coordinates: map[harness.EffectID]conversationToolEffectCoordinate{
			effectID: {parentCallID: parentCallID, dispatchIndex: dispatchIndex},
		},
	}
	effectCtx := withConversationKernelSession(withConversationEffectClaim(ctx, claim), session)
	run, runErr := s.effectRuntime.RunBatch(effectCtx, session, []harness.EffectRequest{effect}, execution.EffectDecisionParticipants{Compiler: compiler})
	if runErr != nil {
		switch {
		case errors.Is(runErr, execution.ErrEffectPreparationFailed) && errors.Is(runErr, enterpriseconversation.ErrToolEffectConfirmationRequired):
			return agentsdk.ConversationToolResult{}, s.waitConversation(ctx, session, claim, persistence.ConversationWait{
				Step: step.Number, CallID: call.ID, Kind: "confirmation", Question: "请确认是否执行此操作；执行参数如下。",
			})
		case errors.Is(runErr, execution.ErrEffectExecutionFailed) && session.State().Status() == harness.RunStateWaiting && session.State().Wait() == harness.WaitStateReconciliation:
			s.signalConversationFollowUps()
			return agentsdk.ConversationToolResult{}, errConversationWaiting
		case errors.Is(runErr, execution.ErrEffectExecutionFailed) && len(run.Settlements()) == 1:
			// The parent Code Effect is still executing, so a Run-level retry
			// Decision would violate the Kernel's unsettled-Effect invariant. The
			// child failure is already a durable Tool receipt and is returned to the
			// sandbox as data; uncertain writes took the reconciliation branch above.
			result, replayErr := s.replayConversationCodeToolEffect(ctx, claim, step, call, parentCallID, dispatchIndex)
			if replayErr != nil {
				return agentsdk.ConversationToolResult{}, errors.Join(runErr, replayErr)
			}
			if controlErr := conversationToolEffectControlError(result); controlErr != nil {
				return agentsdk.ConversationToolResult{}, controlErr
			}
			return result, nil
		case errors.Is(runErr, execution.ErrEffectAlreadySettled):
			return s.replayConversationCodeToolEffect(ctx, claim, step, call, parentCallID, dispatchIndex)
		case errors.Is(runErr, enterpriseconversation.ErrToolEffectAuthorizationDenied):
			return agentsdk.ConversationToolResult{}, errors.Join(conversationFailure("forbidden", "tool_access_denied"), runErr)
		default:
			return agentsdk.ConversationToolResult{}, runErr
		}
	}
	outcomes := run.ExecutionOutcomes()
	if len(outcomes) != 1 || outcomes[0].Err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("nested Conversation Tool Effect %q returned an invalid outcome collection", call.ID)
	}
	result, err := adapter.DecodeResult(outcomes[0].Result)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("decode nested Conversation Tool Effect %q: %w", call.ID, err)
	}
	if controlErr := conversationToolEffectControlError(result); controlErr != nil {
		return agentsdk.ConversationToolResult{}, controlErr
	}
	s.dispatchConversationToolResultLifecycle(ctx, claim, step, call, frozen, result)
	return result, nil
}

func resolutionError(resolutions []harnessports.EffectResolution) error {
	if len(resolutions) != 1 {
		return execution.ErrEffectBatchUnsupported
	}
	return resolutions[0].Err
}

func (s *conversationToolUseCases) replayConversationCodeToolEffect(
	ctx context.Context,
	claim persistence.ConversationClaim,
	step persistence.ConversationExecutionStep,
	call agentsdk.ConversationToolCall,
	parentCallID string,
	dispatchIndex int,
) (agentsdk.ConversationToolResult, error) {
	repository := s.conversationUseCaseState.repositoryCapabilities().execution.code
	if repository == nil {
		return agentsdk.ConversationToolResult{}, conversationFailure("unavailable", "execution_persistence_unavailable")
	}
	records, err := repository.ExecutionSubtools(ctx, claim, step.Number, parentCallID)
	if err != nil {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("read settled nested Conversation Tool Effect collection: %w", err)
	}
	for _, record := range records {
		if record.Call.ID != call.ID {
			continue
		}
		callEqual := mustConversationDigest(record.Call) == mustConversationDigest(call)
		if !callEqual || record.ParentCallID != parentCallID || record.DispatchIndex != dispatchIndex || record.Result == nil || record.State != "completed" {
			return agentsdk.ConversationToolResult{}, conversationFailure("conflict", "tool_result_invalid")
		}
		result := *record.Result
		s.dispatchConversationToolResultLifecycle(ctx, claim, step, call, record.Definition, result)
		return result, nil
	}
	return agentsdk.ConversationToolResult{}, conversationFailure("not_found", "tool_call_not_found")
}
