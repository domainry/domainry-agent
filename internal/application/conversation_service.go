package application

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/definition"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/observability"
	"github.com/domainry/domainry-foundation/logging"
	workerplatform "github.com/domainry/domainry-foundation/worker"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

type ConversationOptions struct {
	// AgentModels is a trusted host registry. API callers select keys, never
	// provider URLs or credentials. "default" refers to the primary model.
	AgentModels         map[string]agentsdk.ConversationModel
	AgentModelPrices    map[string]agentsdk.ConversationModelPrice
	AgentDefinitions    []agentsdk.AgentSchema
	LifecycleExtensions []agentsdk.ConversationLifecycleExtension
	Agent               *agentsdk.AgentSchema
	Skills              []agentsdk.SkillSchema
	// ToolDefinitions declares optional product-owned registrations for profile validation.
	ToolDefinitions []agentsdk.ConversationToolDefinition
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

	CollaborationAuthorizer                                    agentsdk.ConversationCollaborationAuthorizer
	ExecutionAuthorizer                                        agentsdk.ConversationExecutionAuthorizer
	AttachmentAuthorizer                                       agentsdk.ConversationAttachmentAuthorizer
	ArtifactStorage                                            agentsdk.ConversationArtifactStorage
	ArtifactExportTTL                                          time.Duration
	PersonalAuthorizer                                         agentsdk.ConversationToolAuthorizer
	ToolHost                                                   agentsdk.ConversationToolHost
	CodeRuntime                                                agentsdk.ConversationCodeRuntime
	CodingRuntime                                              agentsdk.ConversationCodingRuntime
	ToolAvailability                                           agentsdk.ConversationToolAvailability
	FollowUpPublisher                                          agentsdk.ConversationFollowUpPublisher
	MemoryProvider                                             agentsdk.MemoryContextProvider
	MemoryProviders                                            []agentsdk.MemoryContextProvider
	MemoryRanker                                               agentsdk.MemoryContextRanker
	MaxSteps, MaxToolCalls, MaxArgumentBytes, MaxParallelTools int
	ContextSources                                             []agentsdk.ConversationContextSource
	ContextBytes, MaxInputBytes, MaxOutputBytes, SummaryBytes  int
	Workers                                                    int
	MaxQueuedPerUser, MaxQueuedPerWorkspace                    int
	MaxRunningPerUser, MaxRunningPerWorkspace                  int
	Lease, Poll, RunTimeout, ExternalCallTimeout               time.Duration
	CancellationPoll                                           time.Duration
	MaxModelAttempts                                           int
	ModelRetryBaseDelay, ModelRetryMaxDelay                    time.Duration
	InteractionTTL                                             time.Duration
}

type conversationActive struct {
	cancel      context.CancelCauseFunc
	delegations map[string]struct{}
	owner       string
	fence       int64
	attempt     int
}

type conversationRunWaiters struct {
	next    uint64
	byRunID map[string]map[uint64]chan struct{}
}

type ConversationService struct {
	profile             *definition.Profile
	repo                agentpersistence.ConversationRepository
	model               agentsdk.ConversationModel
	runtimeID, owner    string
	options             ConversationOptions
	wake                chan struct{}
	taskWake            chan struct{}
	followUpWake        chan struct{}
	documentWake        chan struct{}
	cancel              context.CancelFunc
	lifetime            context.Context
	wg                  sync.WaitGroup
	mu                  sync.Mutex
	active              map[string]conversationActive
	runWaitersMu        sync.Mutex
	runWaiters          conversationRunWaiters
	lifecycleExtensions []conversationLifecycleBinding
	lifecycleManifest   *agentsdk.ConversationLifecycleManifest
	collaborationTools  []agentsdk.ConversationToolDefinition
	catalogCacheMu      sync.Mutex
	catalogCache        map[string]conversationCatalogCacheEntry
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

func NewConversationService(repo agentpersistence.ConversationRepository, model agentsdk.ConversationModel, runtimeID string, options ConversationOptions) (*ConversationService, error) {
	if repo == nil || strings.TrimSpace(runtimeID) == "" || len(runtimeID) > 255 {
		return nil, fmt.Errorf("conversation repository and runtime identity are required")
	}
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
	if options.RunPlanningTimeout < time.Millisecond || options.RunPlanningTimeout > 5*time.Minute {
		return nil, fmt.Errorf("invalid conversation planning timeout")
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
	if options.MaxModelAttempts < 1 || options.MaxModelAttempts > 8 || options.ModelRetryBaseDelay < time.Millisecond || options.ModelRetryBaseDelay > time.Minute || options.ModelRetryMaxDelay < options.ModelRetryBaseDelay || options.ModelRetryMaxDelay > 5*time.Minute {
		return nil, fmt.Errorf("invalid conversation model retry policy")
	}
	if options.InteractionTTL == 0 {
		options.InteractionTTL = 24 * time.Hour
	}
	if options.InteractionTTL < time.Millisecond || options.InteractionTTL > 7*24*time.Hour {
		return nil, fmt.Errorf("invalid conversation interaction lifetime")
	}
	if options.MaxSteps == 0 {
		options.MaxSteps = 12
	}
	if options.MaxToolCalls == 0 {
		options.MaxToolCalls = execution.DefaultMaxToolCalls
	}
	if options.MaxParallelTools == 0 {
		options.MaxParallelTools = 4
	}
	if options.MaxArgumentBytes == 0 {
		options.MaxArgumentBytes = 16 * 1024
	}
	if options.MaxSteps < 1 || options.MaxSteps > 256 || options.MaxToolCalls < 1 || options.MaxToolCalls > 64 || options.MaxArgumentBytes < 1 || options.MaxArgumentBytes > 1024*1024 || options.MaxParallelTools < 1 || options.MaxParallelTools > 16 {
		return nil, fmt.Errorf("invalid conversation execution limits")
	}
	if err := prepareConversationContextSources(&options); err != nil {
		return nil, err
	}
	if options.ToolHost != nil {
		if _, ok := model.(agentsdk.ConversationAgentModel); !ok {
			return nil, fmt.Errorf("conversation tool host requires a tool-capable model")
		}
		if _, ok := repo.(agentpersistence.ConversationExecutionRepository); !ok {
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
		if _, ok := repo.(agentpersistence.ConversationCodeExecutionRepository); !ok {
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
	minimumSummaryContext := int64(options.MaxInputBytes) + int64(options.SummaryBytes) + int64(len(conversationSummarySystem)) + 1024
	if options.ContextBytes < 4096 || options.MaxInputBytes < 1 || options.MaxOutputBytes < 1 || options.SummaryBytes < 256 || minimumSummaryContext >= int64(options.ContextBytes) || options.Workers < 1 || options.Workers > 32 || options.Lease < 300*time.Millisecond || options.Poll <= 0 || options.CancellationPoll < 25*time.Millisecond || options.CancellationPoll > options.Lease/2 || options.RunTimeout <= 0 || options.ExternalCallTimeout <= 0 || options.ExternalCallTimeout > 5*time.Minute {
		return nil, fmt.Errorf("invalid conversation limits")
	}
	capacity, capacityEnabled := repo.(agentpersistence.ConversationCapacityRepository)
	if capacityEnabled {
		if options.MaxQueuedPerUser == 0 {
			options.MaxQueuedPerUser = 8
		}
		if options.MaxQueuedPerWorkspace == 0 {
			options.MaxQueuedPerWorkspace = max(128, options.Workers*16)
		}
		if options.MaxRunningPerUser == 0 {
			options.MaxRunningPerUser = min(2, options.Workers)
		}
		if options.MaxRunningPerWorkspace == 0 {
			options.MaxRunningPerWorkspace = options.Workers
		}
		limits := agentsdk.ConversationExecutionLimits{
			MaxQueuedPerUser: options.MaxQueuedPerUser, MaxQueuedPerWorkspace: options.MaxQueuedPerWorkspace,
			MaxRunningPerUser: options.MaxRunningPerUser, MaxRunningPerWorkspace: options.MaxRunningPerWorkspace,
		}
		if err := capacity.ConfigureConversationExecutionLimits(limits); err != nil {
			return nil, err
		}
	} else if options.MaxQueuedPerUser != 0 || options.MaxQueuedPerWorkspace != 0 || options.MaxRunningPerUser != 0 || options.MaxRunningPerWorkspace != 0 {
		return nil, fmt.Errorf("conversation capacity limits require capacity persistence")
	}
	var followUps agentpersistence.ConversationFollowUpEventRepository
	if options.FollowUpPublisher != nil {
		var ok bool
		followUps, ok = repo.(agentpersistence.ConversationFollowUpEventRepository)
		if !ok {
			return nil, fmt.Errorf("conversation follow-up publisher requires durable event persistence")
		}
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, err
	}
	models := make(map[string]agentsdk.ConversationModel, len(options.AgentModels))
	for key, model := range options.AgentModels {
		models[key] = model
	}
	options.AgentModels = models
	prices := make(map[string]agentsdk.ConversationModelPrice, len(options.AgentModelPrices))
	for key, price := range options.AgentModelPrices {
		if err := validateAgentModelPrice(key, price, options.AgentModels); err != nil {
			return nil, err
		}
		prices[key] = price
	}
	options.AgentModelPrices = prices
	lifecycleExtensions, lifecycleManifest, err := prepareConversationLifecycle(options.LifecycleExtensions)
	if err != nil {
		return nil, err
	}
	options.LifecycleExtensions = append([]agentsdk.ConversationLifecycleExtension(nil), options.LifecycleExtensions...)
	if options.AgentDefinitions != nil {
		raw, err := json.Marshal(options.AgentDefinitions)
		if err != nil {
			return nil, err
		}
		var definitions []agentsdk.AgentSchema
		if err = json.Unmarshal(raw, &definitions); err != nil {
			return nil, err
		}
		seen := map[string]bool{}
		if len(definitions) > 64 {
			return nil, fmt.Errorf("too many Agent definitions")
		}
		for _, d := range definitions {
			if seen[d.Key] {
				return nil, fmt.Errorf("duplicate Agent definition %s", d.Key)
			}
			seen[d.Key] = true
			if _, err = definition.CompileProfile(d, options.Skills, d.Tools); err != nil {
				return nil, err
			}
		}
		options.AgentDefinitions = definitions
	}
	if options.Agent != nil {
		raw, _ := json.Marshal(options.Agent)
		var copy agentsdk.AgentSchema
		if err := json.Unmarshal(raw, &copy); err != nil {
			return nil, err
		}
		options.Agent = &copy
	}
	if options.Skills != nil {
		raw, _ := json.Marshal(options.Skills)
		options.Skills = nil
		if err := json.Unmarshal(raw, &options.Skills); err != nil {
			return nil, err
		}
	}
	s := &ConversationService{repo: repo, model: model, runtimeID: runtimeID, owner: hex.EncodeToString(b[:]), options: options, wake: make(chan struct{}, options.Workers), taskWake: make(chan struct{}, 1), followUpWake: make(chan struct{}, 1), active: map[string]conversationActive{}, runWaiters: conversationRunWaiters{byRunID: map[string]map[uint64]chan struct{}{}}, lifecycleExtensions: lifecycleExtensions, lifecycleManifest: lifecycleManifest}
	if options.RunPlanningModel != nil {
		if _, err := describeConversationModel("planning", options.RunPlanningModel); err != nil {
			return nil, fmt.Errorf("invalid conversation planning model: %w", err)
		}
	}
	if model != nil {
		if _, err := s.conversationModelDescriptor("default"); err != nil {
			return nil, fmt.Errorf("invalid default conversation model: %w", err)
		}
	}
	for key, registered := range options.AgentModels {
		if key == "" || key == "default" || registered == nil || strings.TrimSpace(key) != key || len(key) > 96 {
			return nil, fmt.Errorf("invalid Agent model registration")
		}
		if _, err := s.conversationModelDescriptor(key); err != nil {
			return nil, fmt.Errorf("invalid Agent model %s: %w", key, err)
		}
	}
	s.documentWake = make(chan struct{}, 1)
	if personalHost != nil {
		personalHost.artifacts = s
		if _, mutations := repo.(agentpersistence.ConversationTaskMutationRepository); mutations && model != nil && options.MaxInputBytes >= 32 && options.MaxOutputBytes >= 256 && options.RunTimeout >= time.Second {
			if _, workers := repo.(agentpersistence.ConversationTaskWorkerRepository); workers {
				personalHost.tasks = s
			}
		}
	}
	if _, ok := repo.(agentpersistence.ConversationCollaborationRepository); ok && s.options.ToolHost != nil && s.options.PersonalAuthorizer != nil {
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
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.lifetime = ctx
	if interactions, ok := repo.(agentpersistence.ConversationInteractionRepository); ok {
		s.wg.Add(1)
		go s.expireConversationInteractions(ctx, interactions)
	}
	if model != nil {
		for i := 0; i < options.Workers; i++ {
			s.wg.Add(1)
			go s.worker(ctx)
		}
		if _, ok := repo.(agentpersistence.ConversationTaskWorkerRepository); ok {
			s.wg.Add(1)
			go s.conversationTaskWorker(ctx, repo.(agentpersistence.ConversationTaskWorkerRepository))
		}
		if interruptions, ok := repo.(conversationRunInterruptionRepository); ok {
			s.wg.Add(1)
			go s.watchConversationRunInterruptions(ctx, interruptions)
		}
	}
	if options.FollowUpPublisher != nil {
		s.wg.Add(1)
		go s.conversationFollowUpWorker(ctx, followUps)
	}
	return s, nil
}
func (s *ConversationService) Close() {
	s.cancel()
	s.wg.Wait()
	if closer, ok := s.options.CodingRuntime.(interface{ Close() error }); ok {
		_ = closer.Close()
	}
}

func (s *ConversationService) ConversationReady(ctx context.Context) error {
	if s.model == nil {
		return conversationFailure("unavailable", "model_not_configured")
	}
	if s.lifetime.Err() != nil {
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
	repo, ok := s.repo.(agentpersistence.ConversationCapacityRepository)
	if !ok {
		return agentsdk.ConversationExecutionCapacity{}, conversationFailure("unavailable", "capacity_unavailable")
	}
	return repo.ConversationExecutionCapacity(ctx, a)
}
func conversationFailure(class agentsdk.ErrorClass, code string) error {
	return &agentsdk.Error{Class: class, Code: "agent.conversation." + code}
}
func (s *ConversationService) authorize(a agentsdk.ConversationAuthority) error {
	if !a.Known || a.RuntimeID != s.runtimeID || strings.TrimSpace(a.UserID) == "" || strings.TrimSpace(a.WorkspaceID) == "" || len(a.UserID) > 255 || len(a.WorkspaceID) > 255 {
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
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *ConversationService) subscribeConversationRun(runID string) (<-chan struct{}, func()) {
	changed := make(chan struct{})
	s.runWaitersMu.Lock()
	if s.runWaiters.byRunID == nil {
		s.runWaiters.byRunID = map[string]map[uint64]chan struct{}{}
	}
	s.runWaiters.next++
	registration := s.runWaiters.next
	waiters := s.runWaiters.byRunID[runID]
	if waiters == nil {
		waiters = map[uint64]chan struct{}{}
		s.runWaiters.byRunID[runID] = waiters
	}
	waiters[registration] = changed
	s.runWaitersMu.Unlock()

	var once sync.Once
	return changed, func() {
		once.Do(func() {
			s.runWaitersMu.Lock()
			waiters := s.runWaiters.byRunID[runID]
			if waiters[registration] == changed {
				delete(waiters, registration)
				if len(waiters) == 0 {
					delete(s.runWaiters.byRunID, runID)
				}
			}
			s.runWaitersMu.Unlock()
		})
	}
}

func (s *ConversationService) signalConversationRun(runID string) {
	s.runWaitersMu.Lock()
	waiters := s.runWaiters.byRunID[runID]
	delete(s.runWaiters.byRunID, runID)
	for _, changed := range waiters {
		close(changed)
	}
	s.runWaitersMu.Unlock()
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
	visible := make([]agentsdk.Conversation, 0, len(page.Items))
	for _, c := range page.Items {
		if c.DelegationID != "" {
			if err := s.authorizeCollaborationConversation(ctx, c.ID, "view", a); err != nil {
				if collaborationDenied(err) {
					continue
				}
				return agentsdk.ConversationPage{}, err
			}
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
	requestID := "conversation-delete:" + conversationDigest([]any{a.RuntimeID, a.WorkspaceID, a.UserID, id, revision})
	var err error
	if repo, ok := s.repo.(agentpersistence.ConversationDeletionRepository); ok {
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
	if _, err = s.dispatchConversationLifecycle(ctx, agentsdk.ConversationLifecycleEvent{
		Stage: agentsdk.ConversationLifecycleInputAdmitting, Authority: a, ConversationID: id,
		Input: &agentsdk.ConversationLifecycleInput{ClientMessageID: in.ClientMessageID, Message: in.Message, Content: cloneConversationContentBlocks(in.Content), References: cloneConversationReferences(in.References)},
	}); err != nil {
		return agentsdk.ConversationRun{}, err
	}
	out, err := s.repo.Enqueue(ctx, id, in, a)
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
	if _, ok := s.repo.(agentpersistence.ConversationSourceRepository); ok {
		// This page is the owner's saved conversation, not a fresh business
		// resource read. Keep its text/citations as historical observations;
		// new product-owned reads enforce their current policy.
		for i, message := range out.Items {
			out.Items[i].Citations = nil
			if message.Role != "assistant" || message.RunID == "" {
				continue
			}
			run, err := s.repo.Run(ctx, message.ConversationID, message.RunID, a)
			if err != nil {
				return out, err
			}
			out.Items[i].Citations = conversationCitations(run, message.Content)
		}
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
		case <-s.lifetime.Done():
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
	out, err := s.repo.Cancel(ctx, id, run, a)
	if err == nil {
		var cancel context.CancelCauseFunc
		s.mu.Lock()
		if active, ok := s.active[run]; ok && out.Status == "cancelled" && active.attempt == out.Attempt {
			cancel = active.cancel
		}
		s.mu.Unlock()
		if cancel != nil {
			cancel(errConversationRunCancelled)
		}
	}
	if err == nil {
		s.signalConversationRun(run)
		if out.Status == "cancelled" {
			s.closeConversationCodingScope(ctx, a, id, run)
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
	items, err := s.repo.Memories(ctx, a)
	for index := range items {
		items[index] = normalizeConversationMemory(items[index])
	}
	return items, err
}
func (s *ConversationService) WriteMemory(ctx context.Context, in agentsdk.ConversationMemoryWrite, a agentsdk.ConversationAuthority) (agentsdk.ConversationMemory, error) {
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationMemory{}, err
	}
	prepared, err := s.prepareConversationMemoryWrite(ctx, in, a)
	if err != nil {
		return agentsdk.ConversationMemory{}, err
	}
	return s.repo.WriteMemory(ctx, prepared, a)
}
func (s *ConversationService) DeleteMemory(ctx context.Context, id string, revision int64, a agentsdk.ConversationAuthority) error {
	if err := s.authorize(a); err != nil {
		return err
	}
	if !conversationKey(id) || revision < 1 {
		return conversationFailure("bad_request", "memory_invalid")
	}
	return s.repo.DeleteMemory(ctx, id, revision, a)
}

func (s *ConversationService) worker(ctx context.Context) {
	defer s.wg.Done()
	done := workerplatform.StartWakeableAdaptiveLoop(ctx, workerplatform.Identity{Owner: "agent", Name: "conversation_execution"}, s.options.Poll, max(30*time.Second, s.options.Poll*30), s.wake, func(tickCtx context.Context) (workerplatform.TickResult, error) {
		result := workerplatform.TickResult{}
		if recovered, recoveryErr := s.recoverConversationMemoryCandidates(tickCtx); recoveryErr != nil {
			logging.RecordFailure(tickCtx, "conversation_memory_candidate_recovery_failed", recoveryErr, logging.Failure{Stage: "memory_candidate_recovery", Dependency: "conversation_repository"})
		} else if recovered > 0 {
			result.Worked, result.ProcessedCount = true, recovered
		}
		claim, ok, err := s.repo.Claim(tickCtx, s.runtimeID, s.owner, s.options.Lease)
		if err != nil || !ok {
			return result, err
		}
		err = s.execute(tickCtx, claim)
		result.Worked, result.ProcessedCount, result.Attempt = true, result.ProcessedCount+1, claim.Run.Attempt
		return result, err
	})
	<-done
}
func (s *ConversationService) execute(parent context.Context, claim agentpersistence.ConversationClaim) (returnErr error) {
	defer s.signalConversationRun(claim.Run.ID)
	parent = observability.WithThread(parent, claim.Run.ConversationID)
	parent, runSpan := observability.StartAgentConsumer(parent, "agent.conversation.run", claim.Run.ID, claim.Run.Attempt, claim.TraceContext, claim.EligibleAt)
	traceOutcome, traceCode := "", ""
	defer func() {
		if traceCode == "" && returnErr != nil {
			traceCode = conversationModelFailureCode(returnErr, "execution_failed")
		}
		observability.Finish(runSpan, traceOutcome, traceCode, returnErr)
	}()
	selectionErr := s.selectConversationLifecycle(claim.Run.Lifecycle)
	if selectionErr == nil {
		parent, selectionErr = s.selectConversationAgent(parent, claim.Run.Agent, claim.Authority)
	}
	if selectionErr == nil && claim.Run.BackgroundTask != nil {
		parent, selectionErr = s.selectConversationTaskModel(parent, claim.Run.BackgroundTask.Model)
	}
	_, _, maxOutputBytes, runTimeout := s.conversationRunLimits(claim)
	timeoutCtx, timeoutCancel := context.WithTimeout(parent, runTimeout)
	defer timeoutCancel()
	ctx, cancel := context.WithCancelCause(timeoutCtx)
	defer cancel(nil)
	// Keys are generated globally, while storage still fences every scoped write.
	s.mu.Lock()
	s.active[claim.Run.ID] = conversationActive{cancel: cancel, delegations: conversationActiveDelegations(claim.Run.BackgroundTask), owner: claim.Owner, fence: claim.Fence, attempt: claim.Run.Attempt}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.active[claim.Run.ID].fence == claim.Fence {
			delete(s.active, claim.Run.ID)
		}
		s.mu.Unlock()
	}()
	heartbeatDone := make(chan struct{})
	go func(heartbeatCtx context.Context) {
		defer close(heartbeatDone)
		ticker := time.NewTicker(s.options.Lease / 3)
		defer ticker.Stop()
		for {
			select {
			case <-heartbeatCtx.Done():
				return
			case <-ticker.C:
				ok, err := s.repo.Heartbeat(heartbeatCtx, claim, s.options.Lease)
				if err != nil || !ok {
					cancel(errConversationRunLeaseLost)
					return
				}
			}
		}
	}(ctx)
	defer func() { cancel(nil); <-heartbeatDone }()
	var input agentsdk.ConversationModelRequest
	found := false
	err := s.authorizeConversationClaim(ctx, claim, "execute")
	if selectionErr != nil {
		err = selectionErr
	}
	if err == nil && claim.Run.Plan != nil && len(claim.Run.Plan.Steps) > 0 && claim.Run.Plan.Steps[0].Binding.Kind == "model" {
		err = s.appendConversationRunProgress(ctx, claim, "model", "", "", "", agentsdk.ConversationRunProgressStarted, "")
	}
	if err == nil {
		// History sources are flattened before their final input check. Keep
		// this admitted run's exact contract scope throughout execution so
		// those result reads retain their proof without granting tool execution.
		ctx, err = s.delegationRunSourceContext(ctx, claim.Run, claim.Authority)
	}
	if err == nil {
		input, found, err = s.repo.ModelInput(ctx, claim, nil)
	}
	if err == nil && !found {
		ctx, err = s.applyConversationContextLimitLifecycle(ctx, claim)
		if err == nil {
			input, err = s.buildConversationContext(ctx, claim)
		}
		if err == nil {
			input, err = s.applyConversationContextLifecycle(ctx, claim, input)
		}
		if err == nil {
			input, _, err = s.repo.ModelInput(ctx, claim, &input)
		}
	}
	if err == nil {
		descriptor, descriptorErr := s.currentConversationModelDescriptor(ctx)
		if descriptorErr != nil {
			err = descriptorErr
		} else if input.ModelIdentity != descriptor.Identity || conversationDigest(input.ModelCapabilities) != conversationDigest(descriptor.Capabilities) || input.ReasoningEffort != descriptor.DefaultReasoningEffort {
			err = conversationFailure("conflict", "model_changed")
		}
	}
	if err == nil && s.options.ToolHost == nil && input.Context != nil {
		messages, messageErr := conversationStepMessages(input)
		if messageErr != nil {
			err = messageErr
		} else {
			err = s.reauthorizeConversationContextSources(ctx, claim, input.Context, messages, "reply", 0)
		}
	}
	if err == nil && conversationContextSize(input.Messages) > s.conversationContextLimit(ctx) {
		err = fmt.Errorf("frozen context exceeds current configured budget")
	}
	if err == nil && s.options.ToolHost != nil && (s.options.RunPlanningEnabled || s.options.RunPlanner != nil) {
		claim, err = s.ensureConversationRunPlan(ctx, claim, input)
	}
	var result agentsdk.ConversationModelResult
	code := ""
	if err != nil {
		code = conversationModelFailureCode(err, "context_failed")
	} else {
		if s.options.ToolHost != nil {
			result, err = s.generateConversationExecution(ctx, claim, input)
		} else {
			result, err = s.generateConversationReply(ctx, claim, input)
		}
		if errors.Is(err, errConversationWaiting) {
			traceOutcome = "waiting"
			return nil
		}
		if err != nil {
			code = conversationModelFailureCode(err, "provider_failed")
		} else if !conversationText(result.Content, maxOutputBytes, true) {
			code = "response_invalid"
		}
		if _, encodeErr := json.Marshal(result); encodeErr != nil {
			code = "response_invalid"
		}
	}
	if parent.Err() != nil {
		s.closeConversationCodingScope(context.WithoutCancel(parent), claim.Authority, claim.Run.ConversationID, claim.Run.ID)
		return parent.Err()
	} // release by lease expiry after graceful shutdown
	if code == "" {
		if err := s.authorizeConversationClaim(ctx, claim, "commit"); err != nil {
			code = conversationModelFailureCode(err, "execution_authorization_unavailable")
		}
	}
	if code == "" {
		s.updateConversationMemory(ctx, claim, input, &result)
	}
	if ctx.Err() != nil {
		code = conversationCancellationCode(ctx)
	}
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(parent), 5*time.Second)
	defer finishCancel()
	if finalizedCode, finalizeErr := s.finalizeConversationRunPlan(finishCtx, claim, code); finalizeErr != nil {
		code = conversationModelFailureCode(finalizeErr, "run_plan_finalize_failed")
	} else {
		code = finalizedCode
	}
	if code != "" {
		traceOutcome = "failed"
		traceCode = code
		result = agentsdk.ConversationModelResult{}
	}
	if finishErr := s.repo.Finish(finishCtx, claim, result, code); finishErr != nil {
		return errors.Join(err, finishErr)
	} else {
		var recordedMemoryRun *agentsdk.ConversationRun
		if result.Memory != nil && len(result.Memory.Candidates) != 0 {
			receipts := s.submitCompletedConversationMemory(finishCtx, claim, result.Memory.Candidates)
			if memoryRepo, ok := s.repo.(agentpersistence.ConversationMemoryEvidenceRepository); ok && len(receipts) != 0 {
				if recorded, recordErr := memoryRepo.RecordConversationMemoryCandidateReceipts(finishCtx, claim.Run.ConversationID, claim.Run.ID, receipts, claim.Authority); recordErr == nil {
					recordedMemoryRun = &recorded
				} else {
					logging.RecordFailure(finishCtx, "conversation_memory_candidate_receipts_failed", recordErr, logging.Failure{Stage: "memory_candidate_receipts", Dependency: "conversation_repository"})
				}
			}
		}
		s.closeConversationCodingScope(finishCtx, claim.Authority, claim.Run.ConversationID, claim.Run.ID)
		s.signalConversationTasks()
		s.signalConversationFollowUps()
		finished := claim.Run
		finished.Status, finished.ErrorCode, finished.Model, finished.Usage = "completed", code, result.Model, result.Usage
		finished.Memory = result.Memory
		if recordedMemoryRun != nil {
			finished = *recordedMemoryRun
		}
		if code != "" {
			finished.Status = "failed"
		}
		s.dispatchConversationTerminalLifecycle(finishCtx, finished, claim.Authority)
	}
	return err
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
	var failure *agentsdk.Error
	if errors.As(err, &failure) {
		code := strings.TrimPrefix(failure.Code, "agent.conversation.")
		switch code {
		case "execution_access_denied", "execution_authorization_unavailable", "collaboration_access_denied", "collaboration_authorization_unavailable":
			return code
		case "source_access_unavailable", "source_reference_invalid", "source_read_unavailable", "source_limit_exceeded", "source_snapshot_changed", "delegation_source_not_released", "dependency_source_unavailable":
			return code
		case "agent_changed", "agent_disabled", "agent_snapshot_invalid", "agent_model_unavailable", "agent_model_capabilities_invalid", "reasoning_effort_unsupported", "delegation_superseded", "model_changed", "lifecycle_changed", "lifecycle_extension_failed", "execution_limit", "execution_context_exceeded", "interactive_output_schema_invalid", "interactive_output_invalid", "tool_catalog_invalid", "tool_access_denied", "tool_unavailable", "tool_availability_failed", "tool_changed", "tool_confirmation_required", "tool_result_uncertain", "tool_result_invalid", "tool_progress_incomplete", "answer_citation_required", "interaction_unavailable", "interaction_closed", "interaction_expired", "interaction_access_denied", "question_must_be_separate", "run_plan_failed", "run_plan_incomplete", "run_plan_progress_order", "run_plan_step_missing", "run_progress_order":
			return code
		case "execution_reference_invalid", "execution_reference_changed", "execution_read_unavailable", "result_reference_invalid", "result_reference_changed", "result_not_found", "result_read_unavailable", "tool_call_not_found", "run_not_found":
			return code
		case "attachment_access_denied", "attachments_unavailable", "attachment_not_found", "attachment_content_not_found", "attachment_content_mismatch", "message_image_reference_invalid", "message_image_reference_changed", "message_image_source_unavailable", "model_image_input_unsupported":
			return code
		case "provider_access_denied", "provider_quota_exhausted", "provider_rate_limited", "provider_timeout", "provider_network", "provider_request_invalid", "provider_unavailable", "model_output_truncated", "run_plan_model_invalid", "run_plan_invalid", "run_plan_input_invalid", "run_plan_timeout":
			return code
		}
	}
	return fallback
}
