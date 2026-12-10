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
	"github.com/domainry/domainry-agent/internal/observability"
)

// conversationExecutionStepDriver is the only Conversation-aware port visible
// to the generic Agent loop. Collaboration, task budgets, interactive output,
// model effects and Tool effects remain behind one persisted-step transition.
type conversationExecutionStepDriver interface {
	advanceConversationExecutionStep(context.Context, int, conversationExecutionLoopConfig, *conversationExecutionLoopState) (bool, error)
}

type conversationExecutionAgentLoop struct {
	driver conversationExecutionStepDriver
	config conversationExecutionLoopConfig
	state  conversationExecutionLoopState
}

type conversationExecutionLoopConfig struct {
	kernelSession    *execution.RunSession
	claim            persistence.ConversationClaim
	base             agentsdk.ConversationModelRequest
	model            agentsdk.ConversationAgentModel
	descriptor       agentsdk.ConversationModelDescriptor
	stepBudgetPolicy conversationStepBudgetPolicy
	execution        persistence.ConversationExecutionRepository
	terminalPolicy   conversationExecutionTerminalPolicy
	toolAdmission    *conversationToolAdmissionPolicy
	maxSteps         int
	maxToolCalls     int
	maxOutputBytes   int
}

type conversationExecutionLoopState struct {
	messages       []agentsdk.ConversationStepMessage
	currentContext *agentsdk.ConversationContextManifest
	usage          map[string]any
	generated      agentsdk.ConversationModelResult
}

func (loop *conversationExecutionAgentLoop) Run(ctx context.Context) (agentsdk.ConversationModelResult, error) {
	if loop == nil || loop.driver == nil || loop.config.execution == nil {
		return agentsdk.ConversationModelResult{}, conversationFailure("unavailable", "execution_unavailable")
	}
	steps, err := execution.NewStepLoop(loop.config.maxSteps)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	completed, err := steps.Run(ctx, func(ctx context.Context, number int) (bool, error) {
		return loop.driver.advanceConversationExecutionStep(ctx, number, loop.config, &loop.state)
	})
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	if !completed {
		return agentsdk.ConversationModelResult{}, conversationFailure("rate_limited", "execution_limit")
	}
	return loop.state.generated, nil
}

func (s *conversationExecutionUseCases) advanceConversationExecutionStep(ctx context.Context, number int, config conversationExecutionLoopConfig, state *conversationExecutionLoopState) (bool, error) {
	claim, base, model := config.claim, config.base, config.model
	descriptor, stepBudgetPolicy, repo := config.descriptor, config.stepBudgetPolicy, config.execution
	maxToolCalls, maxOutputBytes := config.maxToolCalls, config.maxOutputBytes
	terminalPolicy, toolAdmission := config.terminalPolicy, config.toolAdmission
	messages, currentContext, usage := state.messages, state.currentContext, state.usage
	defer func() {
		state.messages, state.currentContext, state.usage = messages, currentContext, usage
	}()

	step, found, err := repo.ExecutionStep(ctx, claim, number, nil)
	if err != nil {
		return false, err
	}
	if !found {
		correctionPhase := interactiveConversationOutputCorrectionUsed(messages)
		var definitions []agentsdk.ConversationToolDefinition
		var planConstraint conversationRunPlanExecutionConstraint
		if !correctionPhase {
			definitions, _, err = s.executionCatalogForRun(ctx, claim)
			if err != nil {
				return false, err
			}
			if claim.Run.Plan != nil {
				current, runErr := s.repo.Run(ctx, claim.Run.ConversationID, claim.Run.ID, claim.Authority)
				if runErr != nil {
					return false, runErr
				}
				planConstraint, _ = nextConversationRunPlanExecutionConstraint(current.Plan)
			}
		}
		terminal, terminalErr := s.interactiveConversationTerminalContract(ctx, claim, agentsdk.ConversationStepRequest{Messages: messages, Context: currentContext}, number)
		if terminalErr != nil {
			return false, conversationFailure("unavailable", "interactive_output_schema_invalid")
		}
		definitions, err = mergeInteractiveTerminalDefinitions(definitions, terminal)
		if err != nil {
			return false, err
		}
		exactToolChoice := conversationModelRequiredToolChoice(model)
		definitions, err = planConstraint.executionTools(definitions, exactToolChoice)
		if err != nil {
			return false, err
		}
		directCompletion, constraintErr := newConversationTaskDirectCompletionConstraint(claim, definitions)
		if constraintErr != nil {
			return false, constraintErr
		}
		definitions, err = directCompletion.executionTools(definitions, exactToolChoice)
		if err != nil {
			return false, err
		}
		contextSources := []agentsdk.ConversationRunReference{}
		if base.Sources != nil {
			contextSources = append(contextSources, base.Sources.Runs...)
		}
		requiresTool := terminal.active || planConstraint.requiresTool() || directCompletion.requiresTool()
		in := agentsdk.ConversationStepRequest{ContextSources: contextSources, Context: currentContext, Messages: messages, Tools: definitions, RequireToolCall: requiresTool && exactToolChoice, ModelIdentity: descriptor.Identity, ModelCapabilities: descriptor.Capabilities, IdempotencyKey: fmt.Sprintf("conversation:%s:step:%d", claim.Run.ID, number), MaxOutputBytes: maxOutputBytes, MaxArgumentBytes: s.options.MaxArgumentBytes, MaxToolCalls: maxToolCalls, MaxParallelTools: s.options.MaxParallelTools}
		if correctionPhase {
			in.OutputCorrection = &agentsdk.ConversationOutputCorrection{Kind: agentsdk.ConversationOutputCorrectionInteractiveContract, Attempt: 1, PreviousStep: number - 1}
		}
		stepBudget, budgetErr := stepBudgetPolicy.forStep(in, descriptor.DefaultReasoningEffort, maxOutputBytes)
		if budgetErr != nil {
			return false, conversationFailure("bad_request", "agent_model_step_budget_invalid")
		}
		in.ReasoningEffort, in.MaxOutputTokens = stepBudget.reasoningEffort, stepBudget.maxOutputTokens
		in, err = s.refreshConversationContextSources(ctx, claim, in, number)
		if err != nil {
			return false, err
		}
		in, err = s.appendConversationDisagreements(ctx, claim, in)
		if err != nil {
			return false, err
		}
		in, err = s.appendConversationPeerInbox(ctx, claim, in)
		if err != nil {
			return false, err
		}
		in, err = s.compactConversationExecutionStep(ctx, claim, in, number)
		if err != nil {
			return false, err
		}
		step, _, err = repo.ExecutionStep(ctx, claim, number, &in)
		if err != nil {
			return false, err
		}
	}
	currentContext = step.Input.Context
	expectedStepBudget, budgetErr := stepBudgetPolicy.forStep(step.Input, descriptor.DefaultReasoningEffort, maxOutputBytes)
	if budgetErr != nil {
		return false, conversationFailure("conflict", "model_changed")
	}
	if step.Input.ModelIdentity != model.ConversationModelIdentity() || mustConversationDigest(step.Input.ModelCapabilities) != mustConversationDigest(descriptor.Capabilities) || step.Input.ReasoningEffort != expectedStepBudget.reasoningEffort || step.Input.MaxOutputTokens != expectedStepBudget.maxOutputTokens {
		return false, conversationFailure("conflict", "model_changed")
	}
	if step.Result == nil {
		for step.Result == nil {
			if err = s.resumePendingConversationModelRetry(ctx); err != nil {
				return false, err
			}
			recovering, recoveryErr := recoveringConversationModelEffect(ctx, claim, number)
			if recoveryErr != nil {
				return false, recoveryErr
			}
			if !recovering {
				if err = s.reauthorizeExecutionInputs(ctx, claim, step); err != nil {
					return false, err
				}
			}
			var workBudget *enterpriseconversation.ModelWorkBudgetReservation
			if claim.Run.BackgroundTask != nil && claim.Run.BackgroundTask.DelegationID != "" {
				estimate, _, sizeErr := s.conversationStepInputMeasurement(ctx, step.Input)
				if sizeErr != nil {
					return false, sizeErr
				}
				maxDuration := time.Minute
				if deadline, ok := ctx.Deadline(); ok {
					maxDuration = time.Until(deadline)
				}
				if maxDuration < time.Millisecond {
					return false, conversationFailure("conflict", "work_budget_exhausted")
				}
				workBudget = &enterpriseconversation.ModelWorkBudgetReservation{InputTokenUpperBound: int64(estimate.InputTokenUpperBound()), MaxOutputTokens: int64(step.Input.MaxOutputTokens), MaxDurationMilliseconds: maxDuration.Milliseconds()}
				if price, exists := s.conversationModelPrice(descriptor.Key); exists {
					copy := price
					workBudget.Price = &copy
				}
			}
			if attemptErr := s.appendConversationRunProgress(ctx, claim, "model", "", "", "", agentsdk.ConversationRunProgressStarted, ""); attemptErr != nil {
				return false, attemptErr
			}
			attempt, attemptErr := s.beginConversationModelAttempt(ctx, claim, number)
			if attemptErr != nil {
				return false, attemptErr
			}
			if attemptErr = s.dispatchConversationModelRequestLifecycle(ctx, claim, attempt, nil, &step.Input); attemptErr != nil {
				recordErr := s.failConversationModelAttempt(ctx, claim, attempt, attemptErr)
				if recordErr != nil {
					return false, recordErr
				}
				return false, attemptErr
			}
			traceCtx, traceErr := conversationModelTraceContext(ctx, step.Input.Compaction)
			if traceErr != nil {
				return false, traceErr
			}
			modelCtx, modelTrace := observability.StartModel(traceCtx, "agent.conversation.model", claim.Run.ID, observability.ContentReference("model", claim.Run.ID, number, attempt.Number), step.Input.ModelIdentity.Provider, step.Input.ModelIdentity.Model, number, attempt.Number)
			modelEffect, modelErr := s.runConversationModelEffect(modelCtx, conversationModelEffectCommand{
				claim: claim, attempt: attempt, descriptor: descriptor, mode: enterpriseconversation.ModelEffectModeExecution,
				step: &step.Input, memory: base.MemoryContext, workBudget: workBudget,
			})
			var result agentsdk.ConversationStepResult
			if modelErr == nil {
				if modelEffect.Step == nil {
					modelErr = fmt.Errorf("Conversation Model Effect returned no execution-step result")
				} else {
					result = *modelEffect.Step
				}
			}
			if modelErr != nil {
				details := conversationModelFailureDetails(modelErr)
				modelTrace.Finish(observability.ModelResult{ResponseModel: result.Model, ErrorCode: details.ErrorCode, Usage: details.Usage}, modelErr)
				recordErr := s.failConversationModelAttempt(ctx, claim, attempt, modelErr)
				if recordErr != nil {
					return false, recordErr
				}
				return false, modelErr
			}
			modelTrace.Finish(observability.ModelResult{ResponseModel: result.Model, FinishReason: result.FinishReason, Usage: result.Usage}, nil)
			if err = repo.CompleteExecutionStep(ctx, claim, number, result); err != nil {
				return false, err
			}
			if err = s.appendConversationRunProgress(ctx, claim, "model", "", "", "", agentsdk.ConversationRunProgressCompleted, ""); err != nil {
				return false, err
			}
			if err = s.completeConversationModelAttempt(ctx, claim, attempt, result.Usage); err != nil {
				return false, err
			}
			s.dispatchConversationModelCompletedLifecycle(ctx, claim, attempt, result.Model, result.Usage)
			step.Result = &result
		}
	}
	result := step.Result
	if err = executionUsageAdd(usage, result.Usage); err != nil {
		return false, fmt.Errorf("aggregate model usage for step %d: %w", number, err)
	}
	if result.FinishReason == "stop" {
		decision, terminalErr := terminalPolicy.ModelStop(ctx, step, *result)
		if terminalErr != nil {
			return false, terminalErr
		}
		if decision.kind == conversationTerminalContinue {
			messages = decision.messages
			if decision.correction {
				usage["interactive_output_recovery_attempts"] = 1
			}
			return false, nil
		}
		if err = s.repo.AppendDelta(ctx, claim, 0, decision.content); err != nil {
			return false, err
		}
		state.generated = agentsdk.ConversationModelResult{Content: decision.content, Model: result.Model, Usage: usage}
		return true, nil
	}
	messages = append(append([]agentsdk.ConversationStepMessage(nil), step.Input.Messages...), result.Message)
	decision, terminalErr := terminalPolicy.ToolCalls(ctx, step, *result)
	if terminalErr != nil {
		return false, terminalErr
	}
	if decision.kind == conversationTerminalContinue {
		messages = decision.messages
		if decision.correction {
			usage["interactive_output_recovery_attempts"] = 1
		}
		return false, nil
	}
	if decision.kind == conversationTerminalComplete {
		if err = s.repo.AppendEvent(ctx, claim, "interactive.terminal.selected", map[string]any{
			"step": number, "attempt": claim.Run.Attempt, "tool": decision.tool, "route": decision.route,
		}); err != nil {
			return false, err
		}
		if err = s.repo.AppendDelta(ctx, claim, 0, decision.content); err != nil {
			return false, err
		}
		state.generated = agentsdk.ConversationModelResult{Content: decision.content, Model: result.Model, Usage: usage}
		return true, nil
	}
	if admissionErr := toolAdmission.AdmitBatch(result.Message.ToolCalls); admissionErr != nil {
		if !errors.Is(admissionErr, errConversationToolExecutionLimit) {
			return false, admissionErr
		}
		limitErr := conversationFailure("rate_limited", "execution_limit")
		if _, rejectErr := s.rejectConversationToolExecutionLimitBatch(ctx, claim, step, result.Message.ToolCalls); rejectErr != nil {
			return false, errors.Join(limitErr, fmt.Errorf("persist Conversation execution-limit Tool rejection: %w", rejectErr))
		}
		return false, limitErr
	}
	outputs, err := s.executeConversationTools(ctx, config.kernelSession, claim, step, result.Message.ToolCalls)
	if err != nil {
		return false, err
	}
	decision, terminalErr = terminalPolicy.ToolResults(ctx, step, result.Message.ToolCalls, outputs)
	if terminalErr != nil {
		return false, terminalErr
	}
	if decision.kind == conversationTerminalComplete {
		if err = s.repo.AppendEvent(ctx, claim, "background.terminal.selected", map[string]any{
			"step": number, "attempt": claim.Run.Attempt, "tool": decision.tool,
		}); err != nil {
			return false, err
		}
		if err = s.repo.AppendDelta(ctx, claim, 0, decision.content); err != nil {
			return false, err
		}
		state.generated = agentsdk.ConversationModelResult{Content: decision.content, Model: result.Model, Usage: usage}
		return true, nil
	}
	if nestedRepository := s.repositoryCapabilities().execution.code; nestedRepository != nil {
		nested, countErr := nestedRepository.ExecutionSubtoolCount(ctx, claim)
		if countErr != nil {
			return false, countErr
		}
		if admissionErr := toolAdmission.ObserveTotal(toolAdmission.TopLevelUsed() + nested); admissionErr != nil {
			if errors.Is(admissionErr, errConversationToolExecutionLimit) {
				return false, conversationFailure("rate_limited", "execution_limit")
			}
			return false, admissionErr
		}
	}
	for index, call := range result.Message.ToolCalls {
		output := outputs[index]
		ref := &agentsdk.ConversationResultReference{ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: number, CallID: call.ID, SHA256: mustConversationDigest(output)}
		message, messageErr := conversationToolStepMessage(claim, number, call, output, ref)
		if messageErr != nil {
			return false, messageErr
		}
		messages = append(messages, message)
		if handler, isInteraction := s.interactionRegistry.ResolveTool(call.Name); isInteraction && output.Status == "completed" {
			answer, answerErr := handler.PrincipalAnswer(output)
			if answerErr != nil {
				return false, conversationFailure("conflict", "tool_result_invalid")
			}
			answerMessage, answerErr := conversationInteractionAnswerMessage(claim, number, call.ID, answer)
			if answerErr != nil {
				return false, answerErr
			}
			messages = append(messages, answerMessage)
		}
	}
	currentRun, runErr := s.repo.Run(ctx, claim.Run.ConversationID, claim.Run.ID, claim.Authority)
	if runErr != nil {
		return false, runErr
	}
	view, viewErr := newConversationRunPlanModelView(claim, currentRun.Plan)
	if viewErr != nil {
		return false, viewErr
	}
	messages = view.Apply(messages)
	return false, nil
}

var _ conversationExecutionStepDriver = (*conversationExecutionUseCases)(nil)
