package integration_test

import (
	"encoding/json"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

func conversationContextPayload(content, contextType string, payload any) (agentharness.ContextFragment, bool) {
	var envelope agentharness.ContextObjectEnvelope
	var header struct {
		ContextType string `json:"context_type"`
	}
	if json.Unmarshal([]byte(content), &envelope) != nil ||
		json.Unmarshal([]byte(content), &header) != nil ||
		header.ContextType != contextType ||
		json.Unmarshal([]byte(content), payload) != nil {
		return agentharness.ContextFragment{}, false
	}
	return envelope.Fragment(), true
}

func principalInputText(message agentsdk.ConversationStepMessage) (string, bool) {
	if message.Role != "user" {
		return "", false
	}
	var payload struct {
		Messages []struct {
			SourceRole string `json:"source_role"`
			Content    string `json:"content"`
		} `json:"messages"`
	}
	fragment, ok := conversationContextPayload(message.Content, "principal_input", &payload)
	if !ok || len(payload.Messages) != 1 || payload.Messages[0].SourceRole != "user" ||
		fragment.Kind() != agentharness.ContextKindInput ||
		fragment.Trust() != agentharness.ContextTrustUntrustedData ||
		fragment.Origin().Class != agentharness.ContextOriginPrincipalInput {
		return "", false
	}
	return payload.Messages[0].Content, true
}

func interactionAnswerText(message agentsdk.ConversationStepMessage) (string, bool) {
	if message.Role != agentharness.ContextDataRole {
		return "", false
	}
	var payload struct {
		InputKind string `json:"input_kind"`
		Content   string `json:"content"`
	}
	fragment, ok := conversationContextPayload(message.Content, "principal_input", &payload)
	if !ok || payload.InputKind != "interaction_answer" ||
		fragment.Kind() != agentharness.ContextKindInput ||
		fragment.Trust() != agentharness.ContextTrustUntrustedData ||
		fragment.Origin().Class != agentharness.ContextOriginPrincipalInput {
		return "", false
	}
	return payload.Content, true
}
