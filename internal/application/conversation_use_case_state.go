package application

import (
	"sync"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-agent/internal/definition"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// conversationUseCaseState is startup-compiled application state. It excludes
// all facade lifecycle/binding methods and all use-case objects.
type conversationUseCaseState struct {
	profile               *definition.Profile
	repo                  agentpersistence.ConversationRepository
	repositoryPorts       *conversationRepositoryPorts
	runRepository         enterpriseconversation.RunRepository
	runCompiler           *enterpriseconversation.RunCompiler
	runOrchestrator       *conversationRunOrchestrator
	runRuntime            *execution.RunRuntime
	effectRegistry        *harnessports.EffectRegistry
	effectDispatcher      *execution.EffectDispatcher
	effectRuntime         *execution.EffectRuntime
	handlerDigest         agentharness.Digest
	harnessSpec           agentharness.HarnessSpec
	registeredTools       *conversationToolRegistrationCatalog
	toolProtocols         *conversationToolProtocolRegistry
	toolEffectAdapters    *enterpriseconversation.ToolEffectAdapterRegistry
	toolExecutionAdapters *conversationToolExecutionAdapterRegistry
	interactionRegistry   *enterpriseconversation.InteractionRegistry
	memoryManagement      *enterprisememory.ManagementService
	backgroundAdmission   *enterpriseconversation.BackgroundRunAdmissionPolicy
	peerAdmission         *enterpriseconversation.PeerRunAdmissionPolicy
	sourceSnapshots       dataaccess.ConversationSourceSnapshotBatchReader
	sourceAuthorities     dataaccess.ConversationSourceAuthorityBatchReader
	contractSources       dataaccess.ConversationContractPublicationBatchReader
	model                 agentsdk.ConversationModel
	models                *conversationModelRegistry
	modelAdmissions       *conversationModelAdmissionController
	modelRouter           *conversationModelRouter
	runtimeID, owner      string
	options               ConversationOptions
	modelRetryPolicy      agentharness.RetryPolicy
	documentWake          chan struct{}
	maintenance           *conversationMaintenanceRuntime
	runControl            *conversationRunControl
	executionWakeMu       sync.RWMutex
	executionWake         func(RunExecutionLocator)
	executionRuntime      *RunExecutionRuntime
	lifecyclePolicies     []conversationLifecycleBinding
	lifecycleObservers    []conversationLifecycleBinding
	lifecycleManifest     *agentsdk.ConversationLifecycleManifest
	lifecycleDiagnostics  *conversationLifecycleDiagnosticQueue
	collaborationTools    []agentsdk.ConversationToolDefinition
	catalogCacheMu        sync.Mutex
	catalogCache          map[string]conversationCatalogCacheEntry
}

func (state *conversationUseCaseState) repositoryCapabilities() *conversationRepositoryPorts {
	if state == nil || state.repositoryPorts == nil {
		return &conversationRepositoryPorts{}
	}
	return state.repositoryPorts
}

func (state *conversationUseCaseState) conversationOptions() ConversationOptions {
	if state == nil {
		return ConversationOptions{}
	}
	return state.options
}

func (state *conversationUseCaseState) conversationRepository() agentpersistence.ConversationRepository {
	if state == nil {
		return nil
	}
	return state.repo
}

func (state *conversationUseCaseState) conversationModelAdmissions() *conversationModelAdmissionController {
	if state == nil {
		return nil
	}
	return state.modelAdmissions
}

func (state *conversationUseCaseState) conversationToolProtocols() *conversationToolProtocolRegistry {
	if state == nil {
		return nil
	}
	return state.toolProtocols
}
