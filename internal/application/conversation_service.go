package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-agent/internal/definition"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

type ConversationOptions struct {
	// ReleaseDigest freezes the immutable Release Manifest identity into every
	// newly admitted Run. Empty selects the explicit local-development release.
	ReleaseDigest agentharness.Digest
	// AgentModels is a trusted host registry. API callers select keys, never
	// provider URLs or credentials. "default" refers to the primary model.
	AgentModels             map[string]agentsdk.ConversationModel
	AgentModelPrices        map[string]agentsdk.ConversationModelPrice
	AgentModelBillingPrices map[string]ConversationModelBillingPrice
	AgentModelResources     map[string]ConversationModelResourcePolicy
	AgentModelPolicy        ConversationModelPolicy
	AgentDefinitions        []agentsdk.AgentSchema
	LifecyclePolicies       []ConversationLifecyclePolicyRegistration
	LifecycleObservers      []ConversationLifecycleObserverRegistration
	Agent                   *agentsdk.AgentSchema
	Skills                  []agentsdk.SkillSchema
	// ToolDefinitions declares optional product-owned registrations for profile validation.
	ToolDefinitions []agentsdk.ConversationToolDefinition
	// ToolArgumentValidator performs business-semantic validation (for example,
	// resolving an opaque business ID) after JSONContract validation and before
	// product Tool authorization/Effect preparation. It is mandatory for any
	// input contract containing an explicit x-domainry-opaque field.
	ToolArgumentValidator ConversationToolArgumentValidator
	// AssembleTools attaches product tool implementations before workers start.
	// Its base also offers ConversationConfirmationVerifier. Capture that port
	// before adding wrappers when an extension requires durable exact approval.
	AssembleTools func(agentsdk.ConversationToolHost) (agentsdk.ConversationToolHost, error)
	// BeginToolCatalogScope optionally shares owner authorization facts within a
	// synchronous catalog evaluation. The engine ends it before model/tool IO.
	// This must not create a run-wide or cross-request authorization cache.
	BeginToolCatalogScope func(context.Context) (context.Context, func())
	// BeginSourceAuthorizationScope optionally shares an owner snapshot during
	// one read-only provenance evaluation. Its finish MUST freshly validate the
	// owner revision; a failure prevents data/model input from being released.
	// The engine never spans a model call or business execution with this scope.
	BeginSourceAuthorizationScope func(context.Context) (context.Context, func() error)
	// SourceAuthorizationBatcher is the Enterprise-owned current-policy port
	// used by provenance frontiers. One call evaluates a whole layer of stored
	// product Tool results; it must not loop over single-item authorization.
	SourceAuthorizationBatcher ConversationSourceAuthorizationBatcher
	// BindToolPolicy receives the final Agent/Skill selection before availability
	// filtering and before workers start. Deployment owns the resulting policy;
	// the engine does not depend on a settings implementation or its database.
	BindToolPolicy func(toolsdk.Catalog, toolsdk.Availability) (toolsdk.Availability, error)
	// RunPlanningEnabled opts a deployment into the built-in model-backed
	// semantic planner. Planning is explicit because it adds a model call and a
	// persisted execution contract to every tool-enabled run.
	RunPlanningEnabled bool
	// RunPlanner replaces the built-in planner and also enables planning when
	// supplied. Returned plans remain subject to Agent validation and
	// execution-owned progress.
	RunPlanner agentsdk.ConversationRunPlanner
	// RunPlanningModel isolates the default planner's provider, protocol and
	// generation budget from execution. It never replaces the reply model.
	RunPlanningModel agentsdk.ConversationModel
	// RunPlanningTimeout bounds the whole planning attempt/retry sequence.
	RunPlanningTimeout time.Duration

	CollaborationAuthorizer                                       agentsdk.ConversationCollaborationAuthorizer
	ExecutionAuthorizer                                           agentsdk.ConversationExecutionAuthorizer
	AttachmentAuthorizer                                          agentsdk.ConversationAttachmentAuthorizer
	ArtifactStorage                                               agentsdk.ConversationArtifactStorage
	ArtifactExportTTL                                             time.Duration
	PersonalAuthorizer                                            agentsdk.ConversationToolAuthorizer
	ToolHost                                                      agentsdk.ConversationToolHost
	CodeRuntime                                                   agentsdk.ConversationCodeRuntime
	CodingRuntime                                                 agentsdk.ConversationCodingRuntime
	ToolAvailability                                              agentsdk.ConversationToolAvailability
	FollowUpPublisher                                             agentsdk.ConversationFollowUpPublisher
	MemoryProvider                                                agentsdk.MemoryContextProvider
	MemoryProviders                                               []agentsdk.MemoryContextProvider
	MemoryRanker                                                  agentsdk.MemoryContextRanker
	MaxSteps, MaxToolCalls, MaxArgumentBytes, MaxParallelTools    int
	ContextSources                                                []agentsdk.ConversationContextSource
	ContextSourceBatcher                                          ConversationContextSourceBatcher
	ContextBytes, MaxInputBytes, MaxOutputBytes, SummaryBytes     int
	Workers                                                       int
	MaxQueuedPerUser, MaxQueuedPerTenant                          int
	MaxRunningPerUser, MaxRunningPerTenant                        int
	Lease, Poll, RunTimeout, ExternalCallTimeout                  time.Duration
	CancellationPoll                                              time.Duration
	MaxModelAttempts                                              int
	ModelRetryBaseDelay, ModelRetryMaxDelay, ModelRetryMaxElapsed time.Duration
	ModelRetryJitterBasisPoints                                   uint32
	InteractionTTL                                                time.Duration
}

type ConversationModelResourcePolicy struct {
	MaxConcurrent           int
	RequestsPerMinute       int
	CircuitFailureThreshold int
	CircuitOpenDuration     time.Duration
}

type ConversationModelPolicy = enterpriseconversation.ModelSelectionPolicy

type ConversationToolArgumentValidator interface {
	ValidateConversationToolArguments(context.Context, agentsdk.ConversationToolRequest) error
}

type ConversationContextSourceBatchContent struct {
	Key     string
	Content agentsdk.ConversationContextSourceContent
}

// ConversationContextSourceBatcher is the collection boundary for registered
// product context. Multi-source reads and current authorization each cross the
// host boundary once and preserve per-item identity/error information.
type ConversationContextSourceBatcher interface {
	ReadConversationContexts(context.Context, agentsdk.ConversationContextSourceRequest, []string) ([]ConversationContextSourceBatchContent, []error, error)
	AuthorizeConversationContexts(context.Context, agentsdk.ConversationContextSourceRequest, []agentsdk.ConversationContextSourceReference) ([]string, []error, error)
}

func compileConversationModelRetryPolicy(options ConversationOptions) (agentharness.RetryPolicy, error) {
	maxAttempts := options.MaxModelAttempts
	if maxAttempts == 0 {
		maxAttempts = 3
	}
	if maxAttempts == 1 {
		return agentharness.NoRetryPolicy(), nil
	}
	baseDelay := options.ModelRetryBaseDelay
	if baseDelay == 0 {
		baseDelay = 250 * time.Millisecond
	}
	maxDelay := options.ModelRetryMaxDelay
	if maxDelay == 0 {
		maxDelay = 30 * time.Second
	}
	maxElapsed := options.ModelRetryMaxElapsed
	if maxElapsed == 0 {
		maxElapsed = options.RunTimeout
		if maxElapsed == 0 {
			maxElapsed = 5 * time.Minute
		}
	}
	jitter := options.ModelRetryJitterBasisPoints
	if jitter == 0 {
		jitter = 2_000
	}
	policy, err := agentharness.NewRetryPolicy(agentharness.RetryPolicySpec{
		MaxAttempts: uint32(maxAttempts), BaseDelayMillis: baseDelay.Milliseconds(), MaxDelayMillis: maxDelay.Milliseconds(),
		JitterBasisPoints: jitter, MaxElapsedMillis: maxElapsed.Milliseconds(),
	})
	if err != nil || maxAttempts > 8 || baseDelay > time.Minute || maxDelay > 5*time.Minute {
		return agentharness.RetryPolicy{}, fmt.Errorf("invalid conversation model retry policy: %w", errors.Join(agentharness.ErrRetryPolicyInvalid, err))
	}
	return policy, nil
}

// ConversationToolArgumentBatchValidator must implement one real collection
// operation. A multi-call Effect batch never loops over the single validator.
type ConversationToolArgumentBatchValidator interface {
	ValidateConversationToolArgumentsBatch(context.Context, []agentsdk.ConversationToolRequest) ([]error, error)
}

// ConversationSourceAuthorizationBatcher revalidates stored product results
// before they can enter a new model input. Result IDs must echo itemIDs in the
// same order. Item errors are isolated; callErr is only for a failed batch.
// All parameters use public SDK or standard types so an Enterprise host can
// implement this structural interface without importing Agent internals.
type ConversationSourceAuthorizationBatcher interface {
	AuthorizeConversationSourceRecords(
		context.Context,
		[]string,
		[]agentsdk.ConversationToolRequest,
		[]agentsdk.ConversationToolResult,
	) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error)
}

type ConversationService struct {
	*conversationAgentUseCases
	*conversationArtifactUseCases
	*conversationCollaborationUseCases
	*conversationContentUseCases
	*conversationContextUseCases
	*conversationExecutionUseCases
	*conversationModelUseCases
	*conversationTaskUseCases
	*conversationToolUseCases

	profile               *definition.Profile
	repo                  agentpersistence.ConversationRepository
	repositoryPorts       *conversationRepositoryPorts
	repositoryPortsFrozen bool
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

func (s *ConversationService) bindRunExecutionWake(wake func(RunExecutionLocator)) error {
	if s == nil || wake == nil {
		return fmt.Errorf("Conversation Run execution wake binding is incomplete")
	}
	s.executionWakeMu.Lock()
	defer s.executionWakeMu.Unlock()
	if s.executionWake != nil {
		return fmt.Errorf("Conversation Run execution wake is already bound")
	}
	s.executionWake = wake
	return nil
}

// BindExecutionRuntime attaches a composition-owned Runtime only so the
// standalone facade can expose Drain/Close. Worker construction and startup
// remain composition responsibilities and require the caller's context.
func (s *ConversationService) BindExecutionRuntime(runtime *RunExecutionRuntime) error {
	if s == nil || runtime == nil {
		return fmt.Errorf("Conversation execution Runtime binding is incomplete")
	}
	if s.executionRuntime != nil {
		return fmt.Errorf("Conversation execution Runtime is already bound")
	}
	s.executionRuntime = runtime
	return nil
}

func applyConversationContextDefault(options *ConversationOptions) {
	if options.ContextBytes != 0 {
		return
	}
	options.ContextBytes = 64 * 1024
	// The complete frozen tool catalog is part of every step request. The
	// historical 64 KiB chat default can be almost entirely consumed by a
	// current business catalog before the first result is appended, leaving no
	// recoverable room for a second model turn. Match the product/module default
	// for tool-capable services while retaining the bounded 64 KiB compaction
	// contract for plain conversations. Explicit host limits are unchanged.
	if options.ToolHost != nil || options.CodeRuntime != nil || options.CodingRuntime != nil {
		options.ContextBytes = 8 * 1024 * 1024
	}
}

func NewConversationService(ctx context.Context, repo agentpersistence.ConversationRepository, model agentsdk.ConversationModel, runtimeID string, options ConversationOptions) (*ConversationService, error) {
	if ctx == nil || repo == nil || strings.TrimSpace(runtimeID) == "" || len(runtimeID) > 255 {
		return nil, fmt.Errorf("conversation repository and runtime identity are required")
	}
	repositoryPorts, err := compileConversationRepositoryPorts(repo, true)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation repository capabilities: %w", err)
	}
	runRepository := repositoryPorts.core.runs
	commitStore := repositoryPorts.core.commits
	preparedEffectStore := repositoryPorts.core.preparedEffects
	runStores, err := harnessports.NewRunStores(commitStore, preparedEffectStore)
	if err != nil {
		return nil, fmt.Errorf("compile conversation Harness Stores: %w", err)
	}
	runRuntime, err := execution.NewRunRuntime(agentharness.NewStateMachineKernel(), runStores, execution.WallClock{})
	if err != nil {
		return nil, fmt.Errorf("assemble conversation Run Runtime: %w", err)
	}
	interactionRegistry, err := assembleConversationInteractionRegistry()
	if err != nil {
		return nil, err
	}
	memoryRepository := repositoryPorts.core.memoryManagement
	memoryManagement, err := enterprisememory.NewManagementService(memoryRepository, execution.WallClock{})
	if err != nil {
		return nil, fmt.Errorf("assemble Enterprise Memory management: %w", err)
	}
	sourceSnapshots := repositoryPorts.sources.snapshotBatch
	sourceAuthorities := repositoryPorts.sources.authorityBatch
	contractSources := repositoryPorts.sources.contractBatch
	sourceRepositoryEnabled := repositoryPorts.sources.sources != nil
	if options.ExecutionAuthorizer == nil {
		options.ExecutionAuthorizer, _ = options.PersonalAuthorizer.(agentsdk.ConversationExecutionAuthorizer)
	}
	if options.ExecutionAuthorizer == nil {
		options.ExecutionAuthorizer, _ = options.ToolHost.(agentsdk.ConversationExecutionAuthorizer)
	}
	if options.CollaborationAuthorizer == nil {
		options.CollaborationAuthorizer, _ = options.PersonalAuthorizer.(agentsdk.ConversationCollaborationAuthorizer)
	}
	if options.CollaborationAuthorizer == nil {
		options.CollaborationAuthorizer, _ = options.ExecutionAuthorizer.(agentsdk.ConversationCollaborationAuthorizer)
	}
	if options.CollaborationAuthorizer == nil {
		options.CollaborationAuthorizer, _ = options.ToolHost.(agentsdk.ConversationCollaborationAuthorizer)
	}
	if options.SourceAuthorizationBatcher == nil {
		options.SourceAuthorizationBatcher, _ = options.ToolHost.(ConversationSourceAuthorizationBatcher)
	}
	if options.SourceAuthorizationBatcher == nil {
		options.SourceAuthorizationBatcher, _ = options.PersonalAuthorizer.(ConversationSourceAuthorizationBatcher)
	}
	if sourceRepositoryEnabled && len(options.ToolDefinitions) > 0 && options.SourceAuthorizationBatcher == nil {
		return nil, fmt.Errorf("registered Conversation Tool sources require batch current authorization")
	}
	rawConfig, err := newConversationHarnessConfigLoader().Load(options)
	if err != nil {
		return nil, fmt.Errorf("load Conversation Harness configuration: %w", err)
	}
	compiledConfig, err := newConversationHarnessConfigCompiler().Compile(rawConfig, repositoryPorts.core.capacity != nil)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation Harness configuration: %w", err)
	}
	options, modelRetryPolicy := compiledConfig.options, compiledConfig.modelRetryPolicy
	if options.ToolHost != nil {
		if _, ok := model.(agentsdk.ConversationAgentModel); !ok {
			return nil, fmt.Errorf("conversation tool host requires a tool-capable model")
		}
		if repositoryPorts.execution.execution == nil {
			return nil, fmt.Errorf("conversation tool host requires execution persistence")
		}
		if options.ToolAvailability == nil {
			options.ToolAvailability, _ = options.ToolHost.(agentsdk.ConversationToolAvailability)
		}
	} else if options.ToolAvailability != nil {
		return nil, fmt.Errorf("conversation tool availability requires a tool host")
	}
	if options.CodeRuntime != nil {
		if options.ToolHost == nil || options.PersonalAuthorizer == nil {
			return nil, fmt.Errorf("conversation code Runtime requires a tool host and current action authorization")
		}
		if repositoryPorts.execution.code == nil {
			return nil, fmt.Errorf("conversation code Runtime requires nested execution persistence")
		}
	}
	if options.CodingRuntime != nil && (options.ToolHost == nil || options.PersonalAuthorizer == nil) {
		return nil, fmt.Errorf("conversation coding Runtime requires a tool host and current action authorization")
	}
	var personalHost *PersonalConversationHost
	if personal, ok := options.ToolHost.(*PersonalConversationHost); ok {
		copy := *personal
		personalHost = &copy
		options.ToolHost = &copy
	}
	capacity := repositoryPorts.core.capacity
	capacityEnabled := capacity != nil
	if capacityEnabled {
		limits := agentsdk.ConversationExecutionLimits{
			MaxQueuedPerUser: options.MaxQueuedPerUser, MaxQueuedPerTenant: options.MaxQueuedPerTenant,
			MaxRunningPerUser: options.MaxRunningPerUser, MaxRunningPerTenant: options.MaxRunningPerTenant,
		}
		if err := capacity.ConfigureConversationExecutionLimits(limits); err != nil {
			return nil, err
		}
	}
	var followUps agentpersistence.ConversationFollowUpEventRepository
	if options.FollowUpPublisher != nil {
		followUps = repositoryPorts.core.followUps
		if followUps == nil {
			return nil, fmt.Errorf("conversation follow-up publisher requires durable event persistence")
		}
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	modelRegistry, err := compileConversationModelRegistryWithResources(model, options.RunPlanningModel, options.AgentModels, options.AgentModelPrices, options.AgentModelBillingPrices, options.AgentModelResources, options.Workers)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation Model registry: %w", err)
	}
	modelAdmissions, err := newConversationModelAdmissionController(modelRegistry, conversationModelWallClock{})
	if err != nil {
		return nil, fmt.Errorf("compile Conversation Model admission controller: %w", err)
	}
	var modelRouter *conversationModelRouter
	if len(modelRegistry.keys) > 0 {
		modelRouter, err = newConversationModelRouter(modelRegistry, options.AgentModelPolicy, modelAdmissions)
		if err != nil {
			return nil, fmt.Errorf("compile Conversation Model policy/router: %w", err)
		}
	}
	if options.RunPlanningEnabled && options.RunPlanningModel != nil && (modelRouter == nil || !modelRouter.policy.Allows("planning")) {
		return nil, fmt.Errorf("Conversation Model policy denies the planning model")
	}
	lifecyclePolicies, lifecycleObservers, lifecycleManifest, err := prepareConversationLifecycle(options.LifecyclePolicies, options.LifecycleObservers)
	if err != nil {
		return nil, err
	}
	s := (&ConversationService{repo: repo, repositoryPorts: repositoryPorts, repositoryPortsFrozen: true, runRepository: runRepository, runCompiler: enterpriseconversation.NewRunCompiler(), runRuntime: runRuntime, interactionRegistry: interactionRegistry, memoryManagement: memoryManagement, backgroundAdmission: enterpriseconversation.NewBackgroundRunAdmissionPolicy(), peerAdmission: enterpriseconversation.NewPeerRunAdmissionPolicy(), sourceSnapshots: sourceSnapshots, sourceAuthorities: sourceAuthorities, contractSources: contractSources, model: model, models: modelRegistry, modelAdmissions: modelAdmissions, modelRouter: modelRouter, runtimeID: runtimeID, owner: hex.EncodeToString(b[:]), options: options, modelRetryPolicy: modelRetryPolicy, runControl: newConversationRunControl(), toolProtocols: standardConversationToolProtocolRegistry(), lifecyclePolicies: lifecyclePolicies, lifecycleObservers: lifecycleObservers, lifecycleManifest: lifecycleManifest, lifecycleDiagnostics: newConversationLifecycleDiagnosticQueue(256)}).bindConversationUseCases()
	s.documentWake = make(chan struct{}, 1)
	if personalHost != nil {
		personalHost.artifacts = s
		personalHost.repositoryPorts = repositoryPorts
		personalHost.repositoryPortsFrozen = true
		if repositoryPorts.tasks.mutations != nil && model != nil && options.MaxInputBytes >= 32 && options.MaxOutputBytes >= 256 && options.RunTimeout >= time.Second {
			if repositoryPorts.tasks.workers != nil {
				personalHost.tasks = s
			}
		}
	}
	if repositoryPorts.collaboration.collaboration != nil && s.options.ToolHost != nil && s.options.PersonalAuthorizer != nil {
		collaborationTools, err := conversationCollaborationToolsForOptions(s.options)
		if err != nil {
			return nil, fmt.Errorf("invalid conversation collaboration task limits: %w", err)
		}
		s.collaborationTools = collaborationTools
		s.options.ToolHost = &collaborationToolHost{ConversationToolHost: s.options.ToolHost, service: s}
	}
	if err := s.configureProfile(); err != nil {
		return nil, err
	}
	if s.options.ToolHost != nil && len(s.options.Skills) > 0 {
		s.options.ToolHost = &skillToolHost{ConversationToolHost: s.options.ToolHost, service: s}
	}
	if s.options.ToolHost != nil && s.options.BindToolPolicy != nil {
		policy, err := s.options.BindToolPolicy(s.options.ToolHost, s.options.ToolAvailability)
		if err != nil {
			return nil, err
		}
		if policy == nil {
			return nil, fmt.Errorf("bound tool policy is required")
		}
		s.options.ToolAvailability = policy
	}
	if s.options.ToolHost != nil {
		if err := s.assembleConversationToolExecutionAdapters(); err != nil {
			return nil, err
		}
	}
	if err := s.prepareConversationToolRegistrations(personalHost != nil); err != nil {
		return nil, err
	}
	if err := s.assembleConversationEffectRuntime(); err != nil {
		return nil, err
	}
	admission, err := newConversationRunAdmission(conversationRunAdmissionDependencies{
		lifecycle: s.conversationExecutionUseCases, agents: s.conversationAgentUseCases,
		models: s.conversationModelUseCases, sessions: s.conversationExecutionUseCases,
		authority: s, plans: s.conversationExecutionUseCases,
		sourceContext:   s.conversationCollaborationUseCases,
		sourceAuthority: s.conversationContextUseCases, contexts: s.conversationContextUseCases,
		repository: s.repo, limits: s.conversationTaskUseCases, control: s.runControl,
		toolExecutionEnabled: s.options.ToolHost != nil,
		planningEnabled:      s.options.RunPlanningEnabled || s.options.RunPlanner != nil,
	})
	if err != nil {
		return nil, fmt.Errorf("assemble Conversation Run admission: %w", err)
	}
	effectSettlement, err := newConversationRunEffectSettlement(s.conversationExecutionUseCases, s, s.conversationContextUseCases, s.options.ToolHost != nil)
	if err != nil {
		return nil, fmt.Errorf("assemble Conversation Run Effect settlement: %w", err)
	}
	delivery, err := newConversationRunDeliveryCoordinator(s.conversationExecutionUseCases, s.conversationToolUseCases, s.conversationTaskUseCases, s.conversationExecutionUseCases)
	if err != nil {
		return nil, fmt.Errorf("assemble Conversation Run delivery: %w", err)
	}
	s.runOrchestrator, err = newConversationRunOrchestrator(admission, effectSettlement, delivery, s.runControl)
	if err != nil {
		return nil, fmt.Errorf("assemble Conversation Run orchestrator: %w", err)
	}
	harnessSpec, err := newConversationHarnessSpecCompiler().Compile(s)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation HarnessSpec: %w", err)
	}
	s.harnessSpec = harnessSpec
	s.maintenance = newConversationMaintenanceRuntime(ctx, s)
	s.maintenance.Start(repositoryPorts, followUps)
	return s, nil
}

func (s *ConversationService) HarnessSpecDigest() agentharness.Digest {
	if s == nil || !s.harnessSpec.Valid() {
		return ""
	}
	return s.harnessSpec.Digest()
}
func (s *ConversationService) Drain(ctx context.Context) error {
	if s == nil || s.executionRuntime == nil {
		return nil
	}
	_, err := s.executionRuntime.Drain(ctx)
	return err
}

func (s *ConversationService) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	if s.executionRuntime != nil {
		closeErr = errors.Join(closeErr, s.executionRuntime.Close())
	}
	s.maintenance.Close()
	if closer, ok := s.options.CodingRuntime.(interface{ Close() error }); ok {
		closeErr = errors.Join(closeErr, closer.Close())
	}
	return closeErr
}

func (s *ConversationService) ConversationReady(ctx context.Context) error {
	if s.model == nil {
		return conversationFailure("unavailable", "model_not_configured")
	}
	if s.maintenance == nil || !s.maintenance.Running() {
		return conversationFailure("unavailable", "worker_stopped")
	}
	if err := s.repo.Ready(ctx); err != nil {
		return conversationFailure("unavailable", "persistence_unavailable")
	}
	return nil
}
func (s *ConversationService) ConversationStreaming() bool {
	if s.options.ToolHost != nil {
		return true
	}
	_, ok := s.model.(agentsdk.ConversationStreamingModel)
	return ok
}
func (s *ConversationService) ConversationExecutionEnabled() bool { return s.options.ToolHost != nil }
func (s *ConversationService) ConversationExecutionCapacity(ctx context.Context, a agentsdk.ConversationAuthority) (agentsdk.ConversationExecutionCapacity, error) {
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationExecutionCapacity{}, err
	}
	repo := s.repositoryCapabilities().core.capacity
	if repo == nil {
		return agentsdk.ConversationExecutionCapacity{}, conversationFailure("unavailable", "capacity_unavailable")
	}
	return repo.ConversationExecutionCapacity(ctx, a)
}
func conversationFailure(class agentsdk.ErrorClass, code string) error {
	return &agentsdk.Error{Class: class, Code: "agent.conversation." + code}
}
func (s *ConversationService) authorize(a agentsdk.ConversationAuthority) error {
	if !a.Known || a.RuntimeID != s.runtimeID || strings.TrimSpace(a.UserID) == "" || strings.TrimSpace(a.TenantID) == "" || len(a.UserID) > 255 || len(a.TenantID) > 255 {
		return conversationFailure("forbidden", "principal_required")
	}
	return nil
}
func conversationText(v string, max int, required bool) bool {
	return utf8.ValidString(v) && !strings.ContainsRune(v, 0) && len(v) <= max && (!required || strings.TrimSpace(v) != "")
}
func conversationKey(v string) bool {
	if len(v) < 1 || len(v) > 96 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.' || r == ':') {
			return false
		}
	}
	return true
}
func (s *ConversationService) signal() {
	s.executionWakeMu.RLock()
	wake := s.executionWake
	s.executionWakeMu.RUnlock()
	if wake != nil {
		wake(RunExecutionLocator{Source: conversationRunExecutionSource})
	}
}

func (s *ConversationService) subscribeConversationRun(runID string) (<-chan struct{}, func()) {
	return s.runControl.Subscribe(runID)
}

func (s *ConversationService) signalConversationRun(runID string) {
	s.runControl.Signal(runID)
}

func (s *ConversationService) externalCallContext(ctx context.Context, requested time.Duration) (context.Context, context.CancelFunc) {
	timeout := s.options.ExternalCallTimeout
	if timeout <= 0 {
		timeout = requested
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if requested > 0 && requested < timeout {
		timeout = requested
	}
	return context.WithTimeout(ctx, timeout)
}

func (s *ConversationService) authorizeConversationTool(ctx context.Context, authorizer agentsdk.ConversationToolAuthorizer, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	callCtx, cancel := s.externalCallContext(ctx, 5*time.Second)
	defer cancel()
	authorization, err := authorizer.AuthorizeConversationTool(callCtx, request)
	if callCtx.Err() != nil && ctx.Err() == nil {
		return agentsdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "tool_authorization_timeout")
	}
	return authorization, err
}

func (s *ConversationService) Create(ctx context.Context, in agentsdk.ConversationCreate, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	if err := s.authorize(a); err != nil {
		return agentsdk.Conversation{}, err
	}
	if !conversationKey(in.ClientID) || !conversationText(in.Title, 512, false) || !validConversationMemoryPreference(in.MemoryEnabled, in.MemoryPreference) {
		return agentsdk.Conversation{}, conversationFailure("bad_request", "create_invalid")
	}
	if in.Binding != nil && (!conversationKey(in.Binding.Kind) || !conversationKey(in.Binding.Key)) {
		return agentsdk.Conversation{}, conversationFailure("bad_request", "binding_invalid")
	}
	in.Title = strings.TrimSpace(in.Title)
	if in.AgentID != "" {
		if !conversationKey(in.AgentID) {
			return agentsdk.Conversation{}, conversationFailure("bad_request", "agent_invalid")
		}
		agent, err := s.freezeConversationAgent(ctx, in.AgentID, a)
		if err != nil {
			return agentsdk.Conversation{}, err
		}
		if agent.External != nil {
			return agentsdk.Conversation{}, conversationFailure("bad_request", "external_agent_delegation_required")
		}
	}
	return s.repo.Create(ctx, in, a)
}
func (s *ConversationService) List(ctx context.Context, in agentsdk.ConversationQuery, a agentsdk.ConversationAuthority) (agentsdk.ConversationPage, error) {
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationPage{}, err
	}
	if !conversationText(in.Search, 512, false) || len(in.BeforeID) > 256 || in.Limit < 0 || in.Limit > 100 || (in.BindingKind == "") != (in.BindingKey == "") || in.BindingKind != "" && (!conversationKey(in.BindingKind) || !conversationKey(in.BindingKey)) {
		return agentsdk.ConversationPage{}, conversationFailure("bad_request", "query_invalid")
	}
	in.Search = strings.Join(strings.Fields(in.Search), " ")
	page, err := s.repo.List(ctx, in, a)
	if err != nil {
		return page, err
	}
	delegationIDs := make([]string, len(page.Items))
	for index, conversation := range page.Items {
		delegationIDs[index] = conversation.DelegationID
	}
	authorizationErrors, err := newConversationDelegationAuthorizationBatch(s, s.repositoryCapabilities().collaboration.delegations, a).Authorize(ctx, delegationIDs, "view")
	if err != nil {
		return agentsdk.ConversationPage{}, err
	}
	visible := make([]agentsdk.Conversation, 0, len(page.Items))
	for index, c := range page.Items {
		if authorizationErrors[index] != nil {
			if collaborationDenied(authorizationErrors[index]) {
				continue
			}
			return agentsdk.ConversationPage{}, fmt.Errorf("authorize Conversation list item %d: %w", index, authorizationErrors[index])
		}
		visible = append(visible, c)
	}
	page.Items = visible
	return page, nil
}
func (s *ConversationService) Get(ctx context.Context, id string, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "view", a); err != nil {
		return agentsdk.Conversation{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.Conversation{}, err
	}
	return s.repo.Get(ctx, id, a)
}
func (s *ConversationService) Update(ctx context.Context, id string, in agentsdk.ConversationUpdate, a agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "manage", a); err != nil {
		return agentsdk.Conversation{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.Conversation{}, err
	}
	if in.ExpectedRevision < 1 || in.Title != nil && !conversationText(*in.Title, 512, true) {
		return agentsdk.Conversation{}, conversationFailure("bad_request", "update_invalid")
	}
	if in.MemoryPreference != nil {
		enabled := false
		if in.MemoryEnabled != nil {
			enabled = *in.MemoryEnabled
		} else {
			current, err := s.repo.Get(ctx, id, a)
			if err != nil {
				return agentsdk.Conversation{}, err
			}
			enabled = current.MemoryEnabled
		}
		if !validConversationMemoryPreference(enabled, *in.MemoryPreference) {
			return agentsdk.Conversation{}, conversationFailure("bad_request", "update_invalid")
		}
	}
	if in.Title != nil {
		title := strings.TrimSpace(*in.Title)
		in.Title = &title
	}
	return s.repo.Update(ctx, id, in, a)
}

func validConversationMemoryPreference(enabled bool, preference agentsdk.AgentMemoryPreference) bool {
	switch strings.TrimSpace(preference.Mode) {
	case "", agentsdk.AgentMemoryPreferenceInherit, agentsdk.AgentMemoryPreferenceDisabled, agentsdk.AgentMemoryPreferenceReferenceOnly, agentsdk.AgentMemoryPreferenceReferenceAndCreate:
	default:
		return false
	}
	switch strings.TrimSpace(preference.RetrievalMode) {
	case "", agentsdk.AgentMemoryRetrievalHybrid, agentsdk.AgentMemoryRetrievalLexical:
	default:
		return false
	}
	if preference.ProjectOnly != (strings.TrimSpace(preference.ProjectID) != "") {
		return false
	}
	if preference.Mode == agentsdk.AgentMemoryPreferenceDisabled && strings.TrimSpace(preference.RetrievalMode) != "" {
		return false
	}
	return enabled || strings.TrimSpace(preference.RetrievalMode) == "" && (strings.TrimSpace(preference.Mode) == "" || preference.Mode == agentsdk.AgentMemoryPreferenceDisabled)
}
func (s *ConversationService) Delete(ctx context.Context, id string, revision int64, a agentsdk.ConversationAuthority) error {
	if err := s.authorizeCollaborationConversation(ctx, id, "manage", a); err != nil {
		return err
	}
	if err := s.authorize(a); err != nil {
		return err
	}
	if revision < 1 {
		return conversationFailure("bad_request", "revision_required")
	}
	requestID := "conversation-delete:" + mustConversationDigest([]any{a.RuntimeID, a.TenantID, a.UserID, id, revision})
	var err error
	if repo := s.repositoryCapabilities().core.deletion; repo != nil {
		_, err = repo.DeleteForRequest(ctx, requestID, id, revision, a)
	} else {
		err = s.repo.Delete(ctx, id, revision, a)
	}
	if err != nil {
		return err
	}
	return nil
}
func (s *ConversationService) Send(ctx context.Context, id string, in agentsdk.ConversationSend, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "manage", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorizeCollaborationConversation(ctx, id, "execution_read", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if !conversationKey(in.ClientMessageID) {
		return agentsdk.ConversationRun{}, conversationFailure("bad_request", "message_invalid")
	}
	if s.model == nil {
		return agentsdk.ConversationRun{}, conversationFailure("unavailable", "model_not_configured")
	}
	if err := s.authorizeConversationExecution(ctx, id, "", "send", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	in.ExecutionAgent = nil
	in.ExecutionLifecycle = nil
	conversation, err := s.repo.Get(ctx, id, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	agentID := s.conversationExecutionAgentID(conversation)
	if agentID != "" {
		in.ExecutionAgent, err = s.freezeConversationAgent(ctx, agentID, a)
		if err != nil {
			return agentsdk.ConversationRun{}, err
		}
	}
	ctx, err = s.selectConversationAgent(ctx, in.ExecutionAgent, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	in.References, err = freezeConversationReferences(in.References)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	in, err = s.freezeConversationSendContent(ctx, id, in, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	in.ExecutionLifecycle = cloneConversationLifecycleManifest(s.lifecycleManifest)
	if _, err = s.evaluateConversationLifecyclePolicies(ctx, agentsdk.ConversationLifecycleEvent{
		Stage: agentsdk.ConversationLifecycleInputAdmitting, Authority: a, ConversationID: id,
		Input: &agentsdk.ConversationLifecycleInput{ClientMessageID: in.ClientMessageID, Message: in.Message, Content: cloneConversationContentBlocks(in.Content), References: cloneConversationReferences(in.References)},
	}); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	envelope, err := s.compileConversationRunEnvelope(ctx, conversation, in, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if s.runRepository == nil {
		return agentsdk.ConversationRun{}, conversationFailure("unavailable", "run_persistence_unavailable")
	}
	out, err := s.runRepository.EnqueueConversationRun(ctx, id, in, a, envelope)
	if err == nil {
		s.dispatchConversationInputReceivedLifecycle(ctx, out, a, agentsdk.ConversationLifecycleInput{ClientMessageID: in.ClientMessageID, Message: in.Message, Content: cloneConversationContentBlocks(in.Content), References: cloneConversationReferences(in.References)})
		s.signal()
	}
	return out, err
}

func (s *ConversationService) conversationExecutionAgentID(conversation agentsdk.Conversation) string {
	if conversation.AgentID != "" {
		return conversation.AgentID
	}
	// A configured default Agent with Skills must use the same frozen snapshot
	// for its prompt, Skill loader and later configuration checks. Legacy
	// conversations may not have persisted "default" as their Agent ID.
	if s.options.Agent != nil && len(s.options.Agent.SkillKeys) > 0 {
		return "default"
	}
	return ""
}
func (s *ConversationService) Messages(ctx context.Context, id string, in agentsdk.ConversationMessageQuery, a agentsdk.ConversationAuthority) (result agentsdk.ConversationMessagePage, err error) {
	ctx, finish := s.beginSourceAuthorizationEvaluation(ctx)
	defer func() {
		if checkErr := finish(); err == nil && checkErr != nil {
			result, err = agentsdk.ConversationMessagePage{}, checkErr
		}
	}()
	if err := s.authorizeCollaborationConversation(ctx, id, "execution_read", a); err != nil {
		return agentsdk.ConversationMessagePage{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationMessagePage{}, err
	}
	if in.AfterSeq < 0 || in.BeforeSeq < 0 || in.Limit < 0 || in.Limit > 100 || in.BeforeSeq > 0 && in.AfterSeq >= in.BeforeSeq {
		return agentsdk.ConversationMessagePage{}, conversationFailure("bad_request", "query_invalid")
	}
	out, err := s.repo.Messages(ctx, id, in, a)
	if err != nil {
		return out, err
	}
	if s.repositoryCapabilities().sources.sources != nil {
		// This page is the owner's saved conversation, not a fresh business
		// resource read. Keep its text/citations as historical observations;
		// new product-owned reads enforce their current policy.
		batch := newConversationMessageCitationBatch(s.sourceSnapshots, a)
		items, batchErr := batch.Project(ctx, out.Items)
		if batchErr != nil {
			return out, batchErr
		}
		out.Items = items
	}
	return out, nil
}
func (s *ConversationService) Run(ctx context.Context, id, run string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "execution_read", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	out, err := s.repo.Run(ctx, id, run, a)
	return out, err
}

// AwaitTerminalRun blocks on in-process state transitions instead of polling
// the durable repository. The subscription is registered before the state read
// so a completion racing that read cannot be lost. Durable state remains the
// source of truth after every wakeup.
func (s *ConversationService) AwaitTerminalRun(ctx context.Context, id, run string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	for {
		changed, unsubscribe := s.subscribeConversationRun(run)
		out, err := s.Run(ctx, id, run, a)
		if err != nil || out.Terminal() {
			unsubscribe()
			return out, err
		}
		select {
		case <-ctx.Done():
			unsubscribe()
			return agentsdk.ConversationRun{}, ctx.Err()
		case <-s.maintenance.Done():
			unsubscribe()
			return agentsdk.ConversationRun{}, conversationFailure("unavailable", "worker_stopped")
		case <-changed:
			unsubscribe()
		}
	}
}
func (s *ConversationService) Events(ctx context.Context, id, run string, after int64, limit int, a agentsdk.ConversationAuthority) (agentsdk.ConversationEventPage, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "execution_read", a); err != nil {
		return agentsdk.ConversationEventPage{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationEventPage{}, err
	}
	if after < 0 || limit < 0 || limit > 100 {
		return agentsdk.ConversationEventPage{}, conversationFailure("bad_request", "query_invalid")
	}
	out, err := s.repo.Events(ctx, id, run, after, limit, a)
	if err != nil {
		return out, err
	}
	// The repository gates both empty and nonempty pages by the current
	// conversation/run owner. Events are persisted observations of operations
	// already authorized at their source, not a reason to reopen old records.
	return out, nil
}
func (s *ConversationService) Cancel(ctx context.Context, id, run string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "manage", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorizeCollaborationConversation(ctx, id, "execution_read", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	current, err := s.repo.Run(ctx, id, run, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if current.Terminal() {
		return current, nil
	}
	cancel, activeSession := s.runControl.Current(run, current.Attempt)
	cancelCtx, stopWaiting := context.WithTimeout(ctx, 5*time.Second)
	defer stopWaiting()
	// Persist through the active RunSession when possible, so the worker that
	// must settle the in-flight Effect observes the same advanced CAS sequence.
	// A repository-only path is used when no worker session is active.
	if activeSession != nil && activeSession.State().Cancellation() == nil {
		failure, failureErr := agentharness.NewEffectFailure(agentharness.FailureClassCanceled, "run_cancelled")
		if failureErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("compile conversation cancellation request: %w", failureErr)
		}
		requestedAt := max(time.Now().UTC().UnixMilli(), activeSession.State().UpdatedAtUnixMilli())
		cancellation, cancellationErr := agentharness.NewCancellationCause(agentharness.CancellationKindUserRequest, requestedAt)
		if cancellationErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("compile conversation cancellation origin: %w", cancellationErr)
		}
		if _, requestErr := activeSession.RequestCancellation(cancelCtx, failure, cancellation, execution.DecisionParticipants{}); requestErr != nil && !errors.Is(requestErr, agentharness.ErrCancellationRequested) {
			return agentsdk.ConversationRun{}, fmt.Errorf("persist conversation cancellation request: %w", requestErr)
		}
	}
	if activeSession != nil && cancel != nil {
		cancel(errConversationRunCancelled)
	}
	out, err := s.repo.Cancel(cancelCtx, id, run, a)
	if activeSession == nil && errors.Is(err, agentharness.ErrEffectUnsettled) && cancel != nil {
		cancel(errConversationRunCancelled)
	}
	for {
		if err == nil || !errors.Is(err, agentharness.ErrEffectUnsettled) {
			break
		}
		timer := time.NewTimer(5 * time.Millisecond)
		select {
		case <-cancelCtx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return agentsdk.ConversationRun{}, errors.Join(conversationFailure("unavailable", "cancellation_pending"), cancelCtx.Err(), err)
		case <-timer.C:
		}
		out, err = s.repo.Cancel(cancelCtx, id, run, a)
	}
	if err == nil {
		s.signalConversationRun(run)
		if out.Status == "cancelled" {
			err = errors.Join(err, s.closeConversationCodingScope(ctx, a, id, run))
			s.dispatchConversationTerminalLifecycle(ctx, out, a)
		}
	}
	return out, err
}
func (s *ConversationService) Resume(ctx context.Context, id, run string, a agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	if err := s.authorizeCollaborationConversation(ctx, id, "manage", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorizeCollaborationConversation(ctx, id, "execution_read", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if s.model == nil {
		return agentsdk.ConversationRun{}, conversationFailure("unavailable", "model_not_configured")
	}
	if err := s.authorizeConversationExecution(ctx, id, run, "resume", a); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	current, err := s.repo.Run(ctx, id, run, a)
	if err != nil {
		return agentsdk.ConversationRun{}, err
	}
	if current.Status == "needs_reconciliation" {
		session, openErr := s.openCurrentConversationInteractionSession(ctx, a, id, run)
		if openErr != nil {
			return agentsdk.ConversationRun{}, openErr
		}
		if session.State().Status() != agentharness.RunStateWaiting || session.State().Wait() != agentharness.WaitStateReconciliation {
			return agentsdk.ConversationRun{}, fmt.Errorf("Kernel state %s/%s cannot resume reconciliation: %w", session.State().Status(), session.State().Wait(), conversationFailure("conflict", "interaction_state_changed"))
		}
		projection := enterpriseconversation.InteractionResumeProjection{
			Scope: enterpriseconversation.InteractionProjectionScope{Authority: a, ConversationID: id, RunID: run}, Actor: a,
		}
		mutation, compileErr := conversationInteractionResumeMutation(projection)
		if compileErr != nil {
			return agentsdk.ConversationRun{}, compileErr
		}
		if _, resumeErr := session.Resume(ctx, agentharness.WaitStateReconciliation, execution.DecisionParticipants{Projections: []agentharness.ProjectionMutation{mutation}}); resumeErr != nil {
			return agentsdk.ConversationRun{}, fmt.Errorf("commit conversation reconciliation resume: %w", resumeErr)
		}
		out, readErr := s.repo.Run(ctx, id, run, a)
		if readErr == nil {
			s.signal()
		}
		return out, readErr
	}
	// A failed Run may begin a new explicit attempt. Cancellation and successful
	// completion are immutable terminal decisions and can never be resumed.
	if current.Terminal() && current.Status != "failed" {
		return agentsdk.ConversationRun{}, conversationFailure("conflict", "terminal_run_immutable")
	}
	out, err := s.repo.Resume(ctx, id, run, a)
	if err == nil {
		s.signal()
	}
	return out, err
}
func (s *ConversationService) Memories(ctx context.Context, a agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error) {
	if err := s.authorize(a); err != nil {
		return nil, err
	}
	management, err := s.enterpriseMemoryManagement()
	if err != nil {
		return nil, err
	}
	return management.Memories(ctx, a)
}
func (s *ConversationService) WriteMemory(ctx context.Context, in agentsdk.ConversationMemoryWrite, a agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error) {
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationMemory{}, err
	}
	management, err := s.enterpriseMemoryManagement()
	if err != nil {
		return agentsdk.ConversationMemory{}, err
	}
	memory, err := management.WriteMemory(ctx, in, a)
	if errors.Is(err, enterprisememory.ErrManagementInvalid) {
		return agentsdk.ConversationMemory{}, conversationFailure("bad_request", enterprisememory.ValidationCode(err))
	}
	return memory, err
}
func (s *ConversationService) DeleteMemory(ctx context.Context, id string, revision int64, a agentsdk.ConversationAuthority) error {
	if err := s.authorize(a); err != nil {
		return err
	}
	management, err := s.enterpriseMemoryManagement()
	if err != nil {
		return err
	}
	err = management.DeleteMemory(ctx, id, revision, a)
	if errors.Is(err, enterprisememory.ErrManagementInvalid) {
		return conversationFailure("bad_request", enterprisememory.ValidationCode(err))
	}
	return err
}

func (s *ConversationService) enterpriseMemoryManagement() (*enterprisememory.ManagementService, error) {
	if s == nil {
		return nil, conversationFailure("unavailable", "memory_management_unavailable")
	}
	if s.memoryManagement != nil {
		return s.memoryManagement, nil
	}
	repository := s.repositoryCapabilities().core.memoryManagement
	if repository == nil {
		return nil, conversationFailure("unavailable", "memory_management_unavailable")
	}
	management, err := enterprisememory.NewManagementService(repository, execution.WallClock{})
	if err != nil {
		return nil, fmt.Errorf("assemble Enterprise Memory management: %w", err)
	}
	return management, nil
}

var _ agentsdk.ConversationService = (*ConversationService)(nil)
var _ agentsdk.ConversationStatusProvider = (*ConversationService)(nil)
var _ agentsdk.ConversationCapacityProvider = (*ConversationService)(nil)

// Preserve only our stable provider categories; arbitrary model errors cannot
// inject provider text, keys or unbounded error strings into a persisted run.
func conversationModelFailureCode(err error, fallback string) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "provider_timeout"
	}
	var provider agentsdk.ConversationModelFailureProvider
	if errors.As(err, &provider) {
		code := strings.TrimSpace(provider.ConversationModelFailureDetails().ErrorCode)
		if validConversationProviderFailureCode(code) {
			return code
		}
	}
	var failure *agentsdk.Error
	if errors.As(err, &failure) {
		code := strings.TrimPrefix(failure.Code, "agent.conversation.")
		if validConversationProviderFailureCode(code) {
			return code
		}
		switch code {
		case "execution_access_denied", "execution_authorization_unavailable", "collaboration_access_denied", "collaboration_authorization_unavailable":
			return code
		case "source_access_unavailable", "source_reference_invalid", "source_read_unavailable", "source_limit_exceeded", "source_snapshot_changed", "delegation_source_not_released", "dependency_source_unavailable":
			return code
		case "agent_changed", "agent_disabled", "agent_snapshot_invalid", "agent_model_unavailable", "agent_model_router_unavailable", "agent_model_capabilities_invalid", "agent_model_policy_denied", "agent_model_capability_unsupported", "agent_model_capacity_unavailable", "reasoning_effort_unsupported", "delegation_superseded", "model_changed", "lifecycle_changed", "lifecycle_extension_failed", "execution_limit", "execution_context_exceeded", "interactive_output_schema_invalid", "interactive_output_invalid", "tool_catalog_invalid", "tool_access_denied", "tool_unavailable", "tool_availability_failed", "tool_changed", "tool_confirmation_required", "tool_result_uncertain", "tool_result_invalid", "tool_progress_incomplete", "answer_citation_required", "interaction_unavailable", "interaction_closed", "interaction_expired", "interaction_access_denied", "question_must_be_separate", "run_plan_failed", "run_plan_incomplete", "run_plan_progress_order", "run_plan_step_missing", "run_progress_order":
			return code
		case "execution_reference_invalid", "execution_reference_changed", "execution_read_unavailable", "result_reference_invalid", "result_reference_changed", "result_not_found", "result_read_unavailable", "tool_call_not_found", "run_not_found":
			return code
		case "attachment_access_denied", "attachments_unavailable", "attachment_not_found", "attachment_content_not_found", "attachment_content_mismatch", "message_image_reference_invalid", "message_image_reference_changed", "message_image_source_unavailable", "model_image_input_unsupported":
			return code
		}
	}
	return fallback
}

func validConversationProviderFailureCode(code string) bool {
	switch code {
	case "provider_access_denied", "provider_quota_exhausted", "provider_rate_limited", "provider_busy", "provider_timeout", "provider_network", "provider_request_invalid", "provider_unavailable", "provider_failed", "provider_protocol_invalid", "provider_tool_finish_invalid", "provider_tool_call_count_invalid", "provider_tool_name_invalid", "provider_tool_mixed_content", "provider_tool_call_shape_invalid", "provider_tool_arguments_invalid", "provider_tool_required_ignored", "provider_stream_event_invalid", "provider_stream_event_order_invalid", "provider_stream_tool_identity_invalid", "provider_stream_output_invalid", "provider_stream_replay_conflict", "provider_usage_invalid", "provider_output_budget_exceeded", "model_output_truncated", "run_plan_model_invalid", "run_plan_invalid", "run_plan_input_invalid", "run_plan_timeout":
		return true
	default:
		return false
	}
}
