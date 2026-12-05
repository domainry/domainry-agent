package application

import (
	"context"
	"errors"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/observability"
)

type admittedConversationExecutionStep struct {
	claim        persistence.ConversationClaim
	step         persistence.ConversationExecutionStep
	input        agentsdk.ConversationStepRequest
	model        agentsdk.ConversationAgentModel
	maxText      int
	maxArguments int
	maxCalls     int
}

func (s *conversationExecutionUseCases) admitConversationExecutionStep(ctx context.Context, claim persistence.ConversationClaim, step persistence.ConversationExecutionStep, model agentsdk.ConversationAgentModel) (admittedConversationExecutionStep, error) {
	if model == nil {
		return admittedConversationExecutionStep{}, conversationFailure("conflict", "model_changed")
	}
	hydrated, err := s.hydrateConversationStepRequest(ctx, claim, step.Input)
	if err != nil {
		return admittedConversationExecutionStep{}, err
	}
	contextLimit := s.conversationContextLimit(ctx)
	if step.Input.ContextWindow != nil && step.Input.ContextWindow.LimitBytes > 0 {
		contextLimit = min(contextLimit, step.Input.ContextWindow.LimitBytes)
	}
	window, _, err := s.conversationStepContextWindow(ctx, hydrated, contextLimit)
	if err != nil {
		return admittedConversationExecutionStep{}, err
	}
	if !window.Fits() {
		return admittedConversationExecutionStep{}, conversationContextExceeded(window)
	}
	return admittedConversationExecutionStep{
		claim: claim, step: step, input: hydrated, model: model,
		maxText: min(step.Input.MaxOutputBytes, s.options.MaxOutputBytes), maxArguments: min(step.Input.MaxArgumentBytes, s.options.MaxArgumentBytes),
		maxCalls: min(step.Input.MaxToolCalls, s.options.MaxToolCalls),
	}, nil
}

func (s *conversationExecutionUseCases) invokeAdmittedConversationExecutionStep(ctx context.Context, admitted admittedConversationExecutionStep) (agentsdk.ConversationStepResult, error) {
	if admitted.model == nil || admitted.step.Number < 0 || admitted.maxText < 1 || admitted.maxArguments < 1 || admitted.maxCalls < 1 {
		return agentsdk.ConversationStepResult{}, conversationFailure("bad_request", "model_request_invalid")
	}
	claim, step, hydrated, model := admitted.claim, admitted.step, admitted.input, admitted.model
	streamCtx, cancel := s.externalCallContext(ctx, 0)
	defer cancel()
	committedText := ""
	committedCalls := []agentsdk.ConversationToolView{}
	for _, current := range claim.Run.Steps {
		if current.Number == step.Number && current.Attempt == claim.Run.Attempt {
			committedText = current.Text
			committedCalls = append(committedCalls, current.Calls...)
			break
		}
	}
	text := ""
	arguments := 0
	calls := []agentsdk.ConversationToolCall{}
	var callbackErr error
	known := map[string]bool{}
	for _, definition := range step.Input.Tools {
		known[definition.Key] = true
	}
	maxText, maxArguments, maxCalls := admitted.maxText, admitted.maxArguments, admitted.maxCalls
	result, err := model.StreamConversationStep(streamCtx, hydrated, func(event agentsdk.ConversationModelEvent) error {
		if callbackErr != nil {
			return callbackErr
		}
		if err := streamCtx.Err(); err != nil {
			return err
		}
		valid, persist := false, false
		projected := event
		switch event.Type {
		case "text.delta":
			valid = event.Offset == len(text) && conversationText(event.Delta, maxText-len(text), false) && event.Name == "" && event.CallID == ""
			if valid {
				offset, suffix, write, replayErr := conversationReplayProjectionDelta(committedText, text, event.Delta)
				if replayErr != nil {
					callbackErr = conversationExecutionStreamReplayFailure(fmt.Errorf("replay Conversation step text: %w", replayErr))
					break
				}
				projected.Offset, projected.Delta, persist = offset, suffix, write
				text += event.Delta
			}
		case "tool.started":
			valid = event.Index == len(calls) && len(calls) < maxCalls && known[event.Name] && conversationText(event.CallID, 256, true) && event.Offset == 0 && event.Delta == ""
			for _, call := range calls {
				if call.ID == event.CallID {
					valid = false
				}
			}
			if valid {
				if event.Index < len(committedCalls) {
					committed := committedCalls[event.Index]
					if committed.ID != event.CallID || committed.Name != event.Name {
						callbackErr = conversationExecutionStreamReplayFailure(fmt.Errorf("provider tool replay diverged at index %d", event.Index))
						break
					}
				} else {
					persist = true
				}
				calls = append(calls, agentsdk.ConversationToolCall{ID: event.CallID, Name: event.Name})
			}
		case "tool.arguments.delta":
			if event.Index >= 0 && event.Index < len(calls) {
				call := &calls[event.Index]
				valid = event.CallID == call.ID && event.Name == call.Name && event.Offset == len(call.Arguments) && conversationText(event.Delta, maxArguments-arguments, false)
				if valid {
					committed := ""
					if event.Index < len(committedCalls) {
						committed = committedCalls[event.Index].Arguments
					}
					offset, suffix, write, replayErr := conversationReplayProjectionDelta(committed, call.Arguments, event.Delta)
					if replayErr != nil {
						callbackErr = conversationExecutionStreamReplayFailure(fmt.Errorf("replay Conversation tool arguments: %w", replayErr))
						break
					}
					projected.Offset, projected.Delta, persist = offset, suffix, write
					call.Arguments += event.Delta
					arguments += len(event.Delta)
				}
			}
		}
		if callbackErr != nil {
			// Preserve the specific replay conflict for the owning boundary.
		} else if !valid {
			callbackErr = conversationExecutionStreamFailure(errors.New("invalid execution preview event"))
		} else if persist {
			observability.RecordFirstToken(streamCtx)
			data := map[string]any{"step": step.Number, "attempt": claim.Run.Attempt, "index": projected.Index, "call_id": projected.CallID, "name": projected.Name, "offset": projected.Offset, "delta": projected.Delta}
			if event.Type == "text.delta" {
				data["public_answer"] = true
			}
			callbackErr = s.repo.AppendEvent(streamCtx, claim, "step."+event.Type, data)
		}
		if callbackErr != nil {
			cancel()
		}
		return callbackErr
	})
	if callbackErr != nil {
		return agentsdk.ConversationStepResult{}, callbackErr
	}
	if err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	if !strings.HasPrefix(text, committedText) || len(calls) < len(committedCalls) {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("execution stream completed before its committed projection")
	}
	for index := range committedCalls {
		if calls[index].ID != committedCalls[index].ID || calls[index].Name != committedCalls[index].Name || !strings.HasPrefix(calls[index].Arguments, committedCalls[index].Arguments) {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("execution stream differs from its committed projection")
		}
	}
	if !conversationText(result.Message.Content, maxText, false) || text != "" && text != result.Message.Content || len(result.Message.ToolCalls) > maxCalls {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("model result differs from bounded stream")
	}
	size := 0
	for _, call := range result.Message.ToolCalls {
		if handler, found := s.interactionRegistry.ResolveTool(call.Name); found && handler.DescribeInteraction().Exclusive() && len(result.Message.ToolCalls) != 1 {
			return agentsdk.ConversationStepResult{}, conversationFailure("bad_request", "question_must_be_separate")
		}
		size += len(call.Arguments)
	}
	if size > maxArguments {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("model result arguments exceeded")
	}
	if len(calls) > 0 {
		if len(calls) != len(result.Message.ToolCalls) {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("model tool preview differs from result")
		}
		for i, call := range calls {
			if call != result.Message.ToolCalls[i] {
				return agentsdk.ConversationStepResult{}, fmt.Errorf("model tool preview differs from result")
			}
		}
	}
	return result, nil
}

func conversationExecutionStreamFailure(cause error) error {
	return newConversationExecutionStreamFailure("provider_stream_event_invalid", cause)
}

func conversationExecutionStreamReplayFailure(cause error) error {
	return newConversationExecutionStreamFailure("provider_stream_replay_conflict", cause)
}

type conversationExecutionStreamError struct {
	code  string
	cause error
}

func (failure *conversationExecutionStreamError) Error() string { return failure.cause.Error() }
func (failure *conversationExecutionStreamError) Unwrap() error { return failure.cause }
func (failure *conversationExecutionStreamError) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return agentsdk.ConversationModelFailureDetails{Retryable: true, ErrorCode: failure.code}
}

func newConversationExecutionStreamFailure(code string, cause error) error {
	if cause == nil {
		return nil
	}
	if code != "provider_stream_event_invalid" && code != "provider_stream_replay_conflict" {
		code = "provider_stream_event_invalid"
	}
	return &conversationExecutionStreamError{code: code, cause: errors.Join(
		&agentsdk.Error{Class: agentsdk.ErrorClassUnavailable, Code: "agent.conversation.provider_failed", Retryable: true},
		fmt.Errorf("validate Conversation execution stream: %w", cause),
	)}
}
