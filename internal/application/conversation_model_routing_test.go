package application

import (
	"context"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type routingBlockModel struct {
	identity agentsdk.ConversationModelIdentity
}

func (*routingBlockModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, nil
}
func (model *routingBlockModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return model.identity
}
func (*routingBlockModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 32_000}
}
func (*routingBlockModel) ConversationModelDefaultReasoningEffort() string { return "" }
func (*routingBlockModel) ConversationModelMaxOutputTokens() int           { return 1024 }
func (*routingBlockModel) EstimateConversationInputTokens(agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return harnessports.NewTokenEstimate(10, 10, false)
}
func (*routingBlockModel) EstimateConversationStepInputTokens(agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return harnessports.NewTokenEstimate(10, 10, false)
}

func routingModelRegistry(t *testing.T, models map[string]agentsdk.ConversationModel) (*conversationModelRegistry, *conversationModelAdmissionController) {
	t.Helper()
	resources := make(map[string]ConversationModelResourcePolicy, len(models)+1)
	resources["default"] = ConversationModelResourcePolicy{MaxConcurrent: 1, CircuitFailureThreshold: 2, CircuitOpenDuration: time.Second}
	for key := range models {
		resources[key] = resources["default"]
	}
	defaultModel := &routingBlockModel{identity: agentsdk.ConversationModelIdentity{Provider: "trusted", Protocol: "responses", Model: "default", Fingerprint: "default-v1"}}
	registry, err := compileConversationModelRegistryWithResources(defaultModel, nil, models, nil, nil, resources, 1)
	if err != nil {
		t.Fatal(err)
	}
	controller, err := newConversationModelAdmissionController(registry, &modelAdmissionClockFixture{now: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatal(err)
	}
	return registry, controller
}

func TestConversationModelRouterSelectsByPolicyCapabilityAndCurrentCapacity(t *testing.T) {
	toolModel := func(key string) agentsdk.ConversationModel {
		return &capabilityTestModel{
			identity:     agentsdk.ConversationModelIdentity{Provider: "trusted", Protocol: "responses", Model: key, Fingerprint: key + "-v1"},
			capabilities: agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64_000, StructuredOutput: true, ReasoningEfforts: []string{"high"}},
			defaultLevel: "high",
		}
	}
	registry, admissions := routingModelRegistry(t, map[string]agentsdk.ConversationModel{"first": toolModel("first"), "second": toolModel("second")})
	router, err := newConversationModelRouter(registry, ConversationModelPolicy{PreferredKeys: []string{"first", "second"}, AllowedProviders: []string{"host", "trusted"}}, admissions)
	if err != nil {
		t.Fatal(err)
	}
	route, effort, err := router.route(nil, "default", "", conversationModelRoutingRequirements{RequireToolUse: true, RequireStructured: true, MinContextTokens: 48_000, MaxOutputTokens: 512})
	if err != nil || route.descriptor.Key != "first" || route.reason != "enterprise_preference" || effort != "high" {
		t.Fatalf("route=%+v effort=%q err=%v", route, effort, err)
	}
	first, _ := registry.registration("first")
	permit, err := admissions.begin(first.control)
	if err != nil {
		t.Fatal(err)
	}
	defer permit.complete(nil)
	route, _, err = router.route(nil, "default", "", conversationModelRoutingRequirements{RequireToolUse: true})
	if err != nil || route.descriptor.Key != "second" {
		t.Fatalf("capacity-aware route=%+v err=%v", route, err)
	}
}

func TestConversationModelRouterRejectsPolicyAndCapabilityBeforeInvocation(t *testing.T) {
	registry, admissions := routingModelRegistry(t, nil)
	router, err := newConversationModelRouter(registry, ConversationModelPolicy{AllowedKeys: []string{"default"}}, admissions)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err = router.route(&agentsdk.ConversationModelRequestSelection{Key: "missing"}, "default", "", conversationModelRoutingRequirements{}); conversationModelFailureCode(err, "") != "agent_model_policy_denied" {
		t.Fatalf("policy denial=%v", err)
	}
	for name, requirements := range map[string]conversationModelRoutingRequirements{
		"tool_use":          {RequireToolUse: true},
		"structured":        {RequireStructured: true},
		"context_window":    {MinContextTokens: 64_000},
		"max_output_tokens": {MaxOutputTokens: 2_048},
	} {
		t.Run(name, func(t *testing.T) {
			if _, _, routeErr := router.route(nil, "default", "", requirements); conversationModelFailureCode(routeErr, "") != "agent_model_capability_unsupported" {
				t.Fatalf("capability rejection=%v", routeErr)
			}
		})
	}
}

func TestConversationModelSelectionRequiresCompiledControlPlane(t *testing.T) {
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{model: &routingBlockModel{identity: agentsdk.ConversationModelIdentity{Provider: "trusted", Protocol: "responses", Model: "default", Fingerprint: "v1"}}}})
	if _, err := service.resolveConversationModelSelection(nil, "default", ""); conversationModelFailureCode(err, "") != "agent_model_router_unavailable" {
		t.Fatalf("selection bypassed the compiled Model router: %v", err)
	}
}

func TestConversationModelRoutingDecisionFreezesRetryWithoutSwitchingModel(t *testing.T) {
	model := &routingBlockModel{identity: agentsdk.ConversationModelIdentity{Provider: "trusted", Protocol: "responses", Model: "default", Fingerprint: "v1"}}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{}})
	bindConversationModelControlPlaneForTest(t, service, model, nil)
	registration, ok := service.models.registration("default")
	if !ok {
		t.Fatal("default Model registration is missing")
	}
	for _, scenario := range []struct {
		name    string
		attempt int
		reason  string
	}{
		{name: "initial", attempt: 1, reason: "run_snapshot"},
		{name: "retry", attempt: 2, reason: "retry_snapshot"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			decision, err := service.conversationModelRoutingDecision(registration.control.Model, registration.control, agentsdk.ConversationModelAttempt{Number: scenario.attempt})
			if err != nil || !decision.Valid(registration.control) || decision.Reason != scenario.reason || decision.SelectedKey != "default" || decision.FallbackFrom != "" {
				t.Fatalf("routing decision=%+v err=%v", decision, err)
			}
		})
	}
	tampered := registration.control.Model
	tampered.Key = "other"
	if _, err := service.conversationModelRoutingDecision(tampered, registration.control, agentsdk.ConversationModelAttempt{Number: 2}); err == nil {
		t.Fatal("retry switched away from the Run-frozen Model")
	}
}
