package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/definition"
	"sort"
	"strconv"
	"strings"
)

type conversationAgentContextKey struct{}
type conversationAgentCatalogKey struct{}

func selectedConversationAgent(ctx context.Context) *agentsdk.ConversationAgentSnapshot {
	v, _ := ctx.Value(conversationAgentContextKey{}).(*agentsdk.ConversationAgentSnapshot)
	return v
}

func conversationProfileAllows(ctx context.Context, key string, defaults map[string]bool) bool {
	if all, _ := ctx.Value(conversationAgentCatalogKey{}).(bool); all {
		return defaults == nil || defaults[key]
	}
	if agent := selectedConversationAgent(ctx); agent != nil {
		if defaults != nil && !defaults[key] {
			return false
		}
		for _, allowed := range agent.Profile.Tools {
			if allowed == key {
				return true
			}
		}
		return false
	}
	return defaults[key]
}

func (s *conversationAgentUseCases) collaborationRepository() (persistence.ConversationCollaborationRepository, error) {
	repo := s.repositoryCapabilities().collaboration.collaboration
	if repo == nil {
		return nil, conversationFailure("unavailable", "collaboration_unavailable")
	}
	return repo, nil
}

func (s *conversationAgentUseCases) conversationModel(ctx context.Context) agentsdk.ConversationModel {
	if model, ok := ctx.Value(conversationRunPlanningModelContextKey{}).(agentsdk.ConversationModel); ok {
		return model
	}
	if selection := selectedConversationModel(ctx); selection != nil {
		return s.conversationModelByKey(selection.Key)
	}
	if agent := selectedConversationAgent(ctx); agent != nil && agent.ModelKey != "default" {
		return s.conversationModelByKey(agent.ModelKey)
	}
	return s.model
}

func (s *conversationAgentUseCases) defaultConversationAgent(ctx context.Context, a agentsdk.ConversationAuthority) (agentsdk.ConversationAgent, error) {
	ctx = context.WithValue(ctx, conversationAgentContextKey{}, (*agentsdk.ConversationAgentSnapshot)(nil))
	agent := agentsdk.ConversationAgent{OwnerUserID: a.UserID, ID: "default", Name: "默认 Agent", Instructions: conversationExecutionSystem, ModelKey: "default", Enabled: s.model != nil, MaxConcurrent: s.options.Workers, Revision: 1, Tools: []string{}, SkillKeys: []string{}}
	if s.options.Agent != nil {
		agent.Name, agent.Description, agent.Instructions = s.options.Agent.Name, s.options.Agent.Description, s.options.Agent.Instructions
		agent.Tools, agent.SkillKeys = append([]string{}, s.options.Agent.Tools...), append([]string{}, s.options.Agent.SkillKeys...)
	} else if s.options.ToolHost != nil {
		definitions, _, err := s.registeredExecutionCatalog(ctx, a)
		if err != nil {
			return agent, err
		}
		for _, d := range definitions {
			agent.Tools = append(agent.Tools, d.Key)
		}
	}
	if descriptor, err := s.conversationModelDescriptor("default"); err == nil {
		agent.ReasoningEffort = descriptor.DefaultReasoningEffort
	}
	return agent, nil
}

func (s *conversationAgentUseCases) conversationAgent(ctx context.Context, id string, a agentsdk.ConversationAuthority) (agentsdk.ConversationAgent, error) {
	if id == "" || id == "default" {
		return s.defaultConversationAgent(ctx, a)
	}
	repo, err := s.collaborationRepository()
	if err != nil {
		return agentsdk.ConversationAgent{}, err
	}
	agent, err := repo.ConversationAgent(ctx, id, a)
	if err != nil {
		var coded *agentsdk.Error
		definition, found, definitionErr := s.agentDefinition(id)
		if definitionErr != nil {
			return agent, definitionErr
		}
		if !found || !errors.As(err, &coded) || coded.Class != "not_found" {
			return agent, err
		}
		// Source-owned Agent definitions are executable profiles in their own
		// right. Interactive entrypoints bind to the exact authorized definition;
		// they must not require a user-created mutable Agent copy first.
		agent = agentsdk.ConversationAgent{
			ID: id, OwnerUserID: a.UserID, Name: definition.Name, Description: definition.Description,
			Instructions: definition.Instructions, Tools: append([]string(nil), definition.Tools...), SkillKeys: append([]string(nil), definition.SkillKeys...),
			DefinitionKey: definition.Key, DefinitionVersion: definition.Version, DefinitionDigest: mustConversationDigest(definition),
			ModelKey: "default", Enabled: true, MaxConcurrent: max(1, s.options.Workers), Revision: 1,
		}
		err = nil
	}
	if err == nil && agent.Shared {
		err = s.validateAgentSharingSubjects(ctx, a, []string{agent.OwnerUserID})
	}
	return agent, err
}

func (s *conversationAgentUseCases) ConversationAgents(ctx context.Context, a agentsdk.ConversationAuthority) (agentsdk.ConversationAgentPage, error) {
	ctx, end := s.beginCatalogEvaluation(ctx)
	defer end()
	page, err := s.conversationAgentDirectory(ctx, a)
	if err != nil {
		return page, err
	}
	match, err := s.matchConversationAgentDirectory(ctx, page, agentsdk.ConversationAgentMatchRequest{}, a)
	if err == nil {
		page.Items, err = rankConversationAgentDirectory(page.Items, match.Items)
	}
	page.Availability = match.Items
	return page, err
}

func (s *conversationAgentUseCases) conversationAgentDirectory(ctx context.Context, a agentsdk.ConversationAuthority) (agentsdk.ConversationAgentPage, error) {
	out := agentsdk.ConversationAgentPage{Items: []agentsdk.ConversationAgent{}, Tools: []agentsdk.ConversationToolDefinition{}, Models: []string{"default"}, ModelCatalog: []agentsdk.ConversationModelDescriptor{}, Complete: true}
	if err := s.authorizeCollaboration(ctx, "discover", nil, a); err != nil {
		return out, err
	}
	repo, err := s.collaborationRepository()
	if err != nil {
		return out, err
	}
	first, err := s.defaultConversationAgent(ctx, a)
	if err != nil {
		return out, err
	}
	items, err := repo.ConversationAgents(ctx, a)
	if err != nil {
		return out, err
	}
	out.Items = []agentsdk.ConversationAgent{first}
	for _, agent := range items {
		if agent.Shared {
			if err := s.validateAgentSharingSubjects(ctx, a, []string{agent.OwnerUserID}); err != nil {
				if ctx.Err() != nil {
					return out, ctx.Err()
				}
				var coded *agentsdk.Error
				if errors.As(err, &coded) && coded.Class == "forbidden" {
					continue
				}
				return out, err
			}
		}
		out.Items = append(out.Items, agent)
	}
	if s.options.ToolHost != nil {
		out.Tools, _, err = s.executionCatalog(context.WithValue(ctx, conversationAgentCatalogKey{}, true), a)
	}
	if s.models != nil {
		out.Models = s.models.modelKeys(false)
	} else {
		for key := range s.options.AgentModels {
			if key != "default" && key != "planning" {
				out.Models = append(out.Models, key)
			}
		}
	}
	sort.Strings(out.Models)
	for _, key := range out.Models {
		descriptor, descriptorErr := s.conversationModelDescriptor(key)
		if descriptorErr != nil {
			return out, descriptorErr
		}
		out.ModelCatalog = append(out.ModelCatalog, descriptor)
	}
	for _, d := range s.options.AgentDefinitions {
		out.Definitions = append(out.Definitions, agentsdk.ConversationAgentDefinition{Key: d.Key, Version: d.Version, Name: d.Name, Description: d.Description, Instructions: d.Instructions, Tools: append([]string{}, d.Tools...), SkillKeys: append([]string{}, d.SkillKeys...)})
	}
	skills, err := s.effectiveConversationSkills(ctx, a, a.UserID)
	if err != nil {
		return out, err
	}
	for _, skill := range skills {
		out.Skills = append(out.Skills, agentsdk.ConversationSkillSummaryFor(skill))
	}
	return out, err
}

func (s *conversationAgentUseCases) WriteConversationAgent(ctx context.Context, id string, in agentsdk.ConversationAgentWrite, a agentsdk.ConversationAuthority) (agentsdk.ConversationAgent, error) {
	var out agentsdk.ConversationAgent
	if err := s.authorizeCollaboration(ctx, "configure", nil, a); err != nil {
		return out, err
	}
	if err := s.prepareAgentSharing(ctx, id, &in, a); err != nil {
		return out, err
	}
	if err := s.prepareAgentExecutionBinding(ctx, in, a); err != nil {
		return out, err
	}
	in.DefinitionVersion, in.DefinitionDigest = "", ""
	if in.DefinitionKey != "" {
		d, found, err := s.agentDefinition(in.DefinitionKey)
		if err != nil {
			return out, err
		}
		if !found {
			return out, conversationFailure("bad_request", "agent_definition_unavailable")
		}
		in.DefinitionVersion, in.DefinitionDigest = d.Version, mustConversationDigest(d)
		in.Instructions, in.Tools, in.SkillKeys = d.Instructions, append([]string{}, d.Tools...), append([]string{}, d.SkillKeys...)
		if in.Description == "" {
			in.Description = d.Description
		}
	}
	if id == "default" || id != "" && !conversationKey(id) || !conversationKey(in.ClientID) || !conversationText(in.Name, 128, true) || !conversationText(in.Description, 2048, false) || !conversationText(in.Instructions, 32768, true) || in.MaxConcurrent < 1 || in.MaxConcurrent > 32 || len(in.Tools) > 128 || len(in.SkillKeys) > 32 || in.ExpectedRevision < 0 {
		return out, conversationFailure("bad_request", "agent_invalid")
	}
	if in.External != nil {
		if in.External.Protocol != agentsdk.ConversationExternalAgentProtocolV1 || in.External.Version != "1" || in.DefinitionKey != "" || len(in.Tools) != 0 || len(in.SkillKeys) != 0 || in.ModelKey != "" || in.ReasoningEffort != "" {
			return out, conversationFailure("bad_request", "external_agent_invalid")
		}
	} else if in.ModelKey == "" {
		in.ModelKey = "default"
	}
	if in.External == nil && s.conversationModelByKey(in.ModelKey) == nil {
		return out, conversationFailure("bad_request", "agent_model_unavailable")
	}
	if in.External == nil {
		descriptor, err := s.conversationModelDescriptor(in.ModelKey)
		if err != nil {
			return out, err
		}
		in.ReasoningEffort = strings.ToLower(strings.TrimSpace(in.ReasoningEffort))
		if in.ReasoningEffort == "" {
			in.ReasoningEffort = descriptor.DefaultReasoningEffort
		}
		if in.ReasoningEffort != "" && (!validConversationReasoningEffort(in.ReasoningEffort) || !conversationModelDescriptorSupports(descriptor, in.ReasoningEffort)) {
			return out, conversationFailure("bad_request", "reasoning_effort_unsupported")
		}
	}
	catalog, _, err := s.registeredExecutionCatalog(context.WithValue(ctx, conversationAgentCatalogKey{}, true), a)
	if err != nil {
		return out, err
	}
	keys := []string{}
	for _, d := range catalog {
		keys = append(keys, d.Key)
	}
	spec := agentsdk.AgentSchema{Key: "configured", Version: "1", Name: in.Name, Instructions: in.Instructions, Tools: in.Tools, SkillKeys: in.SkillKeys}
	skills, err := s.effectiveConversationSkills(ctx, a, a.UserID)
	if err != nil {
		return out, err
	}
	if _, err = definition.CompileProfile(spec, skills, keys); err != nil {
		return out, conversationFailure("bad_request", "agent_profile_invalid")
	}
	repo, err := s.collaborationRepository()
	if err != nil {
		return out, err
	}
	return repo.WriteConversationAgent(ctx, id, in, a)
}

func (s *conversationAgentUseCases) freezeConversationAgent(ctx context.Context, id string, a agentsdk.ConversationAuthority) (*agentsdk.ConversationAgentSnapshot, error) {
	agent, err := s.conversationAgent(ctx, id, a)
	if err != nil {
		return nil, err
	}
	if !agent.Enabled {
		return nil, conversationFailure("forbidden", "agent_disabled")
	}
	var capabilityDefinition *agentsdk.AgentSchema
	if agent.DefinitionKey != "" {
		definition, found, definitionErr := s.agentDefinition(agent.DefinitionKey)
		if definitionErr != nil {
			return nil, definitionErr
		}
		if !found || definition.Version != agent.DefinitionVersion || mustConversationDigest(definition) != agent.DefinitionDigest {
			return nil, conversationFailure("conflict", "agent_definition_changed")
		}
		capabilityDefinition = &definition
	}
	snapshot := &agentsdk.ConversationAgentSnapshot{ID: agent.ID, Revision: agent.Revision, ModelKey: agent.ModelKey, ReasoningEffort: agent.ReasoningEffort, External: agent.External, Profile: agentsdk.AgentSchema{Key: agent.ID, Version: strconv.FormatInt(agent.Revision, 10), Name: agent.Name, Description: agent.Description, Instructions: agent.Instructions, Tools: append([]string{}, agent.Tools...), SkillKeys: append([]string{}, agent.SkillKeys...)}}
	snapshot.OwnerUserID = agent.OwnerUserID
	if snapshot.OwnerUserID == "" {
		snapshot.OwnerUserID = a.UserID
	}
	snapshot.ExecutionSubject = executionSubject(a)
	skills, err := s.effectiveConversationSkills(ctx, a, snapshot.OwnerUserID)
	if err != nil {
		return nil, err
	}
	for _, key := range agent.SkillKeys {
		found := false
		for _, skill := range skills {
			if skill.Key == key {
				snapshot.Skills = append(snapshot.Skills, skill)
				found = true
				break
			}
		}
		if !found {
			return nil, conversationFailure("conflict", "agent_profile_changed")
		}
	}
	if err := s.applyConversationPromptConfiguration(ctx, a, snapshot); err != nil {
		return nil, err
	}
	if agent.ID == "default" && s.options.Agent != nil {
		snapshot.Profile.Version = s.options.Agent.Version
		snapshot.Profile.ExecutionLimits = s.options.Agent.ExecutionLimits
		snapshot.Profile.InteractiveOutputSchema = cloneTaskMap(s.options.Agent.InteractiveOutputSchema)
		snapshot.Profile.Config = cloneTaskMap(s.options.Agent.Config)
	}
	if capabilityDefinition != nil {
		snapshot.Profile.ExecutionLimits = capabilityDefinition.ExecutionLimits
		snapshot.Profile.InteractiveOutputSchema = cloneTaskMap(capabilityDefinition.InteractiveOutputSchema)
		snapshot.Profile.Config = cloneTaskMap(capabilityDefinition.Config)
	}
	if agent.External != nil {
		snapshot.ModelIdentity = agentsdk.ConversationModelIdentity{Provider: "external_agent", Protocol: agent.External.Protocol, Model: agent.ID, Fingerprint: mustConversationDigest(*agent.External)}
		snapshot.ModelCapabilities = agentsdk.ConversationModelCapabilities{StructuredOutput: agent.External.Capabilities.StructuredOutput, ProtocolContinuation: agent.External.Capabilities.Resume}
		snapshot.Digest = mustConversationDigest(*snapshot)
		return snapshot, nil
	}
	model := s.model
	if agent.ModelKey != "default" {
		model = s.conversationModelByKey(agent.ModelKey)
	}
	agentModel, ok := model.(agentsdk.ConversationAgentModel)
	if !ok {
		return nil, conversationFailure("unavailable", "agent_model_unavailable")
	}
	snapshot.ModelIdentity = agentModel.ConversationModelIdentity()
	descriptor, err := s.conversationModelDescriptor(agent.ModelKey)
	if err != nil {
		return nil, err
	}
	if snapshot.ReasoningEffort == "" {
		snapshot.ReasoningEffort = descriptor.DefaultReasoningEffort
	}
	if !conversationModelDescriptorSupports(descriptor, snapshot.ReasoningEffort) {
		return nil, conversationFailure("conflict", "model_changed")
	}
	snapshot.ModelCapabilities = descriptor.Capabilities
	snapshot.Digest = mustConversationDigest(*snapshot)
	return snapshot, nil
}

func (s *conversationAgentUseCases) agentDefinition(key string) (agentsdk.AgentSchema, bool, error) {
	for i := range s.options.AgentDefinitions {
		if s.options.AgentDefinitions[i].Key == key {
			raw, err := json.Marshal(s.options.AgentDefinitions[i])
			if err != nil {
				return agentsdk.AgentSchema{}, false, fmt.Errorf("copy Conversation Agent definition %q: %w", key, err)
			}
			var cloned agentsdk.AgentSchema
			if err = json.Unmarshal(raw, &cloned); err != nil {
				return agentsdk.AgentSchema{}, false, fmt.Errorf("copy Conversation Agent definition %q: %w", key, err)
			}
			return cloned, true, nil
		}
	}
	return agentsdk.AgentSchema{}, false, nil
}

func (s *conversationAgentUseCases) selectConversationAgent(ctx context.Context, snapshot *agentsdk.ConversationAgentSnapshot, a agentsdk.ConversationAuthority) (context.Context, error) {
	if snapshot == nil {
		return ctx, nil
	}
	if snapshot.ExecutionSubject != nil && *snapshot.ExecutionSubject != *executionSubject(a) {
		return ctx, conversationFailure("forbidden", "execution_subject_mismatch")
	}
	copy := *snapshot
	copy.Digest = ""
	if snapshot.Digest == "" || mustConversationDigest(copy) != snapshot.Digest {
		return ctx, conversationFailure("conflict", "agent_snapshot_invalid")
	}
	current, err := s.conversationAgent(ctx, snapshot.ID, a)
	if err != nil {
		return ctx, err
	}
	if !current.Enabled {
		return ctx, conversationFailure("forbidden", "agent_disabled")
	}
	// Any configuration change requires an explicit new run. This includes
	// enabled-state changes so a disabled/re-enabled Agent cannot revive stale work.
	if current.Revision != snapshot.Revision {
		return ctx, conversationFailure("conflict", "agent_changed")
	}
	fresh, err := s.freezeConversationAgent(ctx, snapshot.ID, a)
	if err != nil {
		return ctx, err
	}
	if snapshot.DelegationRoleKey != "" {
		if current.DelegationExecution != "owner" || current.OwnerUserID != a.UserID || current.DelegationRoleKey != a.RoleKey || snapshot.DelegationRoleKey != a.RoleKey {
			return ctx, conversationFailure("forbidden", "execution_subject_mismatch")
		}
		bindDelegationSnapshot(fresh, a)
	}
	if snapshot.ExecutionSubject == nil && snapshot.OwnerUserID == "" {
		// Older snapshots could only refer to an owned configuration. Preserve
		// those snapshots without admitting a legacy identity through sharing.
		if current.Shared {
			return ctx, conversationFailure("forbidden", "execution_subject_mismatch")
		}
		fresh.ExecutionSubject = nil
		fresh.OwnerUserID = ""
		fresh.Digest = ""
		fresh.Digest = mustConversationDigest(*fresh)
	}
	if fresh.Digest != snapshot.Digest {
		return ctx, conversationFailure("conflict", "agent_changed")
	}
	ctx = context.WithValue(ctx, conversationAgentContextKey{}, snapshot)
	// Validate the Agent's own frozen model independently from a task-level
	// model selection already carried by the execution context. The task model
	// is applied after the Agent snapshot and must survive this recheck.
	if snapshot.External != nil {
		return context.WithValue(ctx, conversationAgentContextKey{}, snapshot), nil
	}
	model, ok := s.conversationModelByKey(snapshot.ModelKey).(agentsdk.ConversationAgentModel)
	descriptor, descriptorErr := s.conversationModelDescriptor(snapshot.ModelKey)
	if !ok || descriptorErr != nil || model.ConversationModelIdentity() != snapshot.ModelIdentity || mustConversationDigest(descriptor.Capabilities) != mustConversationDigest(snapshot.ModelCapabilities) || !conversationModelDescriptorSupports(descriptor, snapshot.ReasoningEffort) {
		return ctx, conversationFailure("conflict", "model_changed")
	}
	return ctx, nil
}

func (s *conversationAgentUseCases) conversationProfile(ctx context.Context) (*definition.Profile, error) {
	if selected := selectedConversationAgent(ctx); selected != nil {
		profile, err := definition.CompileProfile(selected.Profile, selected.Skills, selected.Profile.Tools)
		if err != nil {
			return nil, fmt.Errorf("invalid frozen Agent profile")
		}
		return &profile, nil
	}
	return s.profile, nil
}
