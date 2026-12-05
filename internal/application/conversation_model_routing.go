package application

import (
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

type conversationModelRoutingRequirements struct {
	RequireStream     bool
	RequireToolUse    bool
	RequireStructured bool
	MinContextTokens  int
	MaxOutputTokens   int
}

type conversationModelRoute struct {
	descriptor agentsdk.ConversationModelDescriptor
	reason     string
}

type conversationModelRouter struct {
	registry   *conversationModelRegistry
	policy     *enterpriseconversation.CompiledModelSelectionPolicy
	admissions *conversationModelAdmissionController
}

func (service *ConversationService) conversationModelPolicyVersion(control enterpriseconversation.ModelControlDescriptor) string {
	if service != nil && service.modelRouter != nil && service.modelRouter.policy != nil {
		return service.modelRouter.policy.Version()
	}
	return control.RegistryVersion
}

func newConversationModelRouter(registry *conversationModelRegistry, policy enterpriseconversation.ModelSelectionPolicy, admissions *conversationModelAdmissionController) (*conversationModelRouter, error) {
	if registry == nil || admissions == nil {
		return nil, fmt.Errorf("Conversation Model router requires registry and admission controller")
	}
	compiled, err := enterpriseconversation.CompileModelSelectionPolicy(policy, registry.controls())
	if err != nil {
		return nil, err
	}
	if _, hasDefault := registry.registration("default"); hasDefault && !compiled.Allows("default") {
		return nil, fmt.Errorf("Conversation Model policy denies the registered default model")
	}
	return &conversationModelRouter{registry: registry, policy: compiled, admissions: admissions}, nil
}

func (router *conversationModelRouter) route(request *agentsdk.ConversationModelRequestSelection, fallbackKey, fallbackEffort string, requirements conversationModelRoutingRequirements) (conversationModelRoute, string, error) {
	if router == nil || router.registry == nil || router.policy == nil || router.admissions == nil {
		return conversationModelRoute{}, "", fmt.Errorf("Conversation Model router is unavailable")
	}
	effort := strings.ToLower(strings.TrimSpace(fallbackEffort))
	explicitKey := ""
	if request != nil {
		explicitKey = strings.TrimSpace(request.Key)
		effort = strings.ToLower(strings.TrimSpace(request.ReasoningEffort))
	}
	if fallbackKey = strings.TrimSpace(fallbackKey); fallbackKey == "" {
		fallbackKey = "default"
	}
	var candidates []string
	reason := "enterprise_preference"
	switch {
	case explicitKey != "":
		candidates, reason = []string{explicitKey}, "explicit_request"
	case fallbackKey != "default":
		candidates, reason = []string{fallbackKey}, "agent_preference"
	default:
		candidates = router.policy.CandidateKeys(fallbackKey)
		if len(candidates) == 1 && candidates[0] == fallbackKey {
			reason = "default"
		}
	}
	if len(candidates) == 0 {
		return conversationModelRoute{}, "", conversationFailure("forbidden", "agent_model_policy_denied")
	}
	var policyDenied, rejected, reasoningRejected bool
	for _, key := range candidates {
		if !router.policy.Allows(key) {
			policyDenied = true
			continue
		}
		registration, ok := router.registry.registration(key)
		if !ok {
			rejected = true
			continue
		}
		if effort != "" && (!validConversationReasoningEffort(effort) || !conversationModelDescriptorSupports(registration.control.Model, effort)) {
			reasoningRejected = true
			continue
		}
		if !conversationModelControlSatisfies(registration.control, effort, requirements) {
			rejected = true
			continue
		}
		if !router.admissions.selectable(registration.control) {
			continue
		}
		selectedEffort := effort
		if selectedEffort == "" {
			selectedEffort = registration.control.Model.DefaultReasoningEffort
		}
		descriptor := registration.control.Model
		descriptor.DefaultReasoningEffort = selectedEffort
		return conversationModelRoute{descriptor: descriptor, reason: reason}, selectedEffort, nil
	}
	if policyDenied {
		return conversationModelRoute{}, "", conversationFailure("forbidden", "agent_model_policy_denied")
	}
	if reasoningRejected && !rejected {
		return conversationModelRoute{}, "", conversationFailure("bad_request", "reasoning_effort_unsupported")
	}
	if rejected {
		return conversationModelRoute{}, "", conversationFailure("bad_request", "agent_model_capability_unsupported")
	}
	return conversationModelRoute{}, "", conversationFailure("unavailable", "agent_model_capacity_unavailable")
}

func conversationModelControlSatisfies(control enterpriseconversation.ModelControlDescriptor, effort string, requirements conversationModelRoutingRequirements) bool {
	if !control.Valid() || requirements.MinContextTokens < 0 || requirements.MaxOutputTokens < 0 {
		return false
	}
	if effort != "" && (!validConversationReasoningEffort(effort) || !conversationModelDescriptorSupports(control.Model, effort)) {
		return false
	}
	if requirements.RequireStream && !control.SupportsStream || requirements.RequireToolUse && !control.SupportsToolUse || requirements.RequireStructured && !control.SupportsStructured {
		return false
	}
	if requirements.MinContextTokens > 0 && (control.Model.Capabilities.ContextTokenLimit == 0 || control.Model.Capabilities.ContextTokenLimit < requirements.MinContextTokens) {
		return false
	}
	return requirements.MaxOutputTokens == 0 || control.MaxOutputTokens > 0 && control.MaxOutputTokens >= requirements.MaxOutputTokens
}
