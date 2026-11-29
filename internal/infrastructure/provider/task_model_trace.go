package provider

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/observability"
)

func (r *ModelTaskRunner) generateTaskModel(ctx context.Context, executionID string, step int, request agentsdk.ConversationModelRequest, attempt int, finishReason string) (agentsdk.ConversationModelResult, error) {
	modelCtx, modelTrace := observability.StartModel(ctx, "agent.task.model", executionID, observability.ContentReference("model", executionID, step, attempt), request.ModelIdentity.Provider, request.ModelIdentity.Model, step, attempt)
	result, err := r.model.GenerateConversation(modelCtx, request)
	observation := observability.ModelResult{ResponseModel: result.Model, FinishReason: finishReason, Usage: result.Usage}
	if err != nil {
		failure := taskModelProviderFailure(err)
		observation.ErrorCode, observation.Usage, observation.FinishReason = failure.ErrorCode, failure.Usage, ""
	}
	modelTrace.Finish(observation, err)
	return result, err
}

func (r *ModelTaskRunner) streamTaskModel(ctx context.Context, executionID string, step int, model agentsdk.ConversationAgentModel, request agentsdk.ConversationStepRequest, attempt int, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	modelCtx, modelTrace := observability.StartModel(ctx, "agent.task.model", executionID, observability.ContentReference("model", executionID, step, attempt), request.ModelIdentity.Provider, request.ModelIdentity.Model, step, attempt)
	result, err := model.StreamConversationStep(modelCtx, request, func(event agentsdk.ConversationModelEvent) error {
		if event.Type == "tool.started" || event.Type == "text.delta" && event.Delta != "" {
			observability.RecordFirstToken(modelCtx)
		}
		return emit(event)
	})
	observation := observability.ModelResult{ResponseModel: result.Model, FinishReason: result.FinishReason, Usage: result.Usage}
	if err != nil {
		failure := taskModelProviderFailure(err)
		observation.ErrorCode, observation.Usage, observation.FinishReason = failure.ErrorCode, failure.Usage, ""
	}
	modelTrace.Finish(observation, err)
	return result, err
}
