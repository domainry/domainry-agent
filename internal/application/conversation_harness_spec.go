package application

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

var errConversationHarnessSpecInvalid = errors.New("Conversation HarnessSpec invalid")

// conversationHarnessSpecCompiler is the single cross-registry startup
// compiler. The existing domain-specific compilers remain responsible for
// their own contracts; this compiler proves that their immutable outputs agree
// before any worker can observe the service.
type conversationHarnessSpecCompiler struct{}

func newConversationHarnessSpecCompiler() conversationHarnessSpecCompiler {
	return conversationHarnessSpecCompiler{}
}

func (conversationHarnessSpecCompiler) Compile(service *ConversationService) (agentharness.HarnessSpec, error) {
	if service == nil || service.models == nil || service.registeredTools == nil || service.interactionRegistry == nil || service.effectRegistry == nil || !service.handlerDigest.Valid() {
		return agentharness.HarnessSpec{}, errors.Join(errConversationHarnessSpecInvalid, fmt.Errorf("compiled registries are incomplete"))
	}
	effects, err := service.effectRegistry.Snapshot()
	if err != nil {
		return agentharness.HarnessSpec{}, errors.Join(errConversationHarnessSpecInvalid, fmt.Errorf("read Effect Registry snapshot: %w", err))
	}
	components := make([]agentharness.HarnessComponentSpec, 0, 16+len(service.options.AgentDefinitions)+len(service.options.Skills)+len(service.models.keys)+len(service.registeredTools.definitions)+len(service.options.ContextSources)+len(effects.Descriptors()))
	diagnostics := make([]error, 0)
	appendComponent := func(path string, kind agentharness.HarnessComponentKind, key, version string, value any, requires []agentharness.HarnessComponentRef, capabilities ...string) {
		digest, digestErr := conversationHarnessPayloadDigest(value)
		if digestErr != nil {
			diagnostics = append(diagnostics, fmt.Errorf("%s: encode descriptor: %w", path, digestErr))
			return
		}
		components = append(components, agentharness.HarnessComponentSpec{
			Path: path, Kind: kind, Key: key, Version: version, PayloadDigest: digest,
			Requires: append([]agentharness.HarnessComponentRef(nil), requires...), Capabilities: append([]string(nil), capabilities...),
		})
	}

	handlerDescriptors := effects.Descriptors()
	handlers := make(map[string]harnessports.EffectDescriptor, len(handlerDescriptors))
	for index, descriptor := range handlerDescriptors {
		identity := conversationHarnessIdentity(descriptor.HandlerKey(), descriptor.Version())
		handlers[identity] = descriptor
		capabilities := []string{
			"effect-kind:" + string(descriptor.Kind()),
			"idempotency:" + string(descriptor.Idempotency()),
			"mutability:" + string(descriptor.Mutability()),
			"resource-pool:" + string(descriptor.ResourcePool()),
		}
		if descriptor.SupportsBatchPrepare() {
			capabilities = append(capabilities, "batch-prepare:v1")
		}
		if descriptor.SupportsBatchExecute() {
			capabilities = append(capabilities, "batch-execute:v1")
		}
		appendComponent(fmt.Sprintf("handlers[%d]", index), agentharness.HarnessComponentHandler, descriptor.HandlerKey(), descriptor.Version(), descriptor, nil, capabilities...)
	}

	modelRefs := make([]agentharness.HarnessComponentRef, 0, len(service.models.keys))
	for _, key := range service.models.keys {
		registration, found := service.models.registration(key)
		if !found {
			diagnostics = append(diagnostics, fmt.Errorf("models.%s: compiled registration is missing", key))
			continue
		}
		version := strings.TrimSpace(registration.control.Model.Identity.Fingerprint)
		if version == "" {
			version = registration.control.RegistryVersion
		}
		ref := agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentModel, Key: key, Version: version}
		modelRefs = append(modelRefs, ref)
		handlerKey, handlerErr := enterpriseconversation.ModelEffectHandlerKey(registration.control)
		if handlerErr != nil {
			diagnostics = append(diagnostics, fmt.Errorf("models.%s: compile Effect Handler identity: %w", key, handlerErr))
			continue
		}
		handlerRef := agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentHandler, Key: handlerKey, Version: "1"}
		appendComponent("models."+key, agentharness.HarnessComponentModel, key, version, registration.control, []agentharness.HarnessComponentRef{handlerRef},
			"factory:"+registration.control.FactoryVersion, "registry:"+registration.control.RegistryVersion)
	}

	toolDefinitions := service.registeredTools.definitionsCopy()
	toolVersions := make(map[string]string, len(toolDefinitions))
	for _, definition := range toolDefinitions {
		toolVersions[definition.Key] = definition.Version
	}
	skillVersions := make(map[string]string, len(service.options.Skills))
	for index, skill := range service.options.Skills {
		path := fmt.Sprintf("skills[%d]", index)
		if first, duplicate := skillVersions[skill.Key]; duplicate {
			diagnostics = append(diagnostics, fmt.Errorf("%s: duplicate Skill key %q already registered at version %q", path, skill.Key, first))
			continue
		}
		skillVersions[skill.Key] = skill.Version
		requires := make([]agentharness.HarnessComponentRef, 0, len(skill.AllowedTools))
		for _, toolKey := range skill.AllowedTools {
			requires = append(requires, conversationHarnessToolRef(toolKey, toolVersions))
		}
		appendComponent(path, agentharness.HarnessComponentSkill, skill.Key, skill.Version, skill, requires, "skill-schema:v1")
	}

	interactionDescriptors := service.interactionRegistry.Descriptors()
	interactionByTool := make(map[string]enterpriseconversation.InteractionDescriptor, len(interactionDescriptors))
	for index, descriptor := range interactionDescriptors {
		interactionByTool[descriptor.ToolKey()] = descriptor
		requires := []agentharness.HarnessComponentRef(nil)
		capabilities := []string{"interaction-kind:" + descriptor.Kind(), "publication:dormant"}
		if toolVersions[descriptor.ToolKey()] == descriptor.ToolVersion() {
			requires = append(requires, agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentTool, Key: descriptor.ToolKey(), Version: descriptor.ToolVersion()})
			capabilities[1] = "publication:active"
		}
		appendComponent(fmt.Sprintf("interactions[%d]", index), agentharness.HarnessComponentInteraction, descriptor.ToolKey(), descriptor.ToolVersion(), struct {
			DefinitionDigest agentharness.Digest `json:"definition_digest"`
			Kind             string              `json:"kind"`
			Exclusive        bool                `json:"exclusive"`
		}{descriptor.DefinitionDigest(), descriptor.Kind(), descriptor.Exclusive()}, requires, capabilities...)
	}

	protocolRefs := make(map[string]agentharness.HarnessComponentRef, len(service.toolProtocols.byKey))
	protocolKeys := make([]string, 0, len(service.toolProtocols.byKey))
	for key := range service.toolProtocols.byKey {
		protocolKeys = append(protocolKeys, key)
	}
	sort.Strings(protocolKeys)
	for _, key := range protocolKeys {
		registration := service.toolProtocols.byKey[key]
		ref := agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentPolicy, Key: "tool-protocol." + key, Version: registration.definition.Version}
		protocolRefs[key] = ref
		appendComponent("tool_protocols."+key, ref.Kind, ref.Key, ref.Version, struct {
			DefinitionDigest       string                               `json:"definition_digest"`
			Dedicated              bool                                 `json:"dedicated"`
			Protected              bool                                 `json:"protected"`
			ProductHostForbidden   bool                                 `json:"product_host_forbidden"`
			ProfileSelectionBypass bool                                 `json:"profile_selection_bypass"`
			AvailabilityBypass     bool                                 `json:"availability_bypass"`
			RepositoryCapability   conversationToolRepositoryCapability `json:"repository_capability"`
		}{conversationRegisteredToolDefinitionDigest(service.toolProtocols, registration.definition), registration.dedicated, registration.protected, registration.productHostForbidden, registration.profileSelectionBypass, registration.availabilityBypass, registration.repositoryCapability}, nil, "tool-protocol:v1")
	}

	terminalRefs := make(map[string]agentharness.HarnessComponentRef, 5)
	for _, terminal := range []string{"plain_answer", "structured_answer", "route_result", "background_result", "task_completion"} {
		ref := agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentTerminal, Key: terminal, Version: "1"}
		terminalRefs[terminal] = ref
		appendComponent("terminals."+terminal, ref.Kind, ref.Key, ref.Version, struct {
			Protocol string `json:"protocol"`
		}{terminal}, nil, "terminal-protocol:v1")
	}

	for index, definition := range toolDefinitions {
		path := fmt.Sprintf("tools[%d].%s", index, definition.Key)
		var digest agentharness.Digest
		var digestErr error
		if conversationToolUsesDedicatedTerminalProtocol(service.toolProtocols, definition) {
			// completion_submit is a startup-validated template. Its data schema is
			// bound to the exact Task output contract before publication, so the
			// unbound placeholder is intentionally not an executable JSON contract.
			digest, digestErr = conversationHarnessPayloadDigest(definition)
		} else {
			digest, digestErr = enterpriseconversation.ToolDefinitionDigest(definition)
		}
		if digestErr != nil {
			diagnostics = append(diagnostics, fmt.Errorf("%s: canonical definition: %w", path, digestErr))
			continue
		}
		requires := make([]agentharness.HarnessComponentRef, 0, 3)
		capabilities := []string{"effect:" + definition.Effect, "idempotency:" + definition.Idempotency, "schema:" + string(digest)}
		if protocol, found := protocolRefs[definition.Key]; found {
			requires = append(requires, protocol)
			capabilities = append(capabilities, "handler-kind:protocol")
		}
		if interaction, found := interactionByTool[definition.Key]; found {
			requires = append(requires, agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentInteraction, Key: interaction.ToolKey(), Version: interaction.ToolVersion()})
			capabilities = append(capabilities, "handler-kind:interaction")
		}
		handlerKey := enterpriseconversation.ToolEffectHandlerKey(definition.Key)
		handlerKind := agentharness.EffectKindTool
		if definition.Key == agentsdk.ConversationCodeToolKey {
			handlerKey, handlerKind = enterpriseconversation.CodeEffectHandlerKey, agentharness.EffectKindCode
		}
		if descriptor, found := handlers[conversationHarnessIdentity(handlerKey, definition.Version)]; found {
			requires = append(requires, agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentHandler, Key: handlerKey, Version: definition.Version})
			capabilities = append(capabilities, "handler-kind:effect")
			if descriptor.Kind() != handlerKind || string(descriptor.Idempotency()) != definition.Idempotency || string(descriptor.Mutability()) != definition.Effect {
				diagnostics = append(diagnostics, fmt.Errorf("%s: Tool key/version/schema/effect/idempotency does not match Handler %s@%s", path, handlerKey, definition.Version))
			}
		} else if !conversationToolUsesDedicatedProtocol(service.toolProtocols, definition) {
			if _, interaction := interactionByTool[definition.Key]; !interaction {
				diagnostics = append(diagnostics, fmt.Errorf("%s: executable Tool has no Effect, Interaction, or dedicated protocol Handler", path))
			}
		}
		if conversationToolUsesDedicatedTerminalProtocol(service.toolProtocols, definition) {
			requires = append(requires, terminalRefs["task_completion"])
			capabilities = append(capabilities, "handler-kind:terminal")
		}
		components = append(components, agentharness.HarnessComponentSpec{
			Path: path, Kind: agentharness.HarnessComponentTool, Key: definition.Key, Version: definition.Version,
			PayloadDigest: digest, Requires: requires, Capabilities: capabilities,
		})
	}

	contextRefs := make([]agentharness.HarnessComponentRef, 0, len(service.options.ContextSources)+1)
	builtinContext := agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentContext, Key: "conversation-context", Version: "1"}
	contextRefs = append(contextRefs, builtinContext)
	appendComponent("contexts.conversation", builtinContext.Kind, builtinContext.Key, builtinContext.Version, struct {
		ContributorVersion string `json:"contributor_version"`
		ContextBytes       int    `json:"context_bytes"`
	}{conversationContextContributorVersion, service.options.ContextBytes}, nil, "authorization-current:v1", "lineage-required:v1")
	for index, source := range service.options.ContextSources {
		definition := source.ConversationContextSourceDefinition()
		ref := agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentContext, Key: definition.Key, Version: "1"}
		contextRefs = append(contextRefs, ref)
		appendComponent(fmt.Sprintf("contexts[%d].%s", index, definition.Key), ref.Kind, ref.Key, ref.Version, definition, nil,
			"refresh:"+definition.Refresh, "scope:"+definition.Scope, "trust:"+definition.Trust)
	}

	policyRequires := append(append([]agentharness.HarnessComponentRef(nil), modelRefs...), contextRefs...)
	for _, terminal := range terminalRefs {
		policyRequires = append(policyRequires, terminal)
	}
	modelPolicyVersion := "1"
	if service.modelRouter != nil && service.modelRouter.policy != nil {
		modelPolicyVersion = service.modelRouter.policy.Version()
	}
	appendComponent("policies.model-selection", agentharness.HarnessComponentPolicy, "model-selection", modelPolicyVersion, service.options.AgentModelPolicy, modelRefs, "model-selection:v1")
	lifecycleDigest := ""
	if service.lifecycleManifest != nil {
		lifecycleDigest = service.lifecycleManifest.Digest
	}
	appendComponent("policies.conversation-runtime", agentharness.HarnessComponentPolicy, "conversation-runtime", "1", struct {
		MaxSteps         int                      `json:"max_steps"`
		MaxToolCalls     int                      `json:"max_tool_calls"`
		MaxArgumentBytes int                      `json:"max_argument_bytes"`
		MaxParallelTools int                      `json:"max_parallel_tools"`
		Retry            agentharness.RetryPolicy `json:"retry"`
		LifecycleDigest  string                   `json:"lifecycle_digest,omitempty"`
		HandlerDigest    agentharness.Digest      `json:"handler_digest"`
		ReleaseDigest    agentharness.Digest      `json:"release_digest"`
	}{service.options.MaxSteps, service.options.MaxToolCalls, service.options.MaxArgumentBytes, service.options.MaxParallelTools, service.modelRetryPolicy, lifecycleDigest, service.handlerDigest, service.options.ReleaseDigest}, policyRequires, "run-policy:v1")

	for index, binding := range append(append([]conversationLifecycleBinding(nil), service.lifecyclePolicies...), service.lifecycleObservers...) {
		appendComponent(fmt.Sprintf("lifecycle[%d].%s", index, binding.snapshot.Key), agentharness.HarnessComponentPolicy,
			"lifecycle."+binding.snapshot.Key, binding.snapshot.Version, struct {
				Snapshot    agentsdk.ConversationLifecycleExtensionSnapshot `json:"snapshot"`
				Criticality agentharness.ExtensionCriticality               `json:"criticality"`
				Determinism agentharness.ExtensionDeterminism               `json:"determinism"`
			}{binding.snapshot, binding.criticality, binding.determinism}, nil, "lifecycle-"+binding.snapshot.Kind+":v1")
	}

	appendAgents := func(agents []agentsdk.AgentSchema, prefix string) {
		seen := make(map[string]string, len(agents))
		for index, agent := range agents {
			path := fmt.Sprintf("%s[%d].%s", prefix, index, agent.Key)
			if version, duplicate := seen[agent.Key]; duplicate {
				diagnostics = append(diagnostics, fmt.Errorf("%s: duplicate Agent key %q already registered at version %q", path, agent.Key, version))
				continue
			}
			seen[agent.Key] = agent.Version
			requires := make([]agentharness.HarnessComponentRef, 0, len(agent.Tools)+len(agent.SkillKeys)+1)
			for _, toolKey := range agent.Tools {
				requires = append(requires, conversationHarnessToolRef(toolKey, toolVersions))
			}
			for _, skillKey := range agent.SkillKeys {
				requires = append(requires, conversationHarnessSkillRef(skillKey, skillVersions))
			}
			requires = append(requires, agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentPolicy, Key: "conversation-runtime", Version: "1"})
			appendComponent(path, agentharness.HarnessComponentAgent, agent.Key, agent.Version, agent, requires, "agent-schema:v1")
		}
	}
	configuredAgents := append([]agentsdk.AgentSchema(nil), service.options.AgentDefinitions...)
	if service.options.Agent != nil {
		configuredAgents = append(configuredAgents, *service.options.Agent)
	}
	if len(configuredAgents) == 0 {
		requires := append([]agentharness.HarnessComponentRef(nil), policyRequires...)
		for _, tool := range toolDefinitions {
			requires = append(requires, agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentTool, Key: tool.Key, Version: tool.Version})
		}
		for _, skill := range service.options.Skills {
			requires = append(requires, agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentSkill, Key: skill.Key, Version: skill.Version})
		}
		appendComponent("agents.conversation-default", agentharness.HarnessComponentAgent, "conversation-default", "1", struct {
			Mode string `json:"mode"`
		}{"unprofiled"}, requires, "agent-default:v1")
	} else {
		appendAgents(configuredAgents, "agents")
	}

	if len(diagnostics) != 0 {
		return agentharness.HarnessSpec{}, errors.Join(append([]error{errConversationHarnessSpecInvalid}, diagnostics...)...)
	}
	spec, err := agentharness.NewHarnessSpecCompiler().Compile(components)
	if err != nil {
		return agentharness.HarnessSpec{}, errors.Join(errConversationHarnessSpecInvalid, err)
	}
	return spec, nil
}

func conversationHarnessPayloadDigest(value any) (agentharness.Digest, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return agentharness.NewDigest(raw), nil
}

func conversationHarnessIdentity(key, version string) string { return key + "@" + version }

func conversationHarnessToolRef(key string, versions map[string]string) agentharness.HarnessComponentRef {
	version := versions[key]
	if version == "" {
		version = "missing"
	}
	return agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentTool, Key: key, Version: version}
}

func conversationHarnessSkillRef(key string, versions map[string]string) agentharness.HarnessComponentRef {
	version := versions[key]
	if version == "" {
		version = "missing"
	}
	return agentharness.HarnessComponentRef{Kind: agentharness.HarnessComponentSkill, Key: key, Version: version}
}
