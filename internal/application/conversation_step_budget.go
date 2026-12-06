package application

import (
	"fmt"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// conversationModelNoToolStepPolicyProvider is an optional model capability.
// Primitive return values keep the provider Adapter independent from the
// Application package while the compiled policy remains an immutable value
// object owned by the model registry.
type conversationModelNoToolStepPolicyProvider interface {
	ConversationModelNoToolReasoningEffort() string
	ConversationModelNoToolMaxOutputTokens() int
}

type conversationStepBudget struct {
	reasoningEffort string
	maxOutputTokens int
}

// conversationStepBudgetPolicy is compiled once per registered model. The
// default budget applies to Tool-capable, required-Tool and correction steps;
// the narrower budget is eligible only for an initial step with no Tool
// catalog. Selection happens before the request is persisted, so retries and
// recovery never change effort or budget after observing a failure.
type conversationStepBudgetPolicy struct {
	defaultMaxOutputTokens int
	noToolReasoningEffort  string
	noToolMaxOutputTokens  int
}

func compileConversationStepBudgetPolicy(model agentsdk.ConversationModel, descriptor agentsdk.ConversationModelDescriptor, maxOutputTokens int) (conversationStepBudgetPolicy, error) {
	policy := conversationStepBudgetPolicy{defaultMaxOutputTokens: maxOutputTokens}
	provider, configured := model.(conversationModelNoToolStepPolicyProvider)
	if !configured {
		return policy, nil
	}
	effort := strings.ToLower(strings.TrimSpace(provider.ConversationModelNoToolReasoningEffort()))
	limit := provider.ConversationModelNoToolMaxOutputTokens()
	if effort != "" {
		if !validConversationReasoningEffort(effort) || !conversationModelDescriptorSupports(descriptor, effort) {
			return conversationStepBudgetPolicy{}, fmt.Errorf("no-Tool reasoning effort is unsupported")
		}
		policy.noToolReasoningEffort = effort
	}
	// When present, this limit must actually narrow the provider ceiling. The
	// registry validates generic host models too, so an Adapter cannot bypass
	// the invariant by returning an equal limit through the optional interface.
	if limit < 0 || (limit > 0 && maxOutputTokens > 0 && limit >= maxOutputTokens) {
		return conversationStepBudgetPolicy{}, fmt.Errorf("no-Tool output token limit is invalid")
	}
	if limit > 0 {
		policy.noToolMaxOutputTokens = limit
	}
	return policy, nil
}

func (policy conversationStepBudgetPolicy) forStep(input agentsdk.ConversationStepRequest, defaultReasoningEffort string, fallbackMaxOutputTokens int) (conversationStepBudget, error) {
	budget := conversationStepBudget{reasoningEffort: defaultReasoningEffort, maxOutputTokens: policy.defaultMaxOutputTokens}
	if len(input.Tools) == 0 && !input.RequireToolCall && input.OutputCorrection == nil {
		if policy.noToolReasoningEffort != "" {
			budget.reasoningEffort = policy.noToolReasoningEffort
		}
		if policy.noToolMaxOutputTokens > 0 {
			budget.maxOutputTokens = policy.noToolMaxOutputTokens
		}
	}
	if budget.maxOutputTokens == 0 {
		budget.maxOutputTokens = fallbackMaxOutputTokens
	}
	if budget.maxOutputTokens < 1 {
		return conversationStepBudget{}, fmt.Errorf("conversation step output token limit is unavailable")
	}
	return budget, nil
}

func (s *conversationModelUseCases) conversationStepBudgetPolicy(key string) (conversationStepBudgetPolicy, error) {
	if key == "" {
		key = "default"
	}
	if s != nil && s.models != nil {
		registration, ok := s.models.registration(key)
		if !ok {
			return conversationStepBudgetPolicy{}, conversationFailure("bad_request", "agent_model_unavailable")
		}
		return registration.stepBudget, nil
	}
	model := s.conversationModelByKey(key)
	descriptor, err := s.conversationModelDescriptor(key)
	if err != nil {
		return conversationStepBudgetPolicy{}, err
	}
	maxOutputTokens := 0
	if limiter, ok := model.(agentsdk.ConversationModelOutputLimiter); ok {
		maxOutputTokens = limiter.ConversationModelMaxOutputTokens()
	}
	policy, err := compileConversationStepBudgetPolicy(model, descriptor, maxOutputTokens)
	if err != nil {
		return conversationStepBudgetPolicy{}, conversationFailure("bad_request", "agent_model_step_budget_invalid")
	}
	return policy, nil
}
