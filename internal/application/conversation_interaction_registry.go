package application

import (
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

const conversationInputInteractionToolKey = "ask_user"

func assembleConversationInteractionRegistry() (*enterpriseconversation.InteractionRegistry, error) {
	var definition agentsdk.ConversationToolDefinition
	for _, candidate := range agentPersonalConversationTools() {
		if candidate.Key == conversationInputInteractionToolKey {
			if definition.Key != "" {
				return nil, fmt.Errorf("duplicate Conversation input interaction definition")
			}
			definition = candidate
		}
	}
	if definition.Key == "" {
		return nil, fmt.Errorf("Conversation input interaction definition is missing")
	}
	handler, err := enterpriseconversation.NewInputInteractionHandler(definition)
	if err != nil {
		return nil, fmt.Errorf("assemble Conversation input Interaction Handler: %w", err)
	}
	registry, err := enterpriseconversation.NewInteractionRegistry(handler)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation Interaction Registry: %w", err)
	}
	return registry, nil
}
