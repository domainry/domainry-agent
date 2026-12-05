package application

import (
	"context"
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/observability"
)

func (s *conversationExecutionUseCases) generateConversationReply(ctx context.Context, claim agentpersistence.ConversationClaim, input agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	descriptor, err := s.currentConversationModelDescriptor(ctx)
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	for {
		recovering, recoveryErr := recoveringConversationModelEffect(ctx, claim, -1)
		if recoveryErr != nil {
			return agentsdk.ConversationModelResult{}, recoveryErr
		}
		if !recovering {
			if err := s.authorizeConversationClaim(ctx, claim, "model"); err != nil {
				return agentsdk.ConversationModelResult{}, err
			}
			if err := s.authorizeConversationModelInput(ctx, claim, input); err != nil {
				return agentsdk.ConversationModelResult{}, err
			}
		}
		attempt, err := s.beginConversationModelAttempt(ctx, claim, -1)
		if err != nil {
			return agentsdk.ConversationModelResult{}, err
		}
		modelCtx, modelTrace := observability.StartModel(ctx, "agent.conversation.model", claim.Run.ID, observability.ContentReference("model", claim.Run.ID, attempt.Step, attempt.Number), input.ModelIdentity.Provider, input.ModelIdentity.Model, attempt.Step, attempt.Number)
		if err = s.dispatchConversationModelRequestLifecycle(modelCtx, claim, attempt, &input, nil); err != nil {
			details := conversationModelFailureDetails(err)
			modelTrace.Finish(observability.ModelResult{ErrorCode: details.ErrorCode, Usage: details.Usage}, err)
			recordErr := s.failConversationModelAttempt(modelCtx, claim, attempt, err)
			if recordErr != nil {
				return agentsdk.ConversationModelResult{}, recordErr
			}
			return agentsdk.ConversationModelResult{}, err
		}
		modelEffect, err := s.runConversationModelEffect(modelCtx, conversationModelEffectCommand{
			claim: claim, attempt: attempt, descriptor: descriptor, mode: enterpriseconversation.ModelEffectModeReply,
			request: &input, memory: input.MemoryContext,
		})
		var result agentsdk.ConversationModelResult
		if err == nil {
			if modelEffect.Result == nil {
				err = fmt.Errorf("Conversation Model Effect returned no reply result")
			} else {
				result = *modelEffect.Result
			}
		}
		if err == nil {
			modelTrace.Finish(observability.ModelResult{ResponseModel: result.Model, FinishReason: "stop", Usage: result.Usage}, nil)
			if completeErr := s.completeConversationModelAttempt(ctx, claim, attempt, result.Usage); completeErr != nil {
				return agentsdk.ConversationModelResult{}, completeErr
			}
			s.dispatchConversationModelCompletedLifecycle(ctx, claim, attempt, result.Model, result.Usage)
			return result, nil
		}
		details := conversationModelFailureDetails(err)
		modelTrace.Finish(observability.ModelResult{ResponseModel: result.Model, ErrorCode: details.ErrorCode, Usage: details.Usage}, err)
		recordErr := s.failConversationModelAttempt(modelCtx, claim, attempt, err)
		if recordErr != nil {
			return agentsdk.ConversationModelResult{}, recordErr
		}
		return agentsdk.ConversationModelResult{}, err
	}
}

func (s *conversationExecutionUseCases) generateConversationReplyAttempt(ctx context.Context, claim agentpersistence.ConversationClaim, input agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return s.generateConversationReplyAttemptWithModel(ctx, claim, input, s.conversationModel(ctx))
}

func (s *conversationExecutionUseCases) generateConversationReplyAttemptWithModel(ctx context.Context, claim agentpersistence.ConversationClaim, input agentsdk.ConversationModelRequest, model agentsdk.ConversationModel) (agentsdk.ConversationModelResult, error) {
	if model == nil {
		return agentsdk.ConversationModelResult{}, conversationFailure("conflict", "model_changed")
	}
	streamer, ok := model.(agentsdk.ConversationStreamingModel)
	if !ok {
		modelCtx, cancel := s.externalCallContext(ctx, 0)
		defer cancel()
		return model.GenerateConversation(modelCtx, input)
	}
	streamCtx, cancel := s.externalCallContext(ctx, 0)
	defer cancel()
	committedDraft := claim.Run.DraftText
	var draft strings.Builder
	var deltaErr error
	result, err := streamer.StreamConversation(streamCtx, input, func(text string) error {
		if deltaErr != nil {
			return deltaErr
		}
		if err := streamCtx.Err(); err != nil {
			return err
		}
		if text == "" {
			return nil
		}
		observability.RecordFirstToken(streamCtx)
		limit := min(input.MaxOutputBytes, s.options.MaxOutputBytes)
		if !conversationText(text, limit, false) || len(text) > limit-draft.Len() {
			deltaErr = fmt.Errorf("invalid or oversized reply delta")
		} else {
			offset, suffix, persist, replayErr := conversationReplayProjectionDelta(committedDraft, draft.String(), text)
			if replayErr != nil {
				deltaErr = fmt.Errorf("replay Conversation reply stream: %w", replayErr)
			} else if persist {
				deltaErr = s.repo.AppendDelta(streamCtx, claim, offset, suffix)
			}
		}
		if deltaErr != nil {
			cancel()
			return deltaErr
		}
		// Acknowledgment to the provider happens only after the draft and its
		// event commit atomically. A disconnected browser has no role here.
		draft.WriteString(text)
		return nil
	})
	if deltaErr != nil {
		return agentsdk.ConversationModelResult{}, deltaErr
	}
	if err != nil {
		return agentsdk.ConversationModelResult{}, err
	}
	if draft.Len() == 0 || result.Content != draft.String() || !strings.HasPrefix(draft.String(), committedDraft) {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("stream completed without matching committed deltas")
	}
	return result, nil
}

// conversationReplayProjectionDelta verifies a provider replay against the
// prefix that was committed before process loss. It returns only the unseen
// suffix and its durable offset, so recovery never duplicates user-visible
// stream data even when provider chunk boundaries change between calls.
func conversationReplayProjectionDelta(committed, observed, delta string) (int, string, bool, error) {
	if len(observed) >= len(committed) {
		return len(observed), delta, delta != "", nil
	}
	overlap := min(len(delta), len(committed)-len(observed))
	if committed[len(observed):len(observed)+overlap] != delta[:overlap] {
		return 0, "", false, fmt.Errorf("provider replay diverged at offset %d", len(observed))
	}
	if overlap == len(delta) {
		return 0, "", false, nil
	}
	return len(committed), delta[overlap:], true, nil
}
