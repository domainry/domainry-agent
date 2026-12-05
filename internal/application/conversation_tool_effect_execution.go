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

type conversationToolConfirmationBatchReader interface {
	ConversationToolConfirmations(context.Context, persistence.ConversationClaim, int, []string) ([]*agentsdk.ConversationConfirmation, []error, error)
}

const conversationToolEffectOperationScope = "conversation.tool"

type conversationToolEffectAttempt struct {
	snapshot harness.EffectSnapshot
	number   uint32
	found    bool
}

func indexConversationToolEffectAttempts(state harness.State, runAttempt int, requests []agentsdk.ConversationToolRequest) (map[string]conversationToolEffectAttempt, error) {
	if runAttempt < 1 || len(requests) == 0 {
		return nil, fmt.Errorf("Conversation Tool Effect attempt index input is invalid")
	}
	callIDs := make(map[string]struct{}, len(requests))
	handlerKeys := make(map[string]struct{}, len(requests))
	for _, request := range requests {
		callIDs[request.Call.ID] = struct{}{}
		handlerKeys[enterpriseconversation.ToolEffectHandlerKey(request.Call.Name)] = struct{}{}
	}
	indexed := make(map[string]conversationToolEffectAttempt, len(requests))
	for _, effect := range state.Effects() {
		committed := effect.Request()
		if effect.Kind() != harness.EffectKindTool {
			continue
		}
		if _, relevantHandler := handlerKeys[committed.HandlerKey]; !relevantHandler {
			continue
		}
		request, err := enterpriseconversation.DecodeToolEffectRequest(committed)
		if err != nil {
			return nil, fmt.Errorf("decode committed Conversation Tool Effect %q: %w", effect.ID(), err)
		}
		if request.RunID != requests[0].RunID || request.Step != requests[0].Step {
			continue
		}
		if _, relevantCall := callIDs[request.Call.ID]; !relevantCall {
			continue
		}
		number := uint32(1)
		if operation := committed.Operation; operation != nil {
			// Product Run attempts advance when an Interaction is resumed. Effects
			// already settled before that confirmation remain valid history for the
			// same frozen model step; only a future attempt or a changed coordinate
			// is corrupt. Requiring equality here made the second confirmation treat
			// the first call's legitimate receipt as operation drift.
			if operation.Scope() != conversationToolEffectOperationScope || operation.Kind() != request.Definition.Effect || operation.RunAttempt() < 1 || int(operation.RunAttempt()) > runAttempt || int(operation.Step()) != request.Step {
				return nil, fmt.Errorf("Conversation Tool Effect %q operation coordinate drift", effect.ID())
			}
			number = operation.Attempt()
		}
		previous := indexed[request.Call.ID]
		if previous.found && previous.number == number {
			return nil, fmt.Errorf("duplicate Conversation Tool Effect attempt %d for call %q", number, request.Call.ID)
		}
		if !previous.found || number > previous.number {
			indexed[request.Call.ID] = conversationToolEffectAttempt{snapshot: effect, number: number, found: true}
		}
	}
	return indexed, nil
}

// executeConversationToolEffectBatch executes the complete collection emitted
// by one model step. The Dispatcher groups it by immutable Handler identity, so
// mixed Tool kinds do not force the application loop to know concrete names.
// handled=false is reserved for Interaction Protocol calls; normal Effects
// never fall back to an N-times single-item external pipeline.
func (s *conversationToolUseCases) executeConversationToolEffectBatch(ctx context.Context, session *execution.RunSession, claim persistence.ConversationClaim, step persistence.ConversationExecutionStep, calls []agentsdk.ConversationToolCall) ([]agentsdk.ConversationToolResult, bool, error) {
	if s == nil || len(calls) == 0 {
		return nil, true, fmt.Errorf("Conversation Tool Effect collection is empty")
	}
	// Interaction tools are control-plane waits, not ordinary external Effects.
	// A wait is exclusive: mixing it with an external Effect would otherwise
	// make execution order and recovery depend on a product Tool name.
	if s.interactionRegistry != nil {
		interactionCount := 0
		for _, call := range calls {
			if _, interaction := s.interactionRegistry.ResolveTool(call.Name); interaction {
				interactionCount++
			}
		}
		if interactionCount > 0 {
			if interactionCount != len(calls) || len(calls) != 1 {
				return nil, true, conversationFailure("bad_request", "interaction_mixed_with_tools")
			}
			return nil, false, nil
		}
	}
	dedicatedCount := 0
	codeCount := 0
	for _, call := range calls {
		definition, exists := s.registeredTools.byKey[call.Name]
		if exists && s.toolProtocols.DedicatedKey(definition.Key) {
			dedicatedCount++
		}
		if exists && definition.Key == agentsdk.ConversationCodeToolKey && sameConversationToolDefinition(definition, agentsdk.ConversationCodeTool()) {
			codeCount++
		}
	}
	if dedicatedCount > 0 {
		if dedicatedCount == 1 && len(calls) == 1 {
			return nil, false, nil
		}
		return nil, true, fmt.Errorf("dedicated Conversation Tool protocol cannot share an Effect collection: %w", execution.ErrEffectBatchUnsupported)
	}
	if codeCount > 0 && (codeCount != 1 || len(calls) != 1) {
		// A Code Effect may discover a confirmation or reconciliation wait after
		// sibling execution has started. Keeping it exclusive prevents an atomic
		// top-level collection from having completed siblings while the Code
		// continuation must deliberately remain executing.
		return nil, true, conversationFailure("bad_request", "code_effect_must_be_exclusive")
	}
	if session == nil || s.effectRuntime == nil || s.effectRegistry == nil || s.toolEffectAdapters == nil {
		return nil, true, conversationFailure("unavailable", "tool_effect_unavailable")
	}
	if err := s.authorizeConversationClaim(ctx, claim, "tool"); err != nil {
		return nil, true, err
	}
	_, current, err := s.executionCatalogForRun(ctx, claim)
	if err != nil {
		return nil, true, err
	}
	frozenByKey := make(map[string]agentsdk.ConversationToolDefinition, len(step.Input.Tools))
	for _, definition := range step.Input.Tools {
		frozenByKey[definition.Key] = definition
	}
	requests := make([]agentsdk.ConversationToolRequest, len(calls))
	definitions := make([]agentsdk.ConversationToolDefinition, len(calls))
	contractErrors := make([]error, len(calls))
	for index, call := range calls {
		compiled, exists := current[call.Name]
		if !exists {
			return nil, true, conversationFailure("forbidden", "tool_access_denied")
		}
		frozen, exists := frozenByKey[call.Name]
		if !exists || !sameConversationToolDefinition(compiled.definition, frozen) {
			return nil, true, conversationFailure("conflict", "tool_changed")
		}
		definitions[index] = frozen
		contractErrors[index] = compiled.validateInput([]byte(call.Arguments), s.options.MaxArgumentBytes)
		requests[index] = agentsdk.ConversationToolRequest{
			Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: step.Number,
			Call: call, Definition: frozen,
		}
	}
	// Restore an approved list as one read. A multi-item collection must never
	// loop over the single Interaction repository port.
	confirmationReader := s.repositoryCapabilities().execution.toolConfirmations
	hasConfirmationBatch := confirmationReader != nil
	if hasConfirmationBatch {
		callIDs := make([]string, len(calls))
		for index := range calls {
			callIDs[index] = calls[index].ID
		}
		receipts, itemErrors, readErr := confirmationReader.ConversationToolConfirmations(ctx, claim, step.Number, callIDs)
		if readErr != nil {
			return nil, true, readErr
		}
		if len(receipts) != len(requests) || len(itemErrors) != 0 && len(itemErrors) != len(requests) {
			return nil, true, execution.ErrEffectBatchUnsupported
		}
		for index, receipt := range receipts {
			if len(itemErrors) != 0 && itemErrors[index] != nil {
				return nil, true, itemErrors[index]
			}
			if receipt != nil {
				requests[index].Confirmation, requests[index].ConfirmationID = receipt, receipt.ID
			}
		}
	} else if len(requests) == 1 {
		record, found, interactionErr := s.toolInteraction(ctx, claim, step.Number, calls[0], definitions[0], "confirmation")
		if interactionErr != nil {
			return nil, true, interactionErr
		}
		if found {
			receipt := confirmationReceipt(record.Interaction, claim.Authority)
			if receipt != nil {
				requests[0].Confirmation, requests[0].ConfirmationID = receipt, receipt.ID
			}
		}
	}
	rejectedIndexes := make([]int, 0)
	rejectedCalls := make([]agentsdk.ConversationToolCall, 0)
	rejectedDefinitions := make([]agentsdk.ConversationToolDefinition, 0)
	rejectionErrors := make([]error, 0)
	for index, contractErr := range contractErrors {
		if contractErr == nil {
			continue
		}
		rejectedIndexes = append(rejectedIndexes, index)
		rejectedCalls = append(rejectedCalls, calls[index])
		rejectedDefinitions = append(rejectedDefinitions, definitions[index])
		rejectionErrors = append(rejectionErrors, fmt.Errorf("Tool call %q: %w", calls[index].ID, contractErr))
	}
	if validator := s.options.ToolArgumentValidator; validator != nil {
		if len(requests) == 1 && len(rejectedIndexes) == 0 {
			if err = validator.ValidateConversationToolArguments(ctx, requests[0]); err != nil {
				results, rejectErr := s.rejectConversationToolArgumentsBatch(ctx, claim, step, calls, definitions, []error{err})
				return results, true, rejectErr
			}
		} else {
			batchValidator, ok := validator.(ConversationToolArgumentBatchValidator)
			if !ok {
				return nil, true, execution.ErrEffectBatchUnsupported
			}
			validationRequests := make([]agentsdk.ConversationToolRequest, 0, len(requests)-len(rejectedIndexes))
			validationIndexes := make([]int, 0, len(requests)-len(rejectedIndexes))
			alreadyRejected := make(map[int]struct{}, len(rejectedIndexes))
			for _, rejectedIndex := range rejectedIndexes {
				alreadyRejected[rejectedIndex] = struct{}{}
			}
			for index, request := range requests {
				if _, rejected := alreadyRejected[index]; rejected {
					continue
				}
				validationRequests = append(validationRequests, request)
				validationIndexes = append(validationIndexes, index)
			}
			itemErrors, validationErr := batchValidator.ValidateConversationToolArgumentsBatch(ctx, validationRequests)
			if validationErr != nil {
				return nil, true, fmt.Errorf("validate Conversation Tool argument batch: %w", validationErr)
			}
			if len(itemErrors) != len(validationRequests) {
				return nil, true, fmt.Errorf("Conversation Tool argument validation returned %d items for %d requests", len(itemErrors), len(validationRequests))
			}
			for localIndex, itemErr := range itemErrors {
				if itemErr != nil {
					index := validationIndexes[localIndex]
					rejectedIndexes = append(rejectedIndexes, index)
					rejectedCalls = append(rejectedCalls, requests[index].Call)
					rejectedDefinitions = append(rejectedDefinitions, definitions[index])
					rejectionErrors = append(rejectionErrors, fmt.Errorf("Tool call %q: %w", requests[index].Call.ID, itemErr))
				}
			}
		}
	}
	executableRequests := make([]agentsdk.ConversationToolRequest, 0, len(requests)-len(rejectedIndexes))
	executableIndexes := make([]int, 0, len(requests)-len(rejectedIndexes))
	rejected := make(map[int]bool, len(rejectedIndexes))
	for _, index := range rejectedIndexes {
		rejected[index] = true
	}
	for index, request := range requests {
		if rejected[index] {
			continue
		}
		executableRequests = append(executableRequests, request)
		executableIndexes = append(executableIndexes, index)
	}
	results := make([]agentsdk.ConversationToolResult, len(calls))
	if len(executableRequests) == 0 {
		rejections, rejectErr := s.rejectConversationToolArgumentsBatch(ctx, claim, step, rejectedCalls, rejectedDefinitions, rejectionErrors)
		if rejectErr != nil {
			return nil, true, rejectErr
		}
		for index, result := range rejections {
			results[rejectedIndexes[index]] = result
		}
		return results, true, nil
	}
	for index, request := range executableRequests {
		callIndex := executableIndexes[index]
		if err = s.dispatchConversationToolBeforeLifecycle(ctx, claim, step, request.Call, definitions[callIndex]); err != nil {
			return nil, true, fmt.Errorf("dispatch Conversation Tool %q before lifecycle: %w", request.Call.Name, err)
		}
	}
	// A prior confirmation may have allowed only a leading subset of this model
	// collection. Those Effects are atomically settled already and must not be
	// mixed back into a new Runtime collection with calls that never started.
	// Resolve the settled subset with one repository read, then execute only the
	// remaining collection.
	attemptsByCallID, err := indexConversationToolEffectAttempts(session.State(), claim.Run.Attempt, executableRequests)
	if err != nil {
		return nil, true, err
	}
	settledRequests := make([]agentsdk.ConversationToolRequest, 0)
	settledIndexes := make([]int, 0)
	pendingRequests := make([]agentsdk.ConversationToolRequest, 0, len(executableRequests))
	pendingIndexes := make([]int, 0, len(executableRequests))
	pendingAttempts := make([]conversationToolEffectAttempt, 0, len(executableRequests))
	for index, request := range executableRequests {
		attempt := attemptsByCallID[request.Call.ID]
		switch {
		case !attempt.found:
			pendingRequests = append(pendingRequests, request)
			pendingIndexes = append(pendingIndexes, executableIndexes[index])
			pendingAttempts = append(pendingAttempts, attempt)
		case attempt.snapshot.State() == harness.EffectStateFailed && attempt.snapshot.Failure() != nil && attempt.snapshot.Failure().Class() == harness.FailureClassRetryable && attempt.snapshot.AttemptNumber() < session.State().AttemptNumber():
			pendingRequests = append(pendingRequests, request)
			pendingIndexes = append(pendingIndexes, executableIndexes[index])
			pendingAttempts = append(pendingAttempts, attempt)
		case attempt.snapshot.State() == harness.EffectStatePrepared || attempt.snapshot.State() == harness.EffectStateExecuting || attempt.snapshot.State() == harness.EffectStateUncertain:
			pendingRequests = append(pendingRequests, request)
			pendingIndexes = append(pendingIndexes, executableIndexes[index])
			pendingAttempts = append(pendingAttempts, attempt)
		default:
			settledRequests = append(settledRequests, request)
			settledIndexes = append(settledIndexes, executableIndexes[index])
		}
	}
	if len(settledRequests) > 0 {
		replayed, replayErr := s.replayConversationToolEffectBatch(ctx, claim, step, settledRequests)
		if replayErr != nil {
			return nil, true, replayErr
		}
		for index, result := range replayed {
			results[settledIndexes[index]] = result
		}
	}
	executableRequests, executableIndexes = pendingRequests, pendingIndexes
	toolAttempts := pendingAttempts
	if len(executableRequests) == 0 {
		return results, true, nil
	}
	attachments, err := s.conversationToolSourceAttachments(ctx, claim, step.Input.Messages)
	if err != nil {
		return nil, true, err
	}
	for index := range executableRequests {
		executableRequests[index].SourceAttachments = append([]agentsdk.ConversationSourceAttachment(nil), attachments...)
	}
	effects := make([]harness.EffectRequest, len(executableRequests))
	adapters := make([]enterpriseconversation.ToolEffectAdapter, len(executableRequests))
	for index, request := range executableRequests {
		attemptNumber := uint32(1)
		if toolAttempts[index].found {
			attemptNumber = toolAttempts[index].number
			if toolAttempts[index].snapshot.State() == harness.EffectStateFailed && toolAttempts[index].snapshot.Failure() != nil && toolAttempts[index].snapshot.Failure().Class() == harness.FailureClassRetryable && toolAttempts[index].snapshot.AttemptNumber() < session.State().AttemptNumber() {
				attemptNumber++
			}
		}
		effectID := harness.EffectID("tool_" + mustConversationDigest([]any{claim.Run.ID, step.Number, request.Call.ID, attemptNumber}))
		idempotencyKey := "conversation-tool:" + mustConversationDigest([]any{claim.Run.ID, step.Number, request.Call.ID})
		adapters[index], err = s.toolEffectAdapters.Resolve(request.Call.Name)
		if err == nil {
			effects[index], err = adapters[index].Compile(effectID, idempotencyKey, request)
		}
		if err == nil {
			operation, operationErr := harness.NewEffectOperation(harness.EffectOperationSpec{
				Scope: conversationToolEffectOperationScope, Kind: request.Definition.Effect,
				RunAttempt: uint32(claim.Run.Attempt), Step: int32(step.Number), Attempt: attemptNumber,
			})
			if operationErr != nil {
				err = operationErr
			} else {
				effects[index].Operation = &operation
			}
		}
		if err == nil {
			expected := request
			expected.IdempotencyKey = idempotencyKey
			effects[index], err = recoverConversationToolEffectRequest(session.State(), effects[index], expected, adapters[index])
		}
		if err != nil {
			return nil, true, fmt.Errorf("compile Conversation Tool Effect %q: %w", request.Call.ID, err)
		}
	}
	resolutions, resolveErr := s.effectRegistry.ResolveBatch(effects)
	if resolveErr != nil {
		return nil, true, fmt.Errorf("resolve Conversation Tool Effect capabilities: %w", resolveErr)
	}
	groupSizes := make(map[string]int, len(resolutions))
	for _, resolution := range resolutions {
		if errors.Is(resolution.Err, harnessports.ErrEffectHandlerNotFound) {
			return nil, true, fmt.Errorf("resolve Conversation Tool Effect %q: %w", resolution.Request.ID, resolution.Err)
		}
		if resolution.Err != nil {
			return nil, true, fmt.Errorf("resolve Conversation Tool Effect %q: %w", resolution.Request.ID, resolution.Err)
		}
		groupSizes[resolution.Request.HandlerKey+"\x00"+resolution.Request.HandlerVersion]++
	}
	for _, resolution := range resolutions {
		if groupSizes[resolution.Request.HandlerKey+"\x00"+resolution.Request.HandlerVersion] > 1 && (!resolution.Descriptor.SupportsBatchPrepare() || !resolution.Descriptor.SupportsBatchExecute()) {
			return nil, true, fmt.Errorf("Conversation Tool Effect %s@%s collection: %w", resolution.Request.HandlerKey, resolution.Request.HandlerVersion, execution.ErrEffectBatchUnsupported)
		}
	}
	if len(rejectedCalls) > 0 {
		rejections, rejectErr := s.rejectConversationToolArgumentsBatch(ctx, claim, step, rejectedCalls, rejectedDefinitions, rejectionErrors)
		if rejectErr != nil {
			return nil, true, rejectErr
		}
		for index, result := range rejections {
			results[rejectedIndexes[index]] = result
		}
	}
	compiler := conversationEffectProjectionCompiler{scope: enterpriseconversation.ToolProjectionScope{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, LeaseOwner: claim.Owner, Fence: claim.Fence, Step: step.Number,
	}}
	effectCtx := withConversationKernelSession(withConversationEffectClaim(ctx, claim), session)
	effectCtx, cancelEffect := s.externalCallContext(effectCtx, s.options.ExternalCallTimeout)
	run, err := s.effectRuntime.RunBatch(effectCtx, session, effects, execution.EffectDecisionParticipants{Compiler: compiler})
	cancelEffect()
	if err != nil {
		if errors.Is(err, execution.ErrEffectExecutionDeferred) {
			state := session.State()
			if state.Status() == harness.RunStateWaiting {
				return nil, true, errConversationWaiting
			}
			return nil, true, fmt.Errorf("Conversation Tool Effect deferred without a durable Run wait: %w", err)
		}
		if errors.Is(err, execution.ErrEffectExecutionFailed) && session.State().Status() == harness.RunStateWaiting && session.State().Wait() == harness.WaitStateReconciliation {
			s.signalConversationFollowUps()
			return nil, true, errConversationWaiting
		}
		if errors.Is(err, execution.ErrEffectExecutionFailed) && len(run.Settlements()) == len(executableRequests) {
			deferred, retryErr := scheduleConversationToolEffectRetry(ctx, session, claim, step.Number, run, resolutions)
			if retryErr != nil {
				return nil, true, errors.Join(err, retryErr)
			}
			if deferred != nil {
				return nil, true, deferred
			}
			// A settled Handler failure is a durable Tool receipt, not a failed
			// Agent control flow. Read the atomically projected collection once so
			// the model can handle failed results without re-entering any Handler.
			replayed, replayErr := s.replayConversationToolEffectBatch(ctx, claim, step, executableRequests)
			if replayErr != nil {
				return nil, true, errors.Join(err, fmt.Errorf("read settled failed Conversation Tool collection: %w", replayErr))
			}
			for index, result := range replayed {
				if controlErr := conversationToolEffectControlError(result); controlErr != nil {
					return nil, true, controlErr
				}
				callIndex := executableIndexes[index]
				results[callIndex] = result
				s.dispatchConversationToolResultLifecycle(ctx, claim, step, calls[callIndex], definitions[callIndex], result)
			}
			return results, true, nil
		}
		if errors.Is(err, execution.ErrEffectAlreadySettled) {
			replayed, replayErr := s.replayConversationToolEffectBatch(ctx, claim, step, executableRequests)
			if replayErr != nil {
				return nil, true, replayErr
			}
			for index, result := range replayed {
				if controlErr := conversationToolEffectControlError(result); controlErr != nil {
					return nil, true, controlErr
				}
				results[executableIndexes[index]] = result
			}
			return results, true, nil
		}
		if errors.Is(err, execution.ErrEffectBatchUnsupported) {
			return nil, true, fmt.Errorf("execute Conversation Tool Effect collection: %w", err)
		}
		if errors.Is(err, execution.ErrEffectPreparationFailed) && errors.Is(err, enterpriseconversation.ErrToolEffectConfirmationRequired) {
			preparation := run.PreparationOutcomes()
			confirmationCallIDs := make([]string, 0, len(preparation))
			confirmationCall := ""
			firstConfirmation := -1
			for index, outcome := range preparation {
				if !errors.Is(outcome.Err, enterpriseconversation.ErrToolEffectConfirmationRequired) {
					continue
				}
				if firstConfirmation < 0 {
					firstConfirmation = index
				}
				callID := executableRequests[index].Call.ID
				if confirmationCall == "" {
					confirmationCall = callID
				}
				confirmationCallIDs = append(confirmationCallIDs, callID)
			}
			if confirmationCall == "" {
				return nil, true, err
			}
			if firstConfirmation > 0 {
				approvedPrefix := make([]agentsdk.ConversationToolCall, firstConfirmation)
				for index := 0; index < firstConfirmation; index++ {
					if preparation[index].Err != nil || !preparation[index].Prepared.Valid() {
						return nil, true, err
					}
					approvedPrefix[index] = executableRequests[index].Call
				}
				_, handled, prefixErr := s.executeConversationToolEffectBatch(ctx, session, claim, step, approvedPrefix)
				if prefixErr != nil {
					return nil, true, fmt.Errorf("execute approved Conversation Tool prefix before confirmation %q: %w", confirmationCall, prefixErr)
				}
				if !handled {
					return nil, true, fmt.Errorf("execute approved Conversation Tool prefix: %w", execution.ErrEffectBatchUnsupported)
				}
			}
			if len(confirmationCallIDs) < 2 {
				confirmationCallIDs = nil
			}
			waitErr := s.waitConversation(ctx, session, claim, persistence.ConversationWait{
				Step: step.Number, CallID: confirmationCall, Kind: "confirmation",
				Question: "请确认是否执行此操作；执行参数如下。", OperationCallIDs: confirmationCallIDs,
			})
			if waitErr != nil {
				return nil, true, fmt.Errorf("wait for Conversation Tool confirmation %q: %w", confirmationCall, waitErr)
			}
			return nil, true, nil
		}
		if errors.Is(err, execution.ErrEffectPreparationFailed) && errors.Is(err, execution.ErrEffectBatchUnsupported) {
			return nil, true, fmt.Errorf("prepare Conversation Tool Effect collection: %w", err)
		}
		if errors.Is(err, enterpriseconversation.ErrToolEffectAuthorizationDenied) {
			return nil, true, errors.Join(conversationFailure("forbidden", "tool_access_denied"), err)
		}
		var coded *agentsdk.Error
		if errors.As(err, &coded) {
			return nil, true, err
		}
		return nil, true, err
	}
	outcomes := run.ExecutionOutcomes()
	if len(outcomes) != len(executableRequests) {
		return nil, true, fmt.Errorf("Conversation Tool Effect outcome count %d does not match executable calls %d", len(outcomes), len(executableRequests))
	}
	for index, outcome := range outcomes {
		if outcome.Err != nil {
			return nil, true, fmt.Errorf("Conversation Tool Effect %q failed after settlement: %w", outcome.EffectID, outcome.Err)
		}
		callIndex := executableIndexes[index]
		results[callIndex], err = adapters[index].DecodeResult(outcome.Result)
		if err != nil {
			return nil, true, fmt.Errorf("decode Conversation Tool Effect %q: %w", outcome.EffectID, err)
		}
		if controlErr := conversationToolEffectControlError(results[callIndex]); controlErr != nil {
			return nil, true, controlErr
		}
		s.dispatchConversationToolResultLifecycle(ctx, claim, step, calls[callIndex], definitions[callIndex], results[callIndex])
		if results[callIndex].Status == "uncertain" {
			return nil, true, s.waitConversation(ctx, session, claim, persistence.ConversationWait{Step: step.Number, CallID: calls[callIndex].ID, Kind: "reconciliation", Question: "外部操作的结果尚未确认。继续时将查询实际结果，已完成的操作不会重新执行。"})
		}
	}
	return results, true, nil
}

// A malformed host protocol is not a business Tool failure that the model may
// reason around. The Effect receipt is still settled for audit/recovery, but
// continuing would let a provider response bypass the frozen execution plan.
func conversationToolEffectControlError(result agentsdk.ConversationToolResult) error {
	if result.Status == "failed" && result.ErrorCode == "tool_progress_incomplete" {
		return conversationFailure("conflict", "tool_progress_incomplete")
	}
	return nil
}

// plannedToolEffectProgressEligible identifies the one ordinary Tool whose
// durable Run Plan status is projected around the Effect collection. It does
// not decide execution eligibility: all ordinary reads/writes, including
// progress-reporting Tools, must already use the Effect protocol.
func (s *conversationToolUseCases) plannedToolEffectProgressEligible(step persistence.ConversationExecutionStep, calls []agentsdk.ConversationToolCall) bool {
	if s == nil || len(calls) != 1 {
		return false
	}
	call := calls[0]
	if s.interactionRegistry != nil {
		if _, interaction := s.interactionRegistry.ResolveTool(call.Name); interaction {
			return false
		}
	}
	for _, definition := range step.Input.Tools {
		if definition.Key != call.Name {
			continue
		}
		return !conversationToolUsesDedicatedProtocol(s.toolProtocols, definition)
	}
	return false
}

func scheduleConversationToolEffectRetry(ctx context.Context, session *execution.RunSession, claim persistence.ConversationClaim, step int, run execution.EffectBatchRun, resolutions []harnessports.EffectResolution) (*conversationRunRetryDeferred, error) {
	if session == nil || len(run.Settlements()) == 0 || len(run.Settlements()) != len(resolutions) {
		return nil, nil
	}
	descriptors := make(map[harness.EffectID]harnessports.EffectDescriptor, len(resolutions))
	for _, resolution := range resolutions {
		if resolution.Err != nil || !resolution.Descriptor.Valid() {
			return nil, fmt.Errorf("resolve retry safety for Conversation Tool Effect %q", resolution.Request.ID)
		}
		descriptors[resolution.Request.ID] = resolution.Descriptor
	}
	retryableIDs := make([]harness.EffectID, 0)
	for _, settlement := range run.Settlements() {
		if settlement.Failure == nil || settlement.Failure.Class() != harness.FailureClassRetryable {
			continue
		}
		descriptor, exists := descriptors[settlement.EffectID]
		if !exists || !descriptor.AutomaticRetrySafe() {
			// A retryable provider error is not permission to replay an Effect whose
			// immutable idempotency/reconciliation contract cannot prove safety.
			return nil, nil
		}
		retryableIDs = append(retryableIDs, settlement.EffectID)
	}
	if len(retryableIDs) == 0 {
		return nil, nil
	}
	state := session.State()
	policy := state.RetryPolicy()
	if !policy.Valid() || claim.Run.CreatedAt.IsZero() {
		return nil, fmt.Errorf("Conversation Tool Effect retry policy or Run start time is unavailable")
	}
	now := time.Now().UTC()
	decision, err := policy.Decide(harness.RetryObservation{
		Attempt: state.AttemptNumber(), StartedAtUnixMilli: claim.Run.CreatedAt.UTC().UnixMilli(), ObservedAtUnixMilli: now.UnixMilli(),
		JitterKey: mustConversationDigest([]any{claim.Run.ID, step, retryableIDs}), Retryable: true,
	})
	if err != nil {
		return nil, fmt.Errorf("decide Conversation Tool Effect retry: %w", err)
	}
	if !decision.Scheduled() {
		return nil, nil
	}
	readyAt := time.UnixMilli(decision.ReadyAtUnixMilli()).UTC()
	if deadline, ok := ctx.Deadline(); ok && !readyAt.Before(deadline) {
		return nil, nil
	}
	actual, err := scheduleConversationRunRetrySession(ctx, session, readyAt)
	if err != nil {
		return nil, fmt.Errorf("schedule Conversation Tool Effect retry: %w", err)
	}
	return &conversationRunRetryDeferred{ReadyAt: actual}, nil
}

func recoverConversationToolEffectRequest(state harness.State, candidate harness.EffectRequest, expected agentsdk.ConversationToolRequest, adapter enterpriseconversation.ToolEffectAdapter) (harness.EffectRequest, error) {
	if adapter == nil {
		return harness.EffectRequest{}, fmt.Errorf("Conversation Tool Effect adapter is unavailable")
	}
	for _, effect := range state.Effects() {
		if effect.ID() != candidate.ID {
			continue
		}
		committed := effect.Request()
		request, err := adapter.DecodeRequest(committed)
		if err != nil {
			return harness.EffectRequest{}, fmt.Errorf("decode committed Conversation Tool Effect %q: %w", candidate.ID, err)
		}
		if !sameConversationToolDefinition(request.Definition, expected.Definition) {
			return harness.EffectRequest{}, fmt.Errorf("Conversation Tool Effect %q definition changed across recovery", candidate.ID)
		}
		// Snapshot canonicalization may reorder schema object keys. Tool contract
		// identity is its canonical digest, not RawMessage byte order; use the
		// current semantically-equal representation for the remaining comparison.
		request.Definition = expected.Definition
		if mustConversationDigest(request) != mustConversationDigest(expected) {
			return harness.EffectRequest{}, fmt.Errorf("Conversation Tool Effect %q changed across recovery", candidate.ID)
		}
		return committed, nil
	}
	return candidate, nil
}

// replayConversationToolEffectBatch performs one repository read for the
// whole settled collection and maps immutable product receipts in memory. It
// never re-enters a Handler after Kernel settlement.
func (s *conversationToolUseCases) replayConversationToolEffectBatch(ctx context.Context, claim persistence.ConversationClaim, step persistence.ConversationExecutionStep, requests []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolResult, error) {
	repo := s.repositoryCapabilities().execution.execution
	if repo == nil {
		return nil, conversationFailure("unavailable", "execution_persistence_unavailable")
	}
	records, err := repo.ExecutionTools(ctx, claim, step.Number)
	if err != nil {
		return nil, fmt.Errorf("read settled Conversation Tool Effect collection: %w", err)
	}
	byCallID := make(map[string]persistence.ConversationToolExecution, len(records))
	for _, record := range records {
		if record.ParentCallID == "" {
			byCallID[record.Call.ID] = record
		}
	}
	results := make([]agentsdk.ConversationToolResult, len(requests))
	for index, request := range requests {
		record, exists := byCallID[request.Call.ID]
		if !exists || record.Result == nil || record.State != "completed" && record.State != "failed" && record.State != "uncertain" || mustConversationDigest(record.Call) != mustConversationDigest(request.Call) || !sameConversationToolDefinition(record.Definition, request.Definition) {
			return nil, conversationFailure("conflict", "tool_result_invalid")
		}
		results[index] = *record.Result
	}
	return results, nil
}
