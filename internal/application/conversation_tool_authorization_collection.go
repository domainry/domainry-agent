package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

const conversationToolAuthorizationCollectionLimit = 256

// conversationToolAuthorizationCollection owns definition-only authorization
// for a single authority. It never emulates a collection by looping over the
// singular port: a multi-definition catalog requires a real host collection
// method, while the one-item case can use the ordinary singular contract.
type conversationToolAuthorizationCollection struct {
	authorizer agentsdk.ConversationToolAuthorizer
}

func newConversationToolAuthorizationCollection(authorizer agentsdk.ConversationToolAuthorizer) *conversationToolAuthorizationCollection {
	return &conversationToolAuthorizationCollection{authorizer: authorizer}
}

func (collection *conversationToolAuthorizationCollection) Authorize(ctx context.Context, authority agentsdk.ConversationAuthority, definitions []agentsdk.ConversationToolDefinition) ([]agentsdk.ConversationToolAuthorization, error) {
	if len(definitions) == 0 {
		return []agentsdk.ConversationToolAuthorization{}, nil
	}
	if collection == nil || collection.authorizer == nil {
		return nil, conversationFailure("unavailable", "tool_authorization_unavailable")
	}
	if len(definitions) > conversationToolAuthorizationCollectionLimit {
		return nil, conversationFailure("bad_request", "tool_authorization_batch_too_large")
	}
	requests := make([]agentsdk.ConversationToolRequest, len(definitions))
	for index, definition := range definitions {
		requests[index] = agentsdk.ConversationToolRequest{Authority: authority, Definition: cloneRegisteredConversationTool(definition)}
	}
	if batch, ok := collection.authorizer.(enterpriseconversation.ToolBatchAuthorizer); ok {
		authorizations, itemErrors, err := batch.AuthorizeConversationTools(ctx, requests)
		if err != nil {
			return nil, fmt.Errorf("authorize Conversation Tool collection: %w", err)
		}
		if len(authorizations) != len(requests) || itemErrors != nil && len(itemErrors) != len(requests) {
			return nil, conversationFailure("unavailable", "tool_authorization_batch_invalid")
		}
		for index := range authorizations {
			if itemErrors != nil && itemErrors[index] != nil {
				return nil, fmt.Errorf("authorize Conversation Tool collection item %d: %w", index, itemErrors[index])
			}
		}
		return authorizations, nil
	}
	if len(requests) != 1 {
		return nil, conversationFailure("unavailable", "tool_authorization_batch_unavailable")
	}
	authorization, err := collection.authorizer.AuthorizeConversationTool(ctx, requests[0])
	if err != nil {
		return nil, fmt.Errorf("authorize Conversation Tool collection item 0: %w", err)
	}
	return []agentsdk.ConversationToolAuthorization{authorization}, nil
}

func (collection *conversationToolAuthorizationCollection) GrantedByKey(ctx context.Context, authority agentsdk.ConversationAuthority, definitions []agentsdk.ConversationToolDefinition) (map[string]bool, error) {
	authorizations, err := collection.Authorize(ctx, authority, definitions)
	if err != nil {
		return nil, err
	}
	granted := make(map[string]bool, len(definitions))
	for index, definition := range definitions {
		granted[definition.Key] = authorizations[index].Granted
	}
	return granted, nil
}
