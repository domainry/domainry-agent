package application

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

type conversationModelSelectionContextKey struct{}

type conversationModelFactoryVersionProvider interface {
	ConversationModelFactoryVersion() string
}

type conversationModelTokenEstimatorNameProvider interface {
	ConversationModelTokenEstimatorName() string
}

type conversationModelRegistration struct {
	model      agentsdk.ConversationModel
	control    enterpriseconversation.ModelControlDescriptor
	stepBudget conversationStepBudgetPolicy
}

// conversationModelRegistry is compiled once during service startup. Its map
// is never exposed and every returned descriptor is cloned, so request
// execution cannot observe later mutations to ConversationOptions maps.
type conversationModelRegistry struct {
	version string
	keys    []string
	byKey   map[string]conversationModelRegistration
}

func (registry *conversationModelRegistry) controls() []enterpriseconversation.ModelControlDescriptor {
	if registry == nil {
		return nil
	}
	out := make([]enterpriseconversation.ModelControlDescriptor, 0, len(registry.keys))
	for _, key := range registry.keys {
		if registration, ok := registry.registration(key); ok {
			out = append(out, registration.control)
		}
	}
	return out
}

func compileConversationModelRegistry(defaultModel, planningModel agentsdk.ConversationModel, models map[string]agentsdk.ConversationModel, prices map[string]agentsdk.ConversationModelPrice) (*conversationModelRegistry, error) {
	return compileConversationModelRegistryWithResources(defaultModel, planningModel, models, prices, nil, nil, 1)
}

func compileConversationModelRegistryWithResources(defaultModel, planningModel agentsdk.ConversationModel, models map[string]agentsdk.ConversationModel, prices map[string]agentsdk.ConversationModelPrice, billingPrices map[string]ConversationModelBillingPrice, resources map[string]ConversationModelResourcePolicy, defaultMaxConcurrent int) (*conversationModelRegistry, error) {
	diagnostics := make([]error, 0)
	registrations := make(map[string]agentsdk.ConversationModel, len(models)+2)
	if defaultModel != nil {
		registrations["default"] = defaultModel
	}
	if planningModel != nil {
		registrations["planning"] = planningModel
	}
	keys := make([]string, 0, len(models))
	for key := range models {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		model := models[key]
		if key == "" || key == "default" || key == "planning" || model == nil || strings.TrimSpace(key) != key || len(key) > 96 {
			diagnostics = append(diagnostics, fmt.Errorf("models[%q]: invalid registration", key))
			continue
		}
		registrations[key] = model
	}
	compiledKeys := make([]string, 0, len(registrations))
	for key := range registrations {
		compiledKeys = append(compiledKeys, key)
	}
	sort.Strings(compiledKeys)
	compiled := make(map[string]conversationModelRegistration, len(registrations))
	controls := make([]enterpriseconversation.ModelControlDescriptor, 0, len(compiledKeys))
	for _, key := range compiledKeys {
		model := registrations[key]
		factoryVersion := "conversation-model-port.v1"
		if provider, ok := model.(conversationModelFactoryVersionProvider); ok {
			factoryVersion = strings.TrimSpace(provider.ConversationModelFactoryVersion())
		}
		descriptor, err := describeConversationModel(key, model)
		if err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("models.%s: %w", key, err))
			continue
		}
		descriptor, err = compileConversationModelIdentity(descriptor, model, factoryVersion)
		if err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("models.%s: %w", key, err))
			continue
		}
		tokenEstimator := ""
		if _, ok := model.(conversationModelTokenEstimator); ok {
			tokenEstimator = "conversation-token-estimator.v1"
			if provider, named := model.(conversationModelTokenEstimatorNameProvider); named {
				tokenEstimator = strings.TrimSpace(provider.ConversationModelTokenEstimatorName())
			}
		}
		maxOutputTokens := 0
		if limiter, ok := model.(agentsdk.ConversationModelOutputLimiter); ok {
			maxOutputTokens = limiter.ConversationModelMaxOutputTokens()
		}
		stepBudget, budgetErr := compileConversationStepBudgetPolicy(model, descriptor, maxOutputTokens)
		if budgetErr != nil {
			diagnostics = append(diagnostics, fmt.Errorf("models.%s.step_budget: %w", key, budgetErr))
			continue
		}
		_, supportsReplyStream := model.(agentsdk.ConversationStreamingModel)
		_, supportsToolUse := model.(agentsdk.ConversationAgentModel)
		resourcePolicy, resourceErr := compileConversationModelResourcePolicy(resources[key], defaultMaxConcurrent)
		if resourceErr != nil {
			diagnostics = append(diagnostics, fmt.Errorf("models.%s.resources: %w", key, resourceErr))
			continue
		}
		control := enterpriseconversation.ModelControlDescriptor{
			Model: descriptor, FactoryVersion: factoryVersion,
			ResourceClass: "model." + mustConversationDigest(descriptor.Identity)[:24], TokenEstimator: tokenEstimator,
			MaxOutputTokens: maxOutputTokens, SupportsBlock: true,
			SupportsStream: supportsReplyStream || supportsToolUse, SupportsToolUse: supportsToolUse,
			SupportsStructured: descriptor.Capabilities.StructuredOutput, Resources: resourcePolicy,
		}
		if price, ok := prices[key]; ok {
			copy := price
			control.Price = &copy
		}
		if billingPrice, ok := billingPrices[key]; ok {
			compiledPrice, priceErr := billingPrice.compile()
			if priceErr != nil {
				diagnostics = append(diagnostics, fmt.Errorf("models.%s.billing_price: %w", key, priceErr))
				continue
			}
			control.BillingPrice = compiledPrice
		}
		compiled[key] = conversationModelRegistration{model: model, control: control, stepBudget: stepBudget}
		controls = append(controls, control)
	}
	priceKeys := make([]string, 0, len(prices))
	for key := range prices {
		priceKeys = append(priceKeys, key)
	}
	sort.Strings(priceKeys)
	for _, key := range priceKeys {
		price := prices[key]
		if _, exists := registrations[key]; !exists {
			diagnostics = append(diagnostics, fmt.Errorf("prices[%q]: model registration is unavailable", key))
			continue
		}
		if err := validateAgentModelPrice(key, price, models); err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("prices[%q]: %w", key, err))
		}
	}
	billingPriceKeys := make([]string, 0, len(billingPrices))
	for key := range billingPrices {
		billingPriceKeys = append(billingPriceKeys, key)
	}
	sort.Strings(billingPriceKeys)
	for _, key := range billingPriceKeys {
		if _, exists := registrations[key]; !exists {
			diagnostics = append(diagnostics, fmt.Errorf("billing_prices[%q]: model registration is unavailable", key))
		}
	}
	resourceKeys := make([]string, 0, len(resources))
	for key := range resources {
		resourceKeys = append(resourceKeys, key)
	}
	sort.Strings(resourceKeys)
	for _, key := range resourceKeys {
		if _, exists := registrations[key]; !exists {
			diagnostics = append(diagnostics, fmt.Errorf("resources[%q]: model registration is unavailable", key))
		}
	}
	if err := errors.Join(diagnostics...); err != nil {
		return nil, err
	}
	version := mustConversationDigest(controls)
	for _, key := range compiledKeys {
		registration := compiled[key]
		registration.control.RegistryVersion = version
		if !registration.control.Valid() {
			return nil, fmt.Errorf("models.%s: compiled Model control descriptor is invalid", key)
		}
		compiled[key] = registration
	}
	return &conversationModelRegistry{version: version, keys: append([]string(nil), compiledKeys...), byKey: compiled}, nil
}

func compileConversationModelResourcePolicy(policy ConversationModelResourcePolicy, defaultMaxConcurrent int) (enterpriseconversation.ModelResourcePolicy, error) {
	if defaultMaxConcurrent < 1 {
		defaultMaxConcurrent = 1
	}
	if policy.MaxConcurrent == 0 {
		policy.MaxConcurrent = defaultMaxConcurrent
	}
	if policy.CircuitFailureThreshold == 0 {
		policy.CircuitFailureThreshold = 3
	}
	if policy.CircuitOpenDuration == 0 {
		policy.CircuitOpenDuration = 30 * time.Second
	}
	compiled := enterpriseconversation.ModelResourcePolicy{
		MaxConcurrent: policy.MaxConcurrent, RequestsPerMinute: policy.RequestsPerMinute,
		CircuitFailureThreshold: policy.CircuitFailureThreshold, CircuitOpenMilliseconds: policy.CircuitOpenDuration.Milliseconds(),
	}
	if policy.CircuitOpenDuration < 0 || !compiled.Valid() {
		return enterpriseconversation.ModelResourcePolicy{}, fmt.Errorf("invalid Model resource policy")
	}
	return compiled, nil
}

func compileConversationModelIdentity(descriptor agentsdk.ConversationModelDescriptor, model agentsdk.ConversationModel, factoryVersion string) (agentsdk.ConversationModelDescriptor, error) {
	identity := descriptor.Identity
	configured := []bool{identity.Provider != "", identity.Protocol != "", identity.Model != "", identity.Fingerprint != ""}
	configuredCount := 0
	for _, present := range configured {
		if present {
			configuredCount++
		}
	}
	if configuredCount != 0 && configuredCount != len(configured) {
		return agentsdk.ConversationModelDescriptor{}, conversationFailure("bad_request", "agent_model_identity_invalid")
	}
	if configuredCount == len(configured) {
		return descriptor, nil
	}
	modelType := "unknown"
	if model != nil && reflect.TypeOf(model) != nil {
		modelType = reflect.TypeOf(model).String()
	}
	stepPolicy := struct {
		NoToolReasoningEffort string `json:"no_tool_reasoning_effort,omitempty"`
		NoToolMaxOutputTokens int    `json:"no_tool_max_output_tokens,omitempty"`
	}{}
	if provider, ok := model.(conversationModelNoToolStepPolicyProvider); ok {
		stepPolicy.NoToolReasoningEffort = strings.ToLower(strings.TrimSpace(provider.ConversationModelNoToolReasoningEffort()))
		stepPolicy.NoToolMaxOutputTokens = provider.ConversationModelNoToolMaxOutputTokens()
	}
	descriptor.Identity = agentsdk.ConversationModelIdentity{
		Provider: "host", Protocol: "conversation", Model: descriptor.Key,
		Fingerprint: mustConversationDigest(struct {
			Key            string                                 `json:"key"`
			FactoryVersion string                                 `json:"factory_version"`
			ModelType      string                                 `json:"model_type"`
			Capabilities   agentsdk.ConversationModelCapabilities `json:"capabilities"`
			StepPolicy     any                                    `json:"step_policy"`
		}{descriptor.Key, factoryVersion, modelType, descriptor.Capabilities, stepPolicy}),
	}
	return descriptor, nil
}

func compileConversationModelRegistrations(defaultModel, planningModel agentsdk.ConversationModel, models map[string]agentsdk.ConversationModel) error {
	_, err := compileConversationModelRegistry(defaultModel, planningModel, models, nil)
	return err
}

func cloneConversationModelControl(control enterpriseconversation.ModelControlDescriptor) enterpriseconversation.ModelControlDescriptor {
	control.Model.Capabilities.ReasoningEfforts = append([]string(nil), control.Model.Capabilities.ReasoningEfforts...)
	if control.Price != nil {
		price := *control.Price
		control.Price = &price
	}
	if control.BillingPrice != nil {
		price := *control.BillingPrice
		control.BillingPrice = &price
	}
	return control
}

func (registry *conversationModelRegistry) registration(key string) (conversationModelRegistration, bool) {
	if registry == nil {
		return conversationModelRegistration{}, false
	}
	if key == "" {
		key = "default"
	}
	registration, ok := registry.byKey[key]
	registration.control = cloneConversationModelControl(registration.control)
	return registration, ok
}

func (registry *conversationModelRegistry) modelKeys(includePlanning bool) []string {
	if registry == nil {
		return nil
	}
	out := make([]string, 0, len(registry.keys))
	for _, key := range registry.keys {
		if includePlanning || key != "planning" {
			out = append(out, key)
		}
	}
	return out
}

func selectedConversationModel(ctx context.Context) *agentsdk.ConversationModelSelection {
	selection, _ := ctx.Value(conversationModelSelectionContextKey{}).(*agentsdk.ConversationModelSelection)
	return selection
}

func (s *conversationModelUseCases) conversationModelByKey(key string) agentsdk.ConversationModel {
	if s != nil && s.models != nil {
		registration, ok := s.models.registration(key)
		if !ok {
			return nil
		}
		return registration.model
	}
	if key == "" || key == "default" {
		return s.model
	}
	return s.options.AgentModels[key]
}

func canonicalConversationModelCapabilities(in agentsdk.ConversationModelCapabilities) agentsdk.ConversationModelCapabilities {
	out := in
	out.ReasoningEfforts = append([]string(nil), in.ReasoningEfforts...)
	for index := range out.ReasoningEfforts {
		out.ReasoningEfforts[index] = strings.ToLower(strings.TrimSpace(out.ReasoningEfforts[index]))
	}
	sort.Strings(out.ReasoningEfforts)
	return out
}

func validConversationReasoningEffort(value string) bool {
	if value == "" || len(value) > 32 {
		return false
	}
	for _, character := range value {
		if !(character >= 'a' && character <= 'z' || character >= '0' && character <= '9' || character == '_' || character == '-') {
			return false
		}
	}
	return true
}

func (s *conversationModelUseCases) conversationModelDescriptor(key string) (agentsdk.ConversationModelDescriptor, error) {
	if key == "" {
		key = "default"
	}
	if s != nil && s.models != nil {
		registration, ok := s.models.registration(key)
		if !ok {
			return agentsdk.ConversationModelDescriptor{}, conversationFailure("bad_request", "agent_model_unavailable")
		}
		if s.modelRouter != nil && !s.modelRouter.policy.Allows(key) {
			return agentsdk.ConversationModelDescriptor{}, conversationFailure("forbidden", "agent_model_policy_denied")
		}
		return registration.control.Model, nil
	}
	model := s.conversationModelByKey(key)
	return describeConversationModel(key, model)
}

func (s *conversationModelUseCases) conversationModelControl(key string) (enterpriseconversation.ModelControlDescriptor, error) {
	if key == "" {
		key = "default"
	}
	if s != nil && s.models != nil {
		registration, ok := s.models.registration(key)
		if !ok {
			return enterpriseconversation.ModelControlDescriptor{}, conversationFailure("bad_request", "agent_model_unavailable")
		}
		if s.modelRouter != nil && !s.modelRouter.policy.Allows(key) {
			return enterpriseconversation.ModelControlDescriptor{}, conversationFailure("forbidden", "agent_model_policy_denied")
		}
		return registration.control, nil
	}
	descriptor, err := s.conversationModelDescriptor(key)
	if err != nil {
		return enterpriseconversation.ModelControlDescriptor{}, err
	}
	model := s.conversationModelByKey(key)
	maxOutputTokens := 0
	if limiter, ok := model.(agentsdk.ConversationModelOutputLimiter); ok {
		maxOutputTokens = limiter.ConversationModelMaxOutputTokens()
	}
	_, replyStream := model.(agentsdk.ConversationStreamingModel)
	_, toolUse := model.(agentsdk.ConversationAgentModel)
	control := enterpriseconversation.ModelControlDescriptor{
		Model: descriptor, FactoryVersion: "conversation-model-port.v1", RegistryVersion: mustConversationDigest(descriptor),
		ResourceClass: "model." + mustConversationDigest(descriptor.Identity)[:24], MaxOutputTokens: maxOutputTokens,
		SupportsBlock: true, SupportsStream: replyStream || toolUse, SupportsToolUse: toolUse,
		SupportsStructured: descriptor.Capabilities.StructuredOutput,
		Resources: enterpriseconversation.ModelResourcePolicy{
			MaxConcurrent: 1, CircuitFailureThreshold: 3, CircuitOpenMilliseconds: (30 * time.Second).Milliseconds(),
		},
	}
	if _, ok := model.(conversationModelTokenEstimator); ok {
		control.TokenEstimator = "conversation-token-estimator.v1"
	}
	if price, ok := s.options.AgentModelPrices[key]; ok {
		copy := price
		control.Price = &copy
	}
	if billingPrice, ok := s.options.AgentModelBillingPrices[key]; ok {
		compiledPrice, priceErr := billingPrice.compile()
		if priceErr != nil {
			return enterpriseconversation.ModelControlDescriptor{}, fmt.Errorf("compile model %q billing price: %w", key, priceErr)
		}
		control.BillingPrice = compiledPrice
	}
	if !control.Valid() {
		return enterpriseconversation.ModelControlDescriptor{}, conversationFailure("conflict", "model_changed")
	}
	return control, nil
}

func (s *conversationModelUseCases) modelControlForDescriptor(expected agentsdk.ConversationModelDescriptor) (enterpriseconversation.ModelControlDescriptor, error) {
	control, err := s.conversationModelControl(expected.Key)
	if err != nil {
		return enterpriseconversation.ModelControlDescriptor{}, err
	}
	if control.Model.Identity != expected.Identity || mustConversationDigest(control.Model.Capabilities) != mustConversationDigest(expected.Capabilities) ||
		!conversationModelDescriptorSupports(control.Model, expected.DefaultReasoningEffort) {
		return enterpriseconversation.ModelControlDescriptor{}, conversationFailure("conflict", "model_changed")
	}
	return control, nil
}

func (s *conversationModelUseCases) conversationModelPrice(key string) (agentsdk.ConversationModelPrice, bool) {
	if s != nil && s.models != nil {
		registration, ok := s.models.registration(key)
		if !ok || registration.control.Price == nil {
			return agentsdk.ConversationModelPrice{}, false
		}
		return *registration.control.Price, true
	}
	price, ok := s.options.AgentModelPrices[key]
	return price, ok
}

func describeConversationModel(key string, model agentsdk.ConversationModel) (agentsdk.ConversationModelDescriptor, error) {
	if model == nil {
		return agentsdk.ConversationModelDescriptor{}, conversationFailure("bad_request", "agent_model_unavailable")
	}
	descriptor := agentsdk.ConversationModelDescriptor{Key: key}
	if identified, ok := model.(agentsdk.ConversationAgentModel); ok {
		descriptor.Identity = identified.ConversationModelIdentity()
	}
	if declared, ok := model.(agentsdk.ConversationModelCapabilitiesProvider); ok {
		descriptor.Capabilities = canonicalConversationModelCapabilities(declared.ConversationModelCapabilities())
		descriptor.DefaultReasoningEffort = strings.ToLower(strings.TrimSpace(declared.ConversationModelDefaultReasoningEffort()))
	}
	if descriptor.Capabilities.ContextTokenLimit < 0 || descriptor.Capabilities.ContextTokenLimit > 0 && descriptor.Capabilities.ContextTokenLimit < 4096 {
		return agentsdk.ConversationModelDescriptor{}, conversationFailure("bad_request", "agent_model_capabilities_invalid")
	}
	if descriptor.Capabilities.ContextTokenLimit > 0 {
		_, estimatesTokens := model.(conversationModelTokenEstimator)
		limiter, reservesOutput := model.(agentsdk.ConversationModelOutputLimiter)
		reservedTokens := 0
		if reservesOutput {
			reservedTokens = limiter.ConversationModelMaxOutputTokens()
			if descriptor.Capabilities.ProtocolContinuation {
				reservedTokens += limiter.ConversationModelMaxOutputTokens()
			}
		}
		if !estimatesTokens || !reservesOutput || limiter.ConversationModelMaxOutputTokens() < 1 || reservedTokens >= descriptor.Capabilities.ContextTokenLimit {
			return agentsdk.ConversationModelDescriptor{}, conversationFailure("bad_request", "agent_model_context_budget_invalid")
		}
	}
	seen := map[string]bool{}
	for _, effort := range descriptor.Capabilities.ReasoningEfforts {
		if !validConversationReasoningEffort(effort) || seen[effort] {
			return agentsdk.ConversationModelDescriptor{}, conversationFailure("bad_request", "agent_model_capabilities_invalid")
		}
		seen[effort] = true
	}
	if descriptor.DefaultReasoningEffort != "" && !seen[descriptor.DefaultReasoningEffort] {
		return agentsdk.ConversationModelDescriptor{}, conversationFailure("bad_request", "agent_model_capabilities_invalid")
	}
	return descriptor, nil
}

func conversationModelDescriptorSupports(descriptor agentsdk.ConversationModelDescriptor, effort string) bool {
	return effort == "" || slices.Contains(descriptor.Capabilities.ReasoningEfforts, effort)
}

func (s *conversationModelUseCases) resolveConversationModelSelection(request *agentsdk.ConversationModelRequestSelection, fallbackKey, fallbackEffort string) (*agentsdk.ConversationModelSelection, error) {
	return s.resolveConversationModelSelectionWithRequirements(request, fallbackKey, fallbackEffort, conversationModelRoutingRequirements{})
}

func (s *conversationModelUseCases) resolveConversationModelSelectionWithRequirements(request *agentsdk.ConversationModelRequestSelection, fallbackKey, fallbackEffort string, requirements conversationModelRoutingRequirements) (*agentsdk.ConversationModelSelection, error) {
	if s == nil || s.modelRouter == nil {
		return nil, conversationFailure("unavailable", "agent_model_router_unavailable")
	}
	route, effort, err := s.modelRouter.route(request, fallbackKey, fallbackEffort, requirements)
	if err != nil {
		return nil, err
	}
	return &agentsdk.ConversationModelSelection{Key: route.descriptor.Key, ReasoningEffort: effort, Identity: route.descriptor.Identity, Capabilities: route.descriptor.Capabilities}, nil
}

func (s *conversationModelUseCases) selectConversationTaskModel(ctx context.Context, selection *agentsdk.ConversationModelSelection) (context.Context, error) {
	if selection == nil {
		return ctx, nil
	}
	descriptor, err := s.conversationModelDescriptor(selection.Key)
	if err != nil {
		return ctx, conversationFailure("conflict", "model_changed")
	}
	if descriptor.Identity != selection.Identity || mustConversationDigest(descriptor.Capabilities) != mustConversationDigest(selection.Capabilities) || !conversationModelDescriptorSupports(descriptor, selection.ReasoningEffort) {
		return ctx, conversationFailure("conflict", "model_changed")
	}
	copy := *selection
	copy.Capabilities = canonicalConversationModelCapabilities(selection.Capabilities)
	return context.WithValue(ctx, conversationModelSelectionContextKey{}, &copy), nil
}

func (s *conversationModelUseCases) currentConversationModelDescriptor(ctx context.Context) (agentsdk.ConversationModelDescriptor, error) {
	if _, ok := ctx.Value(conversationRunPlanningModelContextKey{}).(agentsdk.ConversationModel); ok {
		return s.conversationModelDescriptor("planning")
	}
	if selection := selectedConversationModel(ctx); selection != nil {
		return agentsdk.ConversationModelDescriptor{Key: selection.Key, Identity: selection.Identity, Capabilities: canonicalConversationModelCapabilities(selection.Capabilities), DefaultReasoningEffort: selection.ReasoningEffort}, nil
	}
	if agent := selectedConversationAgent(ctx); agent != nil {
		return agentsdk.ConversationModelDescriptor{Key: agent.ModelKey, Identity: agent.ModelIdentity, Capabilities: canonicalConversationModelCapabilities(agent.ModelCapabilities), DefaultReasoningEffort: agent.ReasoningEffort}, nil
	}
	return s.conversationModelDescriptor("default")
}

func (s *conversationModelUseCases) conversationContextLimit(ctx context.Context) int {
	limit := s.options.ContextBytes
	if lifecycle, ok := ctx.Value(conversationLifecycleContextLimitKey{}).(int); ok && lifecycle > 0 {
		limit = min(limit, lifecycle)
	}
	return limit
}
