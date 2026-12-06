package integration_test

import agentsdk "github.com/domainry/domainry-agent-sdk"

func authorizeConversationToolsFixture(requests []agentsdk.ConversationToolRequest, decide func(agentsdk.ConversationToolRequest) agentsdk.ConversationToolAuthorization) ([]agentsdk.ConversationToolAuthorization, []error, error) {
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(requests))
	for index, request := range requests {
		authorizations[index] = decide(request)
	}
	return authorizations, make([]error, len(requests)), nil
}
