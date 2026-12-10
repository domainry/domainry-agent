package application

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/definition"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

type conversationHarnessRawConfig struct {
	options ConversationOptions
}

// conversationHarnessConfigLoader owns only defensive loading/copying of the
// complete raw deployment input. It does not invent defaults, resolve
// references, or publish a partially validated configuration.
type conversationHarnessConfigLoader struct{}

func newConversationHarnessConfigLoader() conversationHarnessConfigLoader {
	return conversationHarnessConfigLoader{}
}

func (conversationHarnessConfigLoader) Load(options ConversationOptions) (conversationHarnessRawConfig, error) {
	diagnostics := make([]error, 0)
	copyJSON := func(path string, source, destination any) {
		raw, err := json.Marshal(source)
		if err == nil {
			err = json.Unmarshal(raw, destination)
		}
		if err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("%s: copy raw configuration: %w", path, err))
		}
	}

	options.AgentModels = cloneConversationConfigMap(options.AgentModels)
	options.AgentModelPrices = cloneConversationConfigMap(options.AgentModelPrices)
	options.AgentModelBillingPrices = cloneConversationConfigMap(options.AgentModelBillingPrices)
	options.AgentModelResources = cloneConversationConfigMap(options.AgentModelResources)
	options.AgentModelPolicy.AllowedKeys = append([]string(nil), options.AgentModelPolicy.AllowedKeys...)
	options.AgentModelPolicy.PreferredKeys = append([]string(nil), options.AgentModelPolicy.PreferredKeys...)
	options.AgentModelPolicy.AllowedProviders = append([]string(nil), options.AgentModelPolicy.AllowedProviders...)
	options.AgentModelPolicy.AllowedProtocols = append([]string(nil), options.AgentModelPolicy.AllowedProtocols...)
	options.ToolDefinitions = cloneRegisteredConversationTools(options.ToolDefinitions)
	options.ContextSources = append([]agentsdk.ConversationContextSource(nil), options.ContextSources...)
	options.MemoryProviders = append([]agentsdk.MemoryContextProvider(nil), options.MemoryProviders...)
	options.LifecyclePolicies = append([]ConversationLifecyclePolicyRegistration(nil), options.LifecyclePolicies...)
	options.LifecycleObservers = append([]ConversationLifecycleObserverRegistration(nil), options.LifecycleObservers...)

	if options.AgentDefinitions != nil {
		var copied []agentsdk.AgentSchema
		copyJSON("agents", options.AgentDefinitions, &copied)
		options.AgentDefinitions = copied
	}
	if options.Agent != nil {
		var copied agentsdk.AgentSchema
		copyJSON("agent", options.Agent, &copied)
		options.Agent = &copied
	}
	if options.Skills != nil {
		var copied []agentsdk.SkillSchema
		copyJSON("skills", options.Skills, &copied)
		options.Skills = copied
	}
	if len(diagnostics) != 0 {
		return conversationHarnessRawConfig{}, errors.Join(diagnostics...)
	}
	return conversationHarnessRawConfig{options: options}, nil
}

type compiledConversationHarnessConfig struct {
	options          ConversationOptions
	modelRetryPolicy agentharness.RetryPolicy
}

// conversationHarnessConfigCompiler is a pure startup compiler. Defaults,
// bounds, reference-independent validation and canonical ordering happen here;
// repository/host assembly consumes only its compiled output.
type conversationHarnessConfigCompiler struct{}

func newConversationHarnessConfigCompiler() conversationHarnessConfigCompiler {
	return conversationHarnessConfigCompiler{}
}

func (conversationHarnessConfigCompiler) Compile(raw conversationHarnessRawConfig, capacityEnabled bool) (compiledConversationHarnessConfig, error) {
	options := raw.options
	if options.ReleaseDigest == "" {
		options.ReleaseDigest = agentharness.DevelopmentReleaseDigest()
	}
	applyConversationContextDefault(&options)
	if options.MaxInputBytes == 0 {
		options.MaxInputBytes = 16384
	}
	if options.MaxOutputBytes == 0 {
		options.MaxOutputBytes = 8192
	}
	if options.SummaryBytes == 0 {
		options.SummaryBytes = 4096
	}
	if options.Workers == 0 {
		options.Workers = 2
	}
	if options.Lease == 0 {
		options.Lease = 30 * time.Second
	}
	if options.Poll == 0 {
		options.Poll = time.Second
	}
	if options.CancellationPoll == 0 {
		options.CancellationPoll = min(250*time.Millisecond, options.Lease/3)
	}
	if options.RunTimeout == 0 {
		options.RunTimeout = 5 * time.Minute
	}
	if options.ExternalCallTimeout == 0 {
		options.ExternalCallTimeout = min(2*time.Minute, options.RunTimeout)
	}
	if options.RunPlanningTimeout == 0 {
		options.RunPlanningTimeout = 10 * time.Second
	}
	if options.MaxModelAttempts == 0 {
		options.MaxModelAttempts = 3
	}
	if options.ModelRetryBaseDelay == 0 {
		options.ModelRetryBaseDelay = 250 * time.Millisecond
	}
	if options.ModelRetryMaxDelay == 0 {
		options.ModelRetryMaxDelay = 30 * time.Second
	}
	if options.ModelRetryMaxElapsed == 0 {
		options.ModelRetryMaxElapsed = options.RunTimeout
	}
	if options.ModelRetryJitterBasisPoints == 0 {
		options.ModelRetryJitterBasisPoints = 2_000
	}
	if options.InteractionTTL == 0 {
		options.InteractionTTL = 24 * time.Hour
	}
	if options.MaxSteps == 0 {
		options.MaxSteps = 12
	}
	if options.MaxToolCalls == 0 {
		options.MaxToolCalls = agentharness.DefaultMaxToolCalls
	}
	if options.MaxParallelTools == 0 {
		options.MaxParallelTools = 4
	}
	if options.MaxArgumentBytes == 0 {
		options.MaxArgumentBytes = 16 * 1024
	}
	if capacityEnabled {
		if options.MaxQueuedPerUser == 0 {
			options.MaxQueuedPerUser = 8
		}
		if options.MaxQueuedPerTenant == 0 {
			options.MaxQueuedPerTenant = max(128, options.Workers*16)
		}
		defaultTenantRunning := max(1, options.Workers-1)
		if options.MaxRunningPerUser == 0 {
			options.MaxRunningPerUser = min(2, defaultTenantRunning)
		}
		if options.MaxRunningPerTenant == 0 {
			options.MaxRunningPerTenant = defaultTenantRunning
		}
	}

	diagnostics := make([]error, 0)
	if !options.ReleaseDigest.Valid() {
		diagnostics = append(diagnostics, fmt.Errorf("release_digest: invalid Release Manifest digest"))
	}
	if options.RunPlanningTimeout < time.Millisecond || options.RunPlanningTimeout > 5*time.Minute {
		diagnostics = append(diagnostics, fmt.Errorf("run_planning_timeout: invalid duration"))
	}
	if options.InteractionTTL < time.Millisecond || options.InteractionTTL > 7*24*time.Hour {
		diagnostics = append(diagnostics, fmt.Errorf("interaction_ttl: invalid duration"))
	}
	if options.MaxSteps < 1 || options.MaxSteps > 256 || options.MaxToolCalls < 1 || options.MaxToolCalls > 64 || options.MaxArgumentBytes < 1 || options.MaxArgumentBytes > 1024*1024 || options.MaxParallelTools < 1 || options.MaxParallelTools > 16 {
		diagnostics = append(diagnostics, fmt.Errorf("execution_limits: invalid bounds"))
	}
	minimumSummaryContext := int64(options.MaxInputBytes) + int64(options.SummaryBytes) + int64(len(conversationSummarySystem)) + 1024
	if options.ContextBytes < 4096 || options.MaxInputBytes < 1 || options.MaxOutputBytes < 1 || options.SummaryBytes < 256 || minimumSummaryContext >= int64(options.ContextBytes) || options.Workers < 1 || options.Workers > maxRunExecutionWorkers || options.Lease < 300*time.Millisecond || options.Poll <= 0 || options.CancellationPoll < 25*time.Millisecond || options.CancellationPoll > options.Lease/2 || options.RunTimeout <= 0 || options.ExternalCallTimeout <= 0 || options.ExternalCallTimeout > 5*time.Minute {
		diagnostics = append(diagnostics, fmt.Errorf("runtime_limits: invalid bounds"))
	}
	if !capacityEnabled && (options.MaxQueuedPerUser != 0 || options.MaxQueuedPerTenant != 0 || options.MaxRunningPerUser != 0 || options.MaxRunningPerTenant != 0) {
		diagnostics = append(diagnostics, fmt.Errorf("capacity_limits: capacity persistence is unavailable"))
	}
	if len(options.AgentDefinitions) > 64 {
		diagnostics = append(diagnostics, fmt.Errorf("agents: too many definitions"))
	}
	skillKeys := make(map[string]int, len(options.Skills))
	for index, skill := range options.Skills {
		if first, duplicate := skillKeys[skill.Key]; duplicate {
			diagnostics = append(diagnostics, fmt.Errorf("skills[%d].key: duplicate %q first declared at skills[%d]", index, skill.Key, first))
			continue
		}
		skillKeys[skill.Key] = index
		if err := definition.ValidateSkill(skill); err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("skills[%d].%s: %w", index, skill.Key, err))
		}
	}
	agentKeys := make(map[string]int, len(options.AgentDefinitions))
	for index, agent := range options.AgentDefinitions {
		if first, duplicate := agentKeys[agent.Key]; duplicate {
			diagnostics = append(diagnostics, fmt.Errorf("agents[%d].key: duplicate %q first declared at agents[%d]", index, agent.Key, first))
			continue
		}
		agentKeys[agent.Key] = index
		if _, err := definition.CompileProfile(agent, options.Skills, agent.Tools); err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("agents[%d].%s: %w", index, agent.Key, err))
		}
	}
	if options.Agent != nil {
		if _, err := definition.CompileProfile(*options.Agent, options.Skills, options.Agent.Tools); err != nil {
			diagnostics = append(diagnostics, fmt.Errorf("agent.%s: %w", options.Agent.Key, err))
		}
	}
	if err := prepareConversationContextSources(&options); err != nil {
		diagnostics = append(diagnostics, fmt.Errorf("context_sources: %w", err))
	}
	modelRetryPolicy, err := compileConversationModelRetryPolicy(options)
	if err != nil {
		diagnostics = append(diagnostics, fmt.Errorf("model_retry_policy: %w", err))
	}
	if len(diagnostics) != 0 {
		return compiledConversationHarnessConfig{}, errors.Join(diagnostics...)
	}
	return compiledConversationHarnessConfig{options: options, modelRetryPolicy: modelRetryPolicy}, nil
}

func cloneConversationConfigMap[K comparable, V any](source map[K]V) map[K]V {
	if source == nil {
		return nil
	}
	out := make(map[K]V, len(source))
	for key, value := range source {
		out[key] = value
	}
	return out
}

func cloneRegisteredConversationTools(source []agentsdk.ConversationToolDefinition) []agentsdk.ConversationToolDefinition {
	if source == nil {
		return nil
	}
	out := make([]agentsdk.ConversationToolDefinition, len(source))
	for index, definition := range source {
		out[index] = cloneRegisteredConversationTool(definition)
	}
	return out
}
