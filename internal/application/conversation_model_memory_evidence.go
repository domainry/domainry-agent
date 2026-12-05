package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

// collectConversationModelMemoryEvidence invokes one optional provider batch
// after a successful model call. The SDK Memory receipts are selection facts;
// only this separate port may declare adoption or exact tokenizer counts.
func collectConversationModelMemoryEvidence(
	ctx context.Context,
	model agentsdk.ConversationModel,
	request enterpriseconversation.ModelEffectRequest,
	result *agentsdk.ConversationModelResult,
	stepResult *agentsdk.ConversationStepResult,
) (*enterpriseconversation.ModelMemoryEvidenceClaims, error) {
	provider, ok := model.(enterpriseconversation.ModelMemoryEvidenceProvider)
	if !ok {
		return nil, nil
	}
	selected, err := enterpriseconversation.SelectedModelMemoryIdentities(request)
	if err != nil {
		return nil, fmt.Errorf("resolve frozen Memory identities for model evidence: %w", err)
	}
	if len(selected) == 0 || request.Memory == nil {
		return nil, nil
	}
	evidenceRequest := enterpriseconversation.ModelMemoryEvidenceRequest{
		Mode: request.Mode, ModelIdentity: request.Control.Model.Identity,
		Selected: selected, Result: result, StepResult: stepResult,
	}
	if request.Request != nil {
		baseline, baselineErr := conversationModelMemoryBaseline(*request.Request, *request.Memory)
		if baselineErr != nil {
			return nil, fmt.Errorf("compile model Memory baseline: %w", baselineErr)
		}
		full := *request.Request
		evidenceRequest.Full, evidenceRequest.Baseline = enterpriseconversation.ModelMemoryInput{Request: &full}, enterpriseconversation.ModelMemoryInput{Request: &baseline}
	} else if request.Step != nil {
		baseline, baselineErr := conversationStepMemoryBaseline(*request.Step, *request.Memory)
		if baselineErr != nil {
			return nil, fmt.Errorf("compile model Memory step baseline: %w", baselineErr)
		}
		full := *request.Step
		evidenceRequest.Full, evidenceRequest.Baseline = enterpriseconversation.ModelMemoryInput{Step: &full}, enterpriseconversation.ModelMemoryInput{Step: &baseline}
	}
	if !evidenceRequest.Valid() {
		return nil, fmt.Errorf("compile model Memory evidence request: %w", enterpriseconversation.ErrModelEffectInvalid)
	}
	claims, err := provider.CollectConversationMemoryEvidence(ctx, evidenceRequest)
	if err != nil {
		return nil, fmt.Errorf("collect model Memory evidence: %w", err)
	}
	if !claims.Valid() {
		return nil, fmt.Errorf("collect model Memory evidence: %w", enterpriseconversation.ErrModelEffectInvalid)
	}
	return &claims, nil
}

func conversationModelMemoryBaseline(full agentsdk.ConversationModelRequest, selection enterpriseconversation.ModelMemorySelection) (agentsdk.ConversationModelRequest, error) {
	wantLocator := "memory-snapshot:" + selection.SnapshotID
	messages := make([]agentsdk.ConversationModelMessage, 0, len(full.Messages)-1)
	removed := 0
	for _, message := range full.Messages {
		fragment, err := agentharness.DecodeContextDataFragment([]byte(message.Content))
		if err == nil && message.Role == agentharness.ContextDataRole && fragment.Origin().Locator == wantLocator && fragment.Origin().Revision == selection.ContentHash {
			removed++
			continue
		}
		messages = append(messages, message)
	}
	if removed != 1 {
		return agentsdk.ConversationModelRequest{}, fmt.Errorf("frozen Memory context fragment count is %d, expected 1", removed)
	}
	baseline := full
	baseline.Messages = messages
	baseline.MemoryContext = nil
	return baseline, nil
}

func conversationStepMemoryBaseline(full agentsdk.ConversationStepRequest, selection enterpriseconversation.ModelMemorySelection) (agentsdk.ConversationStepRequest, error) {
	wantLocator := "memory-snapshot:" + selection.SnapshotID
	messages := make([]agentsdk.ConversationStepMessage, 0, len(full.Messages)-1)
	removed := 0
	for _, message := range full.Messages {
		fragment, err := agentharness.DecodeContextDataFragment([]byte(message.Content))
		if err == nil && message.Role == agentharness.ContextDataRole && fragment.Origin().Locator == wantLocator && fragment.Origin().Revision == selection.ContentHash {
			removed++
			continue
		}
		messages = append(messages, message)
	}
	if removed != 1 {
		return agentsdk.ConversationStepRequest{}, fmt.Errorf("frozen Memory context fragment count is %d, expected 1", removed)
	}
	baseline := full
	baseline.Messages = messages
	return baseline, nil
}
