package application

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type capabilityTestModel struct {
	identity     agentsdk.ConversationModelIdentity
	capabilities agentsdk.ConversationModelCapabilities
	defaultLevel string
	noToolLevel  string
	noToolMax    int
}

type unmeteredContextModel struct{}

func (*unmeteredContextModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, nil
}
func (*unmeteredContextModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64000}
}
func (*unmeteredContextModel) ConversationModelDefaultReasoningEffort() string { return "" }
func (*unmeteredContextModel) ConversationModelMaxOutputTokens() int           { return 4096 }

func (m *capabilityTestModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return m.identity
}
func (m *capabilityTestModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return m.capabilities
}
func (m *capabilityTestModel) ConversationModelDefaultReasoningEffort() string { return m.defaultLevel }
func (m *capabilityTestModel) ConversationModelNoToolReasoningEffort() string  { return m.noToolLevel }
func (m *capabilityTestModel) ConversationModelNoToolMaxOutputTokens() int     { return m.noToolMax }
func (m *capabilityTestModel) GenerateConversation(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, nil
}
func (m *capabilityTestModel) StreamConversationStep(context.Context, agentsdk.ConversationStepRequest, func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	return agentsdk.ConversationStepResult{}, nil
}
func (*capabilityTestModel) ConversationModelMaxOutputTokens() int { return 1024 }
func (*capabilityTestModel) EstimateConversationInputTokens(in agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return harnessports.NewTokenEstimate(len(raw), len(raw), false)
}
func (*capabilityTestModel) EstimateConversationStepInputTokens(in agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	raw, err := json.Marshal(in)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return harnessports.NewTokenEstimate(len(raw), len(raw), false)
}

func bindConversationModelControlPlaneForTest(t *testing.T, service *ConversationService, defaultModel agentsdk.ConversationModel, models map[string]agentsdk.ConversationModel) {
	t.Helper()
	registry, err := compileConversationModelRegistryWithResources(defaultModel, nil, models, nil, nil, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	admissions, err := newConversationModelAdmissionController(registry, conversationModelWallClock{})
	if err != nil {
		t.Fatal(err)
	}
	router, err := newConversationModelRouter(registry, ConversationModelPolicy{}, admissions)
	if err != nil {
		t.Fatal(err)
	}
	service.model = defaultModel
	service.models = registry
	service.modelAdmissions = admissions
	service.modelRouter = router
}

func TestConversationModelSelectionFreezesCapabilitiesAndIgnoresMutableSource(t *testing.T) {
	model := &capabilityTestModel{
		identity:     agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "v1"},
		capabilities: agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{"low", "high"}},
		defaultLevel: "low",
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{model: model, options: ConversationOptions{ContextBytes: 100000}}})
	bindConversationModelControlPlaneForTest(t, service, model, nil)
	selection, err := service.resolveConversationModelSelection(&agentsdk.ConversationModelRequestSelection{Key: "default", ReasoningEffort: "high"}, "default", "")
	if err != nil || selection.Identity != model.identity || selection.ReasoningEffort != "high" || selection.Capabilities.ContextTokenLimit != 64000 {
		t.Fatalf("selection was not frozen: %+v %v", selection, err)
	}
	ctx, err := service.selectConversationTaskModel(t.Context(), selection)
	if err != nil || service.conversationContextLimit(ctx) != 100000 || service.conversationModel(ctx) != model {
		t.Fatalf("selection was not applied: %v", err)
	}
	model.capabilities.ContextTokenLimit = 128000
	if _, err = service.selectConversationTaskModel(t.Context(), selection); err != nil {
		t.Fatalf("mutable source changed the compiled registry: %v", err)
	}
	tampered := *selection
	tampered.Capabilities.ContextTokenLimit = 128000
	if _, err = service.selectConversationTaskModel(t.Context(), &tampered); conversationModelFailureCode(err, "") != "model_changed" {
		t.Fatalf("tampered frozen selection was accepted: %v", err)
	}
}

func TestConversationStepBudgetPolicyNarrowsOnlyInitialNoToolSteps(t *testing.T) {
	model := &capabilityTestModel{
		identity:     agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "step-budget-v1"},
		capabilities: agentsdk.ConversationModelCapabilities{ReasoningEfforts: []string{"high", "low"}},
		defaultLevel: "high", noToolLevel: "low", noToolMax: 256,
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{model: model}})
	bindConversationModelControlPlaneForTest(t, service, model, nil)
	policy, err := service.conversationStepBudgetPolicy("default")
	if err != nil {
		t.Fatal(err)
	}
	noTool, err := policy.forStep(agentsdk.ConversationStepRequest{}, "high", 4096)
	if err != nil || noTool.reasoningEffort != "low" || noTool.maxOutputTokens != 256 {
		t.Fatalf("no-Tool step did not use the narrow policy: %+v err=%v", noTool, err)
	}
	tool, err := policy.forStep(agentsdk.ConversationStepRequest{Tools: []agentsdk.ConversationToolDefinition{{Key: "read"}}}, "high", 4096)
	if err != nil || tool.reasoningEffort != "high" || tool.maxOutputTokens != 1024 {
		t.Fatalf("Tool step did not retain the default policy: %+v err=%v", tool, err)
	}
	selectedLow, err := policy.forStep(agentsdk.ConversationStepRequest{Tools: []agentsdk.ConversationToolDefinition{{Key: "read"}}}, "low", 4096)
	if err != nil || selectedLow.reasoningEffort != "low" || selectedLow.maxOutputTokens != 1024 {
		t.Fatalf("Agent-selected default reasoning was ignored: %+v err=%v", selectedLow, err)
	}
	correction, err := policy.forStep(agentsdk.ConversationStepRequest{OutputCorrection: &agentsdk.ConversationOutputCorrection{Kind: agentsdk.ConversationOutputCorrectionInteractiveContract}}, "high", 4096)
	if err != nil || correction.reasoningEffort != "high" || correction.maxOutputTokens != 1024 {
		t.Fatalf("correction step did not retain the default policy: %+v err=%v", correction, err)
	}
}

func TestConversationModelRegistryRejectsInvalidNoToolStepBudget(t *testing.T) {
	for _, limit := range []int{1024, 2048} {
		model := &capabilityTestModel{
			identity:     agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "step-budget-invalid"},
			capabilities: agentsdk.ConversationModelCapabilities{ReasoningEfforts: []string{"high"}},
			defaultLevel: "high", noToolLevel: "low", noToolMax: limit,
		}
		if _, err := compileConversationModelRegistry(model, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "models.default.step_budget") {
			t.Fatalf("invalid no-Tool step budget %d compiled: %v", limit, err)
		}
	}
}

func TestConversationModelRegistryCompilationReportsEveryInvalidEntryDeterministically(t *testing.T) {
	invalid := &capabilityTestModel{capabilities: agentsdk.ConversationModelCapabilities{ContextTokenLimit: 1}}
	err := compileConversationModelRegistrations(invalid, invalid, map[string]agentsdk.ConversationModel{
		"default": invalid,
		"missing": nil,
		"invalid": invalid,
	})
	if err == nil {
		t.Fatal("invalid Model registry compiled")
	}
	want := []string{`models["default"]`, `models["missing"]`, "models.default", "models.invalid", "models.planning"}
	previous := -1
	for _, diagnostic := range want {
		position := strings.Index(err.Error(), diagnostic)
		if position < 0 || position <= previous {
			t.Fatalf("Model registry diagnostics are missing or unstable at %q: %v", diagnostic, err)
		}
		previous = position
	}
}

func TestConversationModelRegistryRejectsTokenCapabilityWithoutEstimator(t *testing.T) {
	if _, err := describeConversationModel("unmetered", &unmeteredContextModel{}); err == nil || !strings.Contains(err.Error(), "agent_model_context_budget_invalid") {
		t.Fatalf("token context capability compiled without a pure estimator: %v", err)
	}
}

func TestConversationModelRegistryFreezesControlPlaneAndDoesNotReadSourceMapAtRuntime(t *testing.T) {
	model := &capabilityTestModel{
		identity:     agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "v1"},
		capabilities: agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64000, StructuredOutput: true, ReasoningEfforts: []string{"low"}},
		defaultLevel: "low",
	}
	source := map[string]agentsdk.ConversationModel{"reasoner": model}
	price := agentsdk.ConversationModelPrice{Currency: "CNY", InputPerMillion: 2, OutputPerMillion: 4, Basis: "fixture", UpdatedAt: time.Now().UTC()}
	registry, err := compileConversationModelRegistry(nil, nil, source, map[string]agentsdk.ConversationModelPrice{"reasoner": price})
	if err != nil {
		t.Fatal(err)
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{models: registry}})
	delete(source, "reasoner")
	model.capabilities.ContextTokenLimit = 128000

	control, err := service.conversationModelControl("reasoner")
	if err != nil {
		t.Fatal(err)
	}
	if control.Model.Capabilities.ContextTokenLimit != 64000 || control.FactoryVersion == "" || control.RegistryVersion != registry.version ||
		control.ResourceClass == "" || control.TokenEstimator == "" || !control.SupportsBlock || !control.SupportsStream || !control.SupportsToolUse ||
		!control.SupportsStructured || control.Price == nil || control.Price.Currency != "CNY" {
		t.Fatalf("compiled Model control descriptor changed or is incomplete: %+v", control)
	}
	control.Model.Capabilities.ReasoningEfforts[0] = "mutated"
	again, err := service.conversationModelControl("reasoner")
	if err != nil || again.Model.Capabilities.ReasoningEfforts[0] != "low" {
		t.Fatalf("returned Model control descriptor aliased registry state: %+v err=%v", again, err)
	}
}

func TestConversationModelRegistryCompilesExactCacheBillingPrice(t *testing.T) {
	model := &capabilityTestModel{
		identity:     agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "v1"},
		capabilities: agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64000, ReasoningEfforts: []string{"low"}}, defaultLevel: "low",
	}
	billing := map[string]ConversationModelBillingPrice{"reasoner": {
		Currency: "usd", InputMicrosPerMillion: 2_000_000, OutputMicrosPerMillion: 4_000_000,
		CacheReadMicrosPerMillion: 500_000, CacheWriteMicrosPerMillion: 3_000_000,
		Basis: "provider tariff 2026-12", UpdatedAt: time.UnixMilli(100).UTC(),
	}}
	registry, err := compileConversationModelRegistryWithResources(nil, nil, map[string]agentsdk.ConversationModel{"reasoner": model}, nil, billing, nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	registration, ok := registry.registration("reasoner")
	price := registration.control.BillingPrice
	if !ok || price == nil || price.Currency() != "USD" || price.CacheReadMicrosPerMillion() != 500_000 || price.CacheWriteMicrosPerMillion() != 3_000_000 {
		t.Fatalf("compiled billing price=%+v registration=%t", price, ok)
	}
	billing["reasoner"] = ConversationModelBillingPrice{}
	again, ok := registry.registration("reasoner")
	if !ok || again.control.BillingPrice == nil || !again.control.BillingPrice.Equal(*price) {
		t.Fatalf("compiled billing price aliased source map: %+v", again.control.BillingPrice)
	}
	if _, err = compileConversationModelRegistryWithResources(nil, nil, map[string]agentsdk.ConversationModel{"reasoner": model}, nil, map[string]ConversationModelBillingPrice{"missing": billing["missing"]}, nil, 1); err == nil || !strings.Contains(err.Error(), `billing_prices["missing"]`) {
		t.Fatalf("unknown billing price registration accepted: %v", err)
	}
}

func TestConversationModelRegistryCompilesVersionedIdentityForMinimalHostPort(t *testing.T) {
	model := conversationModelFuncForControlPlane(func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
		return agentsdk.ConversationModelResult{}, nil
	})
	registry, err := compileConversationModelRegistry(model, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	registration, ok := registry.registration("default")
	identity := registration.control.Model.Identity
	if !ok || identity.Provider != "host" || identity.Protocol != "conversation" || identity.Model != "default" || len(identity.Fingerprint) != 64 {
		t.Fatalf("minimal Model port did not receive a versioned control identity: %+v", registration.control)
	}
	partial := &capabilityTestModel{identity: agentsdk.ConversationModelIdentity{Provider: "partial"}}
	if _, err = compileConversationModelRegistry(partial, nil, nil, nil); err == nil || !strings.Contains(err.Error(), "agent_model_identity_invalid") {
		t.Fatalf("partial Model identity was accepted: %v", err)
	}
}

type conversationModelFuncForControlPlane func(context.Context, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error)

func (function conversationModelFuncForControlPlane) GenerateConversation(ctx context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return function(ctx, request)
}

func TestConversationContextLimitDoesNotCompareTokensDirectlyToBytes(t *testing.T) {
	model := &capabilityTestModel{
		identity:     agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "chat_completions", Model: "compact", Fingerprint: "v1"},
		capabilities: agentsdk.ConversationModelCapabilities{ContextTokenLimit: 4096},
	}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{model: model, options: ConversationOptions{ContextBytes: 100000}}})
	if got := service.conversationContextLimit(t.Context()); got != 100000 {
		t.Fatalf("context byte limit=%d, want independent byte limit 100000", got)
	}
}

func TestConversationModelSelectionRejectsUnsupportedReasoning(t *testing.T) {
	model := &capabilityTestModel{identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "reasoner", Fingerprint: "v1"}, capabilities: agentsdk.ConversationModelCapabilities{ReasoningEfforts: []string{"low"}}}
	service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{model: model}})
	bindConversationModelControlPlaneForTest(t, service, model, nil)
	if _, err := service.resolveConversationModelSelection(&agentsdk.ConversationModelRequestSelection{Key: "default", ReasoningEffort: "high"}, "default", ""); conversationModelFailureCode(err, "") != "reasoning_effort_unsupported" {
		t.Fatalf("unsupported effort was accepted: %v", err)
	}
}

func TestConversationAgentRecheckPreservesIndependentTaskModelSelection(t *testing.T) {
	service, repo, _, authority := discoveryFixture()
	agentModel := &capabilityTestModel{identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "agent-model", Fingerprint: "agent-v1"}}
	taskModel := &capabilityTestModel{identity: agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "task-model", Fingerprint: "task-v1"}}
	service.options.AgentModels = map[string]agentsdk.ConversationModel{"agent-model": agentModel, "task-model": taskModel}
	bindConversationModelControlPlaneForTest(t, service, nil, service.options.AgentModels)
	repo.agents = append(repo.agents, agentsdk.ConversationAgent{ID: "specialist", Name: "Specialist", Instructions: "Work", ModelKey: "agent-model", Enabled: true, Revision: 1, MaxConcurrent: 1})

	snapshot, err := service.freezeConversationAgent(t.Context(), "specialist", authority)
	if err != nil {
		t.Fatal(err)
	}
	selection, err := service.resolveConversationModelSelection(&agentsdk.ConversationModelRequestSelection{Key: "task-model"}, "agent-model", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, err := service.selectConversationTaskModel(t.Context(), selection)
	if err != nil {
		t.Fatal(err)
	}
	ctx, err = service.selectConversationAgent(ctx, snapshot, authority)
	if err != nil || selectedConversationAgent(ctx) != snapshot || selectedConversationModel(ctx).Key != "task-model" || service.conversationModel(ctx) != taskModel {
		t.Fatalf("Agent recheck replaced or rejected the task model: %v", err)
	}
}

func TestSourceOwnedAgentDefinitionExecutesWithoutMutableAgentCopy(t *testing.T) {
	service, _, _, authority := discoveryFixture()
	definition := agentsdk.AgentSchema{
		Key: "enterprise-assistant", Version: "v1", Name: "Enterprise assistant",
		Instructions: "Use governed evidence.", Tools: []string{"calculate"},
		ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 7, MaxToolCalls: 3},
	}
	service.options.AgentDefinitions = []agentsdk.AgentSchema{definition}

	snapshot, err := service.freezeConversationAgent(t.Context(), definition.Key, authority)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.ID != definition.Key || snapshot.Profile.Instructions != definition.Instructions || len(snapshot.Profile.Tools) != 1 || snapshot.Profile.Tools[0] != "calculate" || snapshot.Profile.ExecutionLimits != definition.ExecutionLimits {
		t.Fatalf("snapshot=%#v", snapshot)
	}
}
