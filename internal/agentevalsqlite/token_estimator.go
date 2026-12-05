package agentevalsqlite

import (
	"encoding/json"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// fixtureTokenEstimator measures the complete in-memory request consumed by
// deterministic Eval models. They have no provider-side projection, so this is
// their actual input envelope and its byte length is a conservative token cap.
type fixtureTokenEstimator struct{}

func (fixtureTokenEstimator) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return fixtureTokenEstimate(request)
}

func (fixtureTokenEstimator) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return fixtureTokenEstimate(request)
}

func fixtureTokenEstimate(value any) (harnessports.TokenEstimate, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return harnessports.NewTokenEstimate(len(raw), len(raw), false)
}
