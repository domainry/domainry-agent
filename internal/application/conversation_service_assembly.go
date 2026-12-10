package application

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type compiledConversationServiceFoundation struct {
	repositoryPorts     *conversationRepositoryPorts
	runRepository       enterpriseconversation.RunRepository
	runRuntime          *execution.RunRuntime
	interactionRegistry *enterpriseconversation.InteractionRegistry
	memoryManagement    *enterprisememory.ManagementService
	sourceSnapshots     dataaccess.ConversationSourceSnapshotBatchReader
	sourceAuthorities   dataaccess.ConversationSourceAuthorityBatchReader
	contractSources     dataaccess.ConversationContractPublicationBatchReader
}

func compileConversationServiceFoundation(repo ConversationRepositorySet) (compiledConversationServiceFoundation, error) {
	ports, err := compileConversationRepositoryPorts(repo)
	if err != nil {
		return compiledConversationServiceFoundation{}, fmt.Errorf("compile Conversation repository capabilities: %w", err)
	}
	runStores, err := harnessports.NewRunStores(ports.core.commits, ports.core.preparedEffects)
	if err != nil {
		return compiledConversationServiceFoundation{}, fmt.Errorf("compile conversation Harness Stores: %w", err)
	}
	runRuntime, err := execution.NewRunRuntime(agentharness.NewStateMachineKernel(), runStores, execution.WallClock{})
	if err != nil {
		return compiledConversationServiceFoundation{}, fmt.Errorf("assemble conversation Run Runtime: %w", err)
	}
	interactions, err := assembleConversationInteractionRegistry()
	if err != nil {
		return compiledConversationServiceFoundation{}, err
	}
	memory, err := enterprisememory.NewManagementService(ports.core.memoryManagement, execution.WallClock{})
	if err != nil {
		return compiledConversationServiceFoundation{}, fmt.Errorf("assemble Enterprise Memory management: %w", err)
	}
	return compiledConversationServiceFoundation{
		repositoryPorts: ports, runRepository: ports.core.runs, runRuntime: runRuntime,
		interactionRegistry: interactions, memoryManagement: memory,
		sourceSnapshots: ports.sources.snapshotBatch, sourceAuthorities: ports.sources.authorityBatch,
		contractSources: ports.sources.contractBatch,
	}, nil
}

type compiledConversationServiceConfiguration struct {
	options          ConversationOptions
	modelRetryPolicy agentharness.RetryPolicy
	personalHost     *PersonalConversationHost
	followUps        agentpersistence.ConversationFollowUpEventRepository
}

func compileConversationServiceConfiguration(ports *conversationRepositoryPorts, model agentsdk.ConversationModel, options ConversationOptions) (compiledConversationServiceConfiguration, error) {
	if len(options.ToolDefinitions) > 0 && options.SourceAuthorizationBatcher == nil {
		return compiledConversationServiceConfiguration{}, fmt.Errorf("registered Conversation Tool sources require batch current authorization")
	}
	rawConfig, err := newConversationHarnessConfigLoader().Load(options)
	if err != nil {
		return compiledConversationServiceConfiguration{}, fmt.Errorf("load Conversation Harness configuration: %w", err)
	}
	compiledConfig, err := newConversationHarnessConfigCompiler().Compile(rawConfig, true)
	if err != nil {
		return compiledConversationServiceConfiguration{}, fmt.Errorf("compile Conversation Harness configuration: %w", err)
	}
	options = compiledConfig.options
	if options.ToolHost != nil {
		if _, ok := model.(agentsdk.ConversationAgentModel); !ok {
			return compiledConversationServiceConfiguration{}, fmt.Errorf("conversation tool host requires a tool-capable model")
		}
	} else if options.ToolAvailability != nil {
		return compiledConversationServiceConfiguration{}, fmt.Errorf("conversation tool availability requires a tool host")
	}
	if options.CodeRuntime != nil && (options.ToolHost == nil || options.PersonalAuthorizer == nil) {
		return compiledConversationServiceConfiguration{}, fmt.Errorf("conversation code Runtime requires a tool host and current action authorization")
	}
	if options.CodingRuntime != nil && (options.ToolHost == nil || options.PersonalAuthorizer == nil) {
		return compiledConversationServiceConfiguration{}, fmt.Errorf("conversation coding Runtime requires a tool host and current action authorization")
	}
	limits := agentsdk.ConversationExecutionLimits{
		MaxQueuedPerUser: options.MaxQueuedPerUser, MaxQueuedPerTenant: options.MaxQueuedPerTenant,
		MaxRunningPerUser: options.MaxRunningPerUser, MaxRunningPerTenant: options.MaxRunningPerTenant,
	}
	if err = ports.core.capacity.ConfigureConversationExecutionLimits(limits); err != nil {
		return compiledConversationServiceConfiguration{}, err
	}
	var followUps agentpersistence.ConversationFollowUpEventRepository
	if options.FollowUpPublisher != nil {
		followUps = ports.core.followUps
	}
	return compiledConversationServiceConfiguration{
		options: options, modelRetryPolicy: compiledConfig.modelRetryPolicy,
		personalHost: options.PersonalHost, followUps: followUps,
	}, nil
}

type compiledConversationServiceModels struct {
	owner              string
	registry           *conversationModelRegistry
	admissions         *conversationModelAdmissionController
	router             *conversationModelRouter
	lifecyclePolicies  []conversationLifecycleBinding
	lifecycleObservers []conversationLifecycleBinding
	lifecycleManifest  *agentsdk.ConversationLifecycleManifest
}

func compileConversationServiceModels(model agentsdk.ConversationModel, options ConversationOptions) (compiledConversationServiceModels, error) {
	var ownerBytes [16]byte
	if _, err := rand.Read(ownerBytes[:]); err != nil {
		return compiledConversationServiceModels{}, err
	}
	registry, err := compileConversationModelRegistryWithResources(model, options.RunPlanningModel, options.AgentModels, options.AgentModelPrices, options.AgentModelBillingPrices, options.AgentModelResources, options.Workers)
	if err != nil {
		return compiledConversationServiceModels{}, fmt.Errorf("compile Conversation Model registry: %w", err)
	}
	admissions, err := newConversationModelAdmissionController(registry, conversationModelWallClock{})
	if err != nil {
		return compiledConversationServiceModels{}, fmt.Errorf("compile Conversation Model admission controller: %w", err)
	}
	var router *conversationModelRouter
	if len(registry.keys) > 0 {
		router, err = newConversationModelRouter(registry, options.AgentModelPolicy, admissions)
		if err != nil {
			return compiledConversationServiceModels{}, fmt.Errorf("compile Conversation Model policy/router: %w", err)
		}
	}
	if options.RunPlanningEnabled && options.RunPlanningModel != nil && (router == nil || !router.policy.Allows("planning")) {
		return compiledConversationServiceModels{}, fmt.Errorf("Conversation Model policy denies the planning model")
	}
	policies, observers, manifest, err := prepareConversationLifecycle(options.LifecyclePolicies, options.LifecycleObservers)
	if err != nil {
		return compiledConversationServiceModels{}, err
	}
	return compiledConversationServiceModels{
		owner: hex.EncodeToString(ownerBytes[:]), registry: registry, admissions: admissions, router: router,
		lifecyclePolicies: policies, lifecycleObservers: observers, lifecycleManifest: manifest,
	}, nil
}

func newCompiledConversationService(repo ConversationRepositorySet, model agentsdk.ConversationModel, runtimeID string, foundation compiledConversationServiceFoundation, configuration compiledConversationServiceConfiguration, models compiledConversationServiceModels) *ConversationService {
	service := &ConversationService{conversationUseCaseState: &conversationUseCaseState{repo: repo, repositoryPorts: foundation.repositoryPorts, runRepository: foundation.runRepository,
		runCompiler: enterpriseconversation.NewRunCompiler(), runRuntime: foundation.runRuntime,
		interactionRegistry: foundation.interactionRegistry, memoryManagement: foundation.memoryManagement,
		backgroundAdmission: enterpriseconversation.NewBackgroundRunAdmissionPolicy(), peerAdmission: enterpriseconversation.NewPeerRunAdmissionPolicy(),
		sourceSnapshots: foundation.sourceSnapshots, sourceAuthorities: foundation.sourceAuthorities, contractSources: foundation.contractSources,
		model: model, models: models.registry, modelAdmissions: models.admissions, modelRouter: models.router,
		runtimeID: runtimeID, owner: models.owner, options: configuration.options, modelRetryPolicy: configuration.modelRetryPolicy,
		runControl: newConversationRunControl(), toolProtocols: standardConversationToolProtocolRegistry(),
		lifecyclePolicies: models.lifecyclePolicies, lifecycleObservers: models.lifecycleObservers,
		lifecycleManifest: models.lifecycleManifest, lifecycleDiagnostics: newConversationLifecycleDiagnosticQueue(256)},
	}
	service.documentWake = make(chan struct{}, 1)
	return service.bindConversationUseCases()
}

func configureCompiledConversationService(service *ConversationService, personalHost *PersonalConversationHost) error {
	if personalHost != nil {
		personalHost.artifacts = service
		personalHost.repositoryPorts = service.repositoryPorts
		if service.model != nil && service.options.MaxInputBytes >= 32 && service.options.MaxOutputBytes >= 256 && service.options.RunTimeout >= time.Second {
			personalHost.tasks = service
		}
	}
	if service.options.ToolHost != nil && service.options.PersonalAuthorizer != nil {
		collaborationTools, err := conversationCollaborationToolsForOptions(service.options)
		if err != nil {
			return fmt.Errorf("invalid conversation collaboration task limits: %w", err)
		}
		service.collaborationTools = collaborationTools
		service.options.ToolHost = &collaborationToolHost{ConversationToolHost: service.options.ToolHost, service: service}
	}
	if err := service.configureProfile(); err != nil {
		return err
	}
	if service.options.ToolHost != nil && len(service.options.Skills) > 0 {
		service.options.ToolHost = &skillToolHost{ConversationToolHost: service.options.ToolHost, service: service}
	}
	if service.options.ToolHost != nil && service.options.BindToolPolicy != nil {
		policy, err := service.options.BindToolPolicy(service.options.ToolHost, service.options.ToolAvailability)
		if err != nil {
			return err
		}
		if policy == nil {
			return fmt.Errorf("bound tool policy is required")
		}
		service.options.ToolAvailability = policy
	}
	if service.options.ToolHost != nil {
		if err := service.assembleConversationToolExecutionAdapters(); err != nil {
			return err
		}
	}
	if err := service.prepareConversationToolRegistrations(personalHost != nil); err != nil {
		return err
	}
	if err := service.assembleConversationEffectRuntime(); err != nil {
		return err
	}
	return nil
}

func assembleCompiledConversationRunOrchestrator(service *ConversationService) error {
	admission, err := newConversationRunAdmission(conversationRunAdmissionDependencies{
		lifecycle: service.conversationExecutionUseCases, agents: service.conversationAgentUseCases,
		models: service.conversationModelUseCases, sessions: service.conversationExecutionUseCases,
		authority: service, plans: service.conversationExecutionUseCases,
		sourceContext: service.conversationCollaborationUseCases, sourceAuthority: service.conversationContextUseCases,
		contexts: service.conversationContextUseCases, repository: service.repo,
		limits: service.conversationTaskUseCases, control: service.runControl,
		toolExecutionEnabled: service.options.ToolHost != nil,
		planningEnabled:      service.options.RunPlanningEnabled || service.options.RunPlanner != nil,
	})
	if err != nil {
		return fmt.Errorf("assemble Conversation Run admission: %w", err)
	}
	effectSettlement, err := newConversationRunEffectSettlement(service.conversationExecutionUseCases, service, service.conversationContextUseCases, service.options.ToolHost != nil)
	if err != nil {
		return fmt.Errorf("assemble Conversation Run Effect settlement: %w", err)
	}
	delivery, err := newConversationRunDeliveryCoordinator(service.conversationExecutionUseCases, service.conversationToolUseCases, service.conversationTaskUseCases, service.conversationExecutionUseCases)
	if err != nil {
		return fmt.Errorf("assemble Conversation Run delivery: %w", err)
	}
	service.runOrchestrator, err = newConversationRunOrchestrator(admission, effectSettlement, delivery, service.runControl)
	if err != nil {
		return fmt.Errorf("assemble Conversation Run orchestrator: %w", err)
	}
	return nil
}
