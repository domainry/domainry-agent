package integration_test

import (
	"encoding/json"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// integrationTokenEstimator measures the exact in-memory envelope consumed by
// deterministic integration models; those fixtures do not have a second
// provider serialization layer.
type integrationTokenEstimator struct{}

func (integrationTokenEstimator) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return integrationTokenEstimate(request)
}

func (integrationTokenEstimator) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return integrationTokenEstimate(request)
}

func integrationTokenEstimate(request any) (harnessports.TokenEstimate, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return harnessports.NewTokenEstimate(len(raw), len(raw), false)
}

func (conversationModelFunc) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return integrationTokenEstimate(request.Messages)
}

func (conversationModelFunc) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return integrationTokenEstimate(request)
}

func (conversationStreamingModelFunc) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return integrationTokenEstimate(request.Messages)
}

func (conversationStreamingModelFunc) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return integrationTokenEstimate(request)
}
