package agentevalsqlite

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

const evaluationSourceAuthorizationLimit = 256

// authorizeStaticEvaluationSources is one in-memory collection operation for
// the file-isolated evaluation deployment. Its current policy is the exact
// code-owned tool definition set supplied by the scenario; it never adapts the
// batch by calling a single-item authorization method in a loop.
func authorizeStaticEvaluationSources(
	ctx context.Context,
	itemIDs []string,
	requests []agentsdk.ConversationToolRequest,
	results []agentsdk.ConversationToolResult,
	definitions []agentsdk.ConversationToolDefinition,
	revision string,
) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, nil, err
	}
	if len(itemIDs) != len(requests) || len(itemIDs) != len(results) || len(itemIDs) > evaluationSourceAuthorizationLimit {
		return nil, nil, nil, nil, fmt.Errorf("evaluation source authorization batch is invalid")
	}
	current := make(map[string]string, len(definitions))
	for _, definition := range definitions {
		key := definition.Key + "\x00" + definition.Version
		if definition.Key == "" || definition.Version == "" || current[key] != "" {
			return nil, nil, nil, nil, fmt.Errorf("evaluation source authorization definitions are invalid")
		}
		digest, err := enterpriseconversation.ToolDefinitionDigest(definition)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("canonicalize evaluation source authorization definition %q: %w", definition.Key, err)
		}
		current[key] = string(digest)
	}

	resultIDs := append([]string(nil), itemIDs...)
	available := make([]bool, len(itemIDs))
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(itemIDs))
	itemErrors := make([]error, len(itemIDs))
	seen := make(map[string]struct{}, len(itemIDs))
	for index, itemID := range itemIDs {
		request, result := requests[index], results[index]
		if itemID == "" {
			itemErrors[index] = fmt.Errorf("evaluation source authorization item ID is empty")
			continue
		}
		if _, exists := seen[itemID]; exists {
			itemErrors[index] = fmt.Errorf("evaluation source authorization item ID is duplicated")
			continue
		}
		seen[itemID] = struct{}{}
		expected := current[request.Definition.Key+"\x00"+request.Definition.Version]
		if request.Call.Name == "" || request.Call.Name != request.Definition.Key || expected == "" {
			itemErrors[index] = fmt.Errorf("evaluation source tool identity is not current")
			continue
		}
		actual, err := enterpriseconversation.ToolDefinitionDigest(request.Definition)
		if err != nil {
			itemErrors[index] = fmt.Errorf("canonicalize stored evaluation source definition: %w", err)
			continue
		}
		if string(actual) != expected {
			itemErrors[index] = fmt.Errorf("evaluation source tool definition changed")
			continue
		}
		if result.Status != "completed" || result.ErrorCode != "" {
			itemErrors[index] = fmt.Errorf("evaluation source result is not reusable")
			continue
		}
		available[index] = true
		authorizations[index] = agentsdk.ConversationToolAuthorization{Granted: true, Revision: revision}
	}
	return resultIDs, available, authorizations, itemErrors, nil
}

func (tools *evidenceProgressTools) AuthorizeConversationSourceRecords(ctx context.Context, itemIDs []string, requests []agentsdk.ConversationToolRequest, results []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	return authorizeStaticEvaluationSources(ctx, itemIDs, requests, results, evidenceProgressToolDefinitions(), "eval-evidence-source-v1")
}

func (tools *disagreementResolutionTools) AuthorizeConversationSourceRecords(ctx context.Context, itemIDs []string, requests []agentsdk.ConversationToolRequest, results []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	if tools == nil {
		return nil, nil, nil, nil, fmt.Errorf("disagreement resolution tools are unavailable")
	}
	return authorizeStaticEvaluationSources(ctx, itemIDs, requests, results, tools.definitions, "eval-disagreement-source-v2")
}

func (host *humanAttentionHost) AuthorizeConversationSourceRecords(ctx context.Context, itemIDs []string, requests []agentsdk.ConversationToolRequest, results []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	if host == nil {
		return nil, nil, nil, nil, fmt.Errorf("human attention source authorizer is unavailable")
	}
	return authorizeStaticEvaluationSources(ctx, itemIDs, requests, results, []agentsdk.ConversationToolDefinition{host.definition}, "eval-human-attention-source-v1")
}
