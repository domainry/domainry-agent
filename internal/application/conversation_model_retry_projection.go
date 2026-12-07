package application

import (
	"fmt"
	"slices"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
)

const conversationModelProtocolRetryInstruction = "Host protocol correction attempt %d for this unchanged step: the immediately preceding response was rejected with error code %q because it violated the required native tool-call protocol. Do not repeat the rejected response. Return exactly one native call to tool %q with one JSON object matching its declared input schema. Do not return ordinary assistant text, invent another tool name, or claim that the tool already ran."

// conversationModelRetryProjection owns the provider-visible correction for
// one already-settled model protocol failure. It is compiled only from the
// immutable Kernel Effect ledger and changes neither the frozen execution step
// nor the user-visible conversation history.
type conversationModelRetryProjection struct {
	correctionOrdinal int
	errorCode         string
	toolKey           string
}

func newConversationModelRetryProjection(state harness.State, attempt agentsdk.ConversationModelAttempt, input agentsdk.ConversationStepRequest) (conversationModelRetryProjection, error) {
	if attempt.Number <= 1 {
		return conversationModelRetryProjection{}, nil
	}
	var previous *harness.EffectSnapshot
	for _, effect := range state.Effects() {
		operation := effect.Request().Operation
		if effect.Kind() != harness.EffectKindModel || operation == nil || operation.Scope() != "conversation.model" ||
			int(operation.RunAttempt()) != attempt.RunAttempt || int(operation.Step()) != attempt.Step || int(operation.Attempt()) != attempt.Number-1 {
			continue
		}
		if previous != nil {
			return conversationModelRetryProjection{}, fmt.Errorf("compile Conversation Model retry projection: duplicate previous attempt")
		}
		copy := effect
		previous = &copy
	}
	if previous == nil || previous.Failure() == nil || previous.Receipt() == nil || previous.State() != harness.EffectStateFailed && previous.State() != harness.EffectStateCancelled {
		return conversationModelRetryProjection{}, fmt.Errorf("compile Conversation Model retry projection: previous attempt is not a settled failure")
	}
	details, err := enterpriseconversation.DecodeModelEffectFailure(*previous.Receipt())
	if err != nil {
		return conversationModelRetryProjection{}, fmt.Errorf("compile Conversation Model retry projection failure receipt: %w", err)
	}
	errorCode := details.ErrorCode
	if !conversationModelProtocolRetryError(errorCode) || !input.RequireToolCall || len(input.Tools) != 1 {
		return conversationModelRetryProjection{}, nil
	}
	return conversationModelRetryProjection{correctionOrdinal: attempt.Number - 1, errorCode: errorCode, toolKey: input.Tools[0].Key}, nil
}

func (projection conversationModelRetryProjection) Apply(input agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, bool, error) {
	if projection.correctionOrdinal == 0 && projection.errorCode == "" && projection.toolKey == "" {
		return input, false, nil
	}
	if projection.correctionOrdinal <= 0 || projection.errorCode == "" || projection.toolKey == "" {
		return agentsdk.ConversationStepRequest{}, false, fmt.Errorf("apply Conversation Model retry projection: correction identity is invalid")
	}
	if !input.RequireToolCall || len(input.Tools) != 1 || input.Tools[0].Key != projection.toolKey {
		return agentsdk.ConversationStepRequest{}, false, fmt.Errorf("apply Conversation Model retry projection: frozen Tool contract changed")
	}
	projected := input
	messages := slices.Clone(input.Messages)
	insertAt := 0
	for insertAt < len(messages) && messages[insertAt].Role == "system" {
		insertAt++
	}
	projected.Messages = slices.Insert(messages, insertAt, agentsdk.ConversationStepMessage{
		Role:    "system",
		Content: fmt.Sprintf(conversationModelProtocolRetryInstruction, projection.correctionOrdinal, projection.errorCode, projection.toolKey),
	})
	if input.ContextWindow != nil {
		window := *input.ContextWindow
		projected.ContextWindow = &window
	}
	if input.Compaction != nil {
		compaction := *input.Compaction
		projected.Compaction = &compaction
	}
	if input.Context != nil {
		manifest := *input.Context
		manifest.Sources = slices.Clone(input.Context.Sources)
		manifest.Changes = slices.Clone(input.Context.Changes)
		for index := range manifest.Sources {
			if manifest.Sources[index].MessageIndex >= insertAt {
				manifest.Sources[index].MessageIndex++
			}
		}
		projected.Context = &manifest
		updateConversationContextHashes(&projected)
	}
	return projected, true, nil
}

func conversationModelProtocolRetryError(code string) bool {
	switch code {
	case "provider_protocol_invalid",
		"provider_tool_finish_invalid",
		"provider_tool_call_count_invalid",
		"provider_tool_name_invalid",
		"provider_tool_mixed_content",
		"provider_tool_call_shape_invalid",
		"provider_tool_arguments_invalid",
		"provider_tool_required_ignored",
		"provider_stream_tool_identity_invalid":
		return true
	default:
		return false
	}
}
