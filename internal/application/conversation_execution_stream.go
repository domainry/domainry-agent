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
	var callbackErr error
	maxText, maxArguments, maxCalls := admitted.maxText, admitted.maxArguments, admitted.maxCalls
	projection := newConversationExecutionStreamProjection(step.Input.Tools, committedText, committedCalls, maxText, maxArguments, maxCalls)
	result, err := model.StreamConversationStep(streamCtx, hydrated, func(event agentsdk.ConversationModelEvent) error {
		if callbackErr != nil {
			return callbackErr
		}
		if err := streamCtx.Err(); err != nil {
			return err
		}
		projected, persist, projectionErr := projection.Apply(event)
		if projectionErr != nil {
			callbackErr = projectionErr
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
	text, calls := projection.Text(), projection.Calls()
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

const (
	conversationStreamEventInvalid        = "provider_stream_event_invalid"
	conversationStreamEventOrderInvalid   = "provider_stream_event_order_invalid"
	conversationStreamToolIdentityInvalid = "provider_stream_tool_identity_invalid"
	conversationStreamOutputInvalid       = "provider_stream_output_invalid"
	conversationStreamReplayConflict      = "provider_stream_replay_conflict"
)

// conversationExecutionStreamProjection owns the ordered, bounded preview
// state for one model attempt. It compiles the Tool name set once and performs
// no I/O; callers persist only the projected deltas returned by Apply.
type conversationExecutionStreamProjection struct {
	known                           map[string]struct{}
	committedText                   string
	committedCalls                  []agentsdk.ConversationToolView
	text                            string
	calls                           []agentsdk.ConversationToolCall
	argumentBytes                   int
	maxText, maxArguments, maxCalls int
}

func newConversationExecutionStreamProjection(tools []agentsdk.ConversationToolDefinition, committedText string, committedCalls []agentsdk.ConversationToolView, maxText, maxArguments, maxCalls int) *conversationExecutionStreamProjection {
	known := make(map[string]struct{}, len(tools))
	for _, definition := range tools {
		known[definition.Key] = struct{}{}
	}
	return &conversationExecutionStreamProjection{
		known: known, committedText: committedText, committedCalls: committedCalls,
		maxText: maxText, maxArguments: maxArguments, maxCalls: maxCalls,
	}
}

func (projection *conversationExecutionStreamProjection) Text() string {
	if projection == nil {
		return ""
	}
	return projection.text
}

func (projection *conversationExecutionStreamProjection) Calls() []agentsdk.ConversationToolCall {
	if projection == nil {
		return nil
	}
	return projection.calls
}

func (projection *conversationExecutionStreamProjection) Apply(event agentsdk.ConversationModelEvent) (agentsdk.ConversationModelEvent, bool, error) {
	if projection == nil {
		return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventInvalid, errors.New("invalid execution preview event: projection"))
	}
	projected := event
	switch event.Type {
	case "text.delta":
		if event.Name != "" || event.CallID != "" {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventInvalid, errors.New("invalid execution preview event: text shape"))
		}
		if event.Offset != len(projection.text) {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventOrderInvalid, errors.New("invalid execution preview event: text order"))
		}
		if !conversationText(event.Delta, projection.maxText-len(projection.text), false) {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamOutputInvalid, errors.New("invalid execution preview event: text output"))
		}
		offset, suffix, persist, err := conversationReplayProjectionDelta(projection.committedText, projection.text, event.Delta)
		if err != nil {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamReplayFailure(fmt.Errorf("replay Conversation step text: %w", err))
		}
		projection.text += event.Delta
		projected.Offset, projected.Delta = offset, suffix
		return projected, persist, nil
	case "tool.started":
		if event.Offset != 0 || event.Delta != "" {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventInvalid, errors.New("invalid execution preview event: Tool start shape"))
		}
		if event.Index != len(projection.calls) {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventOrderInvalid, errors.New("invalid execution preview event: Tool start order"))
		}
		if len(projection.calls) >= projection.maxCalls {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamOutputInvalid, errors.New("invalid execution preview event: Tool count"))
		}
		if _, ok := projection.known[event.Name]; !ok || !conversationText(event.CallID, 256, true) {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamToolIdentityInvalid, errors.New("invalid execution preview event: Tool identity"))
		}
		for _, call := range projection.calls {
			if call.ID == event.CallID {
				return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamToolIdentityInvalid, errors.New("invalid execution preview event: duplicate Tool identity"))
			}
		}
		persist := event.Index >= len(projection.committedCalls)
		if !persist {
			committed := projection.committedCalls[event.Index]
			if committed.ID != event.CallID || committed.Name != event.Name {
				return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamReplayFailure(errors.New("provider Tool replay diverged"))
			}
		}
		projection.calls = append(projection.calls, agentsdk.ConversationToolCall{ID: event.CallID, Name: event.Name})
		return projected, persist, nil
	case "tool.arguments.delta":
		if event.Index < 0 || event.Index >= len(projection.calls) {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventOrderInvalid, errors.New("invalid execution preview event: Tool arguments index"))
		}
		call := &projection.calls[event.Index]
		if event.CallID != call.ID || event.Name != call.Name {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamToolIdentityInvalid, errors.New("invalid execution preview event: Tool arguments identity"))
		}
		if event.Offset != len(call.Arguments) {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventOrderInvalid, errors.New("invalid execution preview event: Tool arguments order"))
		}
		if !conversationText(event.Delta, projection.maxArguments-projection.argumentBytes, false) {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamOutputInvalid, errors.New("invalid execution preview event: Tool arguments output"))
		}
		committed := ""
		if event.Index < len(projection.committedCalls) {
			committed = projection.committedCalls[event.Index].Arguments
		}
		offset, suffix, persist, err := conversationReplayProjectionDelta(committed, call.Arguments, event.Delta)
		if err != nil {
			return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamReplayFailure(fmt.Errorf("replay Conversation Tool arguments: %w", err))
		}
		call.Arguments += event.Delta
		projection.argumentBytes += len(event.Delta)
		projected.Offset, projected.Delta = offset, suffix
		return projected, persist, nil
	default:
		return agentsdk.ConversationModelEvent{}, false, conversationExecutionStreamFailure(conversationStreamEventInvalid, errors.New("invalid execution preview event: type"))
	}
}

func conversationExecutionStreamFailure(code string, cause error) error {
	return newConversationExecutionStreamFailure(code, cause)
}

func conversationExecutionStreamReplayFailure(cause error) error {
	return newConversationExecutionStreamFailure(conversationStreamReplayConflict, cause)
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
	switch code {
	case conversationStreamEventInvalid, conversationStreamEventOrderInvalid, conversationStreamToolIdentityInvalid, conversationStreamOutputInvalid, conversationStreamReplayConflict:
	default:
		code = conversationStreamEventInvalid
	}
	return &conversationExecutionStreamError{code: code, cause: errors.Join(
		&agentsdk.Error{Class: agentsdk.ErrorClassUnavailable, Code: "agent.conversation.provider_failed", Retryable: true},
		fmt.Errorf("validate Conversation execution stream: %w", cause),
	)}
}
