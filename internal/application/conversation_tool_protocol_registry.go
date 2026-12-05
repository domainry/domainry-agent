package application

import (
	"encoding/json"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentdefinition "github.com/domainry/domainry-agent/internal/definition"
)

type conversationToolRepositoryCapability uint8

const (
	conversationToolRepositoryCapabilityNone conversationToolRepositoryCapability = iota
	conversationToolRepositoryCapabilityExecutionRead
	conversationToolRepositoryCapabilityResultRead
)

type conversationToolProtocolRegistration struct {
	definition              agentsdk.ConversationToolDefinition
	dedicated               bool
	protected               bool
	bindTaskCompletionInput bool
	productHostForbidden    bool
	profileSelectionBypass  bool
	availabilityBypass      bool
	repositoryCapability    conversationToolRepositoryCapability
}

type conversationToolProtocolRegistry struct {
	byKey map[string]conversationToolProtocolRegistration
}

func newConversationToolProtocolRegistry(registrations ...conversationToolProtocolRegistration) (*conversationToolProtocolRegistry, bool) {
	byKey := make(map[string]conversationToolProtocolRegistration, len(registrations))
	for _, registration := range registrations {
		key := registration.definition.Key
		if key == "" {
			return nil, false
		}
		if _, duplicate := byKey[key]; duplicate {
			return nil, false
		}
		byKey[key] = registration
	}
	return &conversationToolProtocolRegistry{byKey: byKey}, true
}

func mustConversationToolProtocolRegistry(registrations ...conversationToolProtocolRegistration) *conversationToolProtocolRegistry {
	registry, ok := newConversationToolProtocolRegistry(registrations...)
	if !ok {
		panic("invalid standard Conversation Tool protocol registry")
	}
	return registry
}

func standardConversationToolProtocolRegistry() *conversationToolProtocolRegistry {
	registrations := []conversationToolProtocolRegistration{
		{definition: agentsdk.ConversationTaskCompletionSubmitTool(), dedicated: true, bindTaskCompletionInput: true},
		{definition: agentsdk.ConversationExecutionReadDefinition(), dedicated: true, protected: true, repositoryCapability: conversationToolRepositoryCapabilityExecutionRead},
		{definition: agentsdk.ConversationToolResultReadDefinition(), dedicated: true, protected: true, repositoryCapability: conversationToolRepositoryCapabilityResultRead},
		{definition: agentsdk.ConversationPlanUpdateTool(), dedicated: true, profileSelectionBypass: true},
		{definition: agentsdk.ConversationSkillLoadTool(), profileSelectionBypass: true, availabilityBypass: true},
		{definition: agentsdk.ConversationCodeTool(), productHostForbidden: true, availabilityBypass: true},
	}
	for _, definition := range agentsdk.ConversationCodingTools() {
		registrations = append(registrations, conversationToolProtocolRegistration{definition: definition, productHostForbidden: true, availabilityBypass: true})
	}
	return mustConversationToolProtocolRegistry(registrations...)
}

func (registry *conversationToolProtocolRegistry) registration(toolKey string) (conversationToolProtocolRegistration, bool) {
	if registry == nil {
		return conversationToolProtocolRegistration{}, false
	}
	registration, found := registry.byKey[toolKey]
	return registration, found
}

func (registry *conversationToolProtocolRegistry) InputContractSchema(definition agentsdk.ConversationToolDefinition) (json.RawMessage, error) {
	registration, found := registry.registration(definition.Key)
	if !found || !registration.bindTaskCompletionInput || !sameConversationToolDefinition(definition, registration.definition) {
		return definition.InputSchema, nil
	}
	bound, err := agentsdk.ConversationTaskCompletionSubmitToolForData(nil)
	if err != nil {
		return nil, err
	}
	return bound.InputSchema, nil
}

func (registry *conversationToolProtocolRegistry) DefinitionValid(definition agentsdk.ConversationToolDefinition) bool {
	registration, found := registry.registration(definition.Key)
	return !found || !registration.protected || sameConversationToolDefinition(definition, registration.definition)
}

func (registry *conversationToolProtocolRegistry) Dedicated(definition agentsdk.ConversationToolDefinition) bool {
	registration, found := registry.registration(definition.Key)
	if !found || !registration.dedicated {
		return false
	}
	if registration.bindTaskCompletionInput {
		// completion_submit is specialized from the task's frozen data contract.
		// Its code-owned input schema and matching model instruction may vary;
		// every executable property still matches startup registration exactly.
		// Runtime preparation validates submitted data against the frozen task
		// schema again.
		normalized := cloneRegisteredConversationTool(definition)
		normalized.InputSchema = append(json.RawMessage(nil), registration.definition.InputSchema...)
		normalized.Description = registration.definition.Description
		return sameConversationToolDefinition(normalized, registration.definition)
	}
	return sameRegisteredConversationToolDefinition(registry, definition, registration.definition)
}

func (registry *conversationToolProtocolRegistry) DedicatedKey(toolKey string) bool {
	registration, found := registry.registration(toolKey)
	return found && registration.dedicated
}

func (registry *conversationToolProtocolRegistry) ProductHostForbidden(toolKey string) bool {
	registration, found := registry.registration(toolKey)
	return found && registration.productHostForbidden
}

func (registry *conversationToolProtocolRegistry) ProfileSelectionBypass(toolKey string) bool {
	registration, found := registry.registration(toolKey)
	return found && registration.profileSelectionBypass
}

func (registry *conversationToolProtocolRegistry) AvailabilityBypass(toolKey string) bool {
	registration, found := registry.registration(toolKey)
	return found && registration.availabilityBypass
}

func (registry *conversationToolProtocolRegistry) ProfileSelects(profile *agentdefinition.Profile, toolKey string) bool {
	if profile == nil {
		return true
	}
	for _, selected := range profile.Tools {
		if selected == toolKey {
			return true
		}
	}
	return false
}

func (registry *conversationToolProtocolRegistry) RepositoryAvailable(ports *conversationRepositoryPorts, toolKey string) bool {
	registration, found := registry.registration(toolKey)
	if !found {
		return true
	}
	if ports == nil {
		return false
	}
	switch registration.repositoryCapability {
	case conversationToolRepositoryCapabilityNone:
		return true
	case conversationToolRepositoryCapabilityExecutionRead:
		return ports.execution.read != nil
	case conversationToolRepositoryCapabilityResultRead:
		return ports.sources.results != nil
	default:
		return false
	}
}

func (registry *conversationToolProtocolRegistry) RepositoryUnavailableCode(toolKey string) string {
	registration, found := registry.registration(toolKey)
	if !found {
		return "tool_repository_unavailable"
	}
	switch registration.repositoryCapability {
	case conversationToolRepositoryCapabilityExecutionRead:
		return "execution_read_unavailable"
	case conversationToolRepositoryCapabilityResultRead:
		return "result_read_unavailable"
	default:
		return "tool_repository_unavailable"
	}
}
