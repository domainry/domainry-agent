// Package moduleassembly owns the embedded Agent composition.
package moduleassembly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentlifecycle "github.com/domainry/domainry-agent-sdk/lifecycle"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	modeladapter "github.com/domainry/domainry-agent/internal/adapters/model"
	provider "github.com/domainry/domainry-agent/internal/adapters/model"
	"github.com/domainry/domainry-agent/internal/agenteval"
	agentapplication "github.com/domainry/domainry-agent/internal/application"
	"github.com/domainry/domainry-agent/internal/capability"
	agentcomposition "github.com/domainry/domainry-agent/internal/composition"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	agentinfra "github.com/domainry/domainry-agent/internal/infrastructure/persistence"
	agentstore "github.com/domainry/domainry-agent/internal/infrastructure/persistence/database/agent"
	agentmonitoring "github.com/domainry/domainry-agent/internal/monitoring"
	"github.com/domainry/domainry-agent/internal/releaseartifact"
	"github.com/domainry/domainry-agent/internal/releasegovernance"
	agenthttp "github.com/domainry/domainry-agent/internal/transport/http/module"
	actioncontract "github.com/domainry/domainry-foundation/action"
	sharedartifact "github.com/domainry/domainry-foundation/artifact"
	shareddefinition "github.com/domainry/domainry-foundation/definition"
	"github.com/domainry/domainry-foundation/modulehttp"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
	sharedsubjectlifecycle "github.com/domainry/domainry-foundation/subjectlifecycle"
	sharedworkerscope "github.com/domainry/domainry-foundation/workerscope"
	lifecyclecontract "github.com/domainry/domainry-lifecycle-sdk/contract"
	monitoringmodulehost "github.com/domainry/domainry-monitoring-sdk/modulehost"
)

type ConversationOptions = agentapplication.ConversationOptions
type ConversationModelConfig = provider.ConversationModelConfig

type Options struct {
	ConversationEnabled                                    bool
	ConversationTimezone                                   string
	ConversationBaseURL                                    string
	BaseURL, APIKey                                        string
	AgentID                                                int
	Timeout                                                time.Duration
	Client                                                 *http.Client
	ConversationURL, ConversationAPIKey, ConversationModel string
	ConversationProviderName, ConversationProtocol         string
	ConversationContextTokenLimit                          int
	ConversationMaxOutputTokens                            int
	ConversationChatMaxOutputTokensField                   string
	ConversationImageInput, ConversationStructuredOutput   bool
	ConversationDisableProtocolContinuation                bool
	ConversationReasoningEfforts                           []string
	ConversationDefaultReasoningEffort                     string
	ConversationNoToolReasoningEffort                      string
	ConversationNoToolMaxOutputTokens                      int
	ConversationProvider                                   agentsdk.ConversationModel
	InteractiveProvider                                    agentsdk.InteractiveRunner
	ConversationOptions                                    ConversationOptions
	ConversationPlanningModelConfig                        ConversationModelConfig
	TaskModelBaseURL                                       string
	TaskModelURL, TaskModelAPIKey, TaskModelName           string
	TaskModelProviderName, TaskModelProtocol               string
	TaskModelContextTokenLimit                             int
	TaskModelMaxOutputTokens                               int
	TaskModelChatMaxOutputTokensField                      string
	TaskModelImageInput, TaskModelStructuredOutput         bool
	TaskModelDisableProtocolContinuation                   bool
	TaskModelReasoningEfforts                              []string
	TaskModelDefaultReasoningEffort                        string
	TaskModelNoToolReasoningEffort                         string
	TaskModelNoToolMaxOutputTokens                         int
	TaskModelProvider                                      agentsdk.ConversationModel
	TaskAttachmentStorage                                  agentsdk.TaskAttachmentStorage
	ReleaseManifestPath                                    string
	ReleaseSourceManifestPath                              string
	ReleaseBuildProvenancePath                             string
	ReleaseEvidenceIndexPath                               string
	ReleaseGateReportPath                                  string
}

func OptionsFromEnvironment() Options {
	id := environmentInteger("AGENT_HTTP_AGENT_ID")
	model := provider.ConversationModelConfigFromEnvironment()
	taskContextLimit := environmentInteger("AGENT_TASK_MODEL_CONTEXT_TOKENS")
	taskEfforts := []string{}
	for _, value := range strings.Split(os.Getenv("AGENT_TASK_MODEL_REASONING_EFFORTS"), ",") {
		if value = strings.TrimSpace(value); value != "" {
			taskEfforts = append(taskEfforts, value)
		}
	}
	taskAPIKey := os.Getenv("AGENT_TASK_MODEL_API_KEY")
	if strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_TASK_MODEL_PROVIDER")), provider.ConversationProviderGateway) && strings.TrimSpace(taskAPIKey) == "" {
		taskAPIKey = os.Getenv("AGENT_PROVIDER_API_KEY")
	}
	conversation := ConversationOptions{
		ReleaseDigest:      agentharness.Digest(strings.TrimSpace(os.Getenv("AGENT_RELEASE_MANIFEST_DIGEST"))),
		RunPlanningTimeout: positiveEnvironmentDuration("AGENT_CONVERSATION_PLANNING_TIMEOUT"),
		ContextBytes:       positiveEnvironmentInteger("AGENT_CONVERSATION_CONTEXT_BYTES"),
		Workers:            positiveEnvironmentInteger("AGENT_CONVERSATION_WORKERS"), MaxParallelTools: positiveEnvironmentInteger("AGENT_CONVERSATION_MAX_PARALLEL_TOOLS"),
		MaxQueuedPerUser: positiveEnvironmentInteger("AGENT_CONVERSATION_MAX_QUEUED_PER_USER"), MaxQueuedPerTenant: positiveEnvironmentInteger("AGENT_CONVERSATION_MAX_QUEUED_PER_TENANT"),
		MaxRunningPerUser: positiveEnvironmentInteger("AGENT_CONVERSATION_MAX_RUNNING_PER_USER"), MaxRunningPerTenant: positiveEnvironmentInteger("AGENT_CONVERSATION_MAX_RUNNING_PER_TENANT"),
		RunTimeout: positiveEnvironmentDuration("AGENT_CONVERSATION_RUN_TIMEOUT"), ExternalCallTimeout: positiveEnvironmentDuration("AGENT_CONVERSATION_EXTERNAL_CALL_TIMEOUT"),
		MaxModelAttempts: positiveEnvironmentInteger("AGENT_CONVERSATION_MODEL_MAX_ATTEMPTS"), ModelRetryBaseDelay: positiveEnvironmentDuration("AGENT_CONVERSATION_MODEL_RETRY_BASE_DELAY"), ModelRetryMaxDelay: positiveEnvironmentDuration("AGENT_CONVERSATION_MODEL_RETRY_MAX_DELAY"),
	}
	return Options{
		ConversationEnabled:                     strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_CONVERSATION_ENABLED")), "true"),
		BaseURL:                                 os.Getenv("AGENT_HTTP_BASE_URL"),
		APIKey:                                  os.Getenv("AGENT_HTTP_API_KEY"),
		AgentID:                                 id,
		Timeout:                                 120 * time.Second,
		ConversationTimezone:                    os.Getenv("AGENT_CONVERSATION_TIMEZONE"),
		ConversationBaseURL:                     model.BaseURL,
		ConversationURL:                         model.URL,
		ConversationAPIKey:                      model.APIKey,
		ConversationModel:                       model.Model,
		ConversationProviderName:                model.Provider,
		ConversationProtocol:                    model.Protocol,
		ConversationContextTokenLimit:           model.ContextTokenLimit,
		ConversationMaxOutputTokens:             model.MaxOutputTokens,
		ConversationChatMaxOutputTokensField:    model.ChatMaxOutputTokensField,
		ConversationImageInput:                  model.ImageInput,
		ConversationStructuredOutput:            model.StructuredOutput,
		ConversationDisableProtocolContinuation: model.DisableProtocolContinuation,
		ConversationReasoningEfforts:            append([]string(nil), model.ReasoningEfforts...),
		ConversationDefaultReasoningEffort:      model.DefaultReasoningEffort,
		ConversationNoToolReasoningEffort:       model.NoToolReasoningEffort,
		ConversationNoToolMaxOutputTokens:       model.NoToolMaxOutputTokens,
		ConversationOptions:                     conversation,
		ReleaseManifestPath:                     strings.TrimSpace(os.Getenv("AGENT_RELEASE_MANIFEST_FILE")),
		ReleaseSourceManifestPath:               strings.TrimSpace(os.Getenv("AGENT_RELEASE_SOURCE_MANIFEST_FILE")),
		ReleaseBuildProvenancePath:              strings.TrimSpace(os.Getenv("AGENT_RELEASE_BUILD_PROVENANCE_FILE")),
		ReleaseEvidenceIndexPath:                strings.TrimSpace(os.Getenv("AGENT_RELEASE_EVIDENCE_INDEX_FILE")),
		ReleaseGateReportPath:                   strings.TrimSpace(os.Getenv("AGENT_RELEASE_GATE_REPORT_FILE")),
		ConversationPlanningModelConfig:         provider.ConversationPlanningModelConfigFromEnvironment(),
		TaskModelBaseURL:                        os.Getenv("AGENT_TASK_MODEL_BASE_URL"),
		TaskModelURL:                            os.Getenv("AGENT_TASK_MODEL_URL"),
		TaskModelAPIKey:                         taskAPIKey,
		TaskModelName:                           os.Getenv("AGENT_TASK_MODEL"),
		TaskModelProviderName:                   os.Getenv("AGENT_TASK_MODEL_PROVIDER"),
		TaskModelProtocol:                       os.Getenv("AGENT_TASK_MODEL_PROTOCOL"),
		TaskModelContextTokenLimit:              taskContextLimit,
		TaskModelMaxOutputTokens:                positiveEnvironmentInteger("AGENT_TASK_MODEL_MAX_OUTPUT_TOKENS"),
		TaskModelChatMaxOutputTokensField:       os.Getenv("AGENT_TASK_MODEL_CHAT_MAX_OUTPUT_TOKENS_FIELD"),
		TaskModelImageInput:                     strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_TASK_MODEL_IMAGE_INPUT")), "true"),
		TaskModelStructuredOutput:               strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_TASK_MODEL_STRUCTURED_OUTPUT")), "true"),
		TaskModelDisableProtocolContinuation:    strings.EqualFold(strings.TrimSpace(os.Getenv("AGENT_TASK_MODEL_PROTOCOL_CONTINUATION")), "false"),
		TaskModelReasoningEfforts:               taskEfforts,
		TaskModelDefaultReasoningEffort:         os.Getenv("AGENT_TASK_MODEL_REASONING_EFFORT"),
		TaskModelNoToolReasoningEffort:          os.Getenv("AGENT_TASK_MODEL_NO_TOOL_REASONING_EFFORT"),
		TaskModelNoToolMaxOutputTokens:          positiveEnvironmentInteger("AGENT_TASK_MODEL_NO_TOOL_MAX_OUTPUT_TOKENS"),
	}
}

func environmentInteger(name string) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	value, err := strconv.Atoi(raw)
	if err != nil {
		return -1
	}
	return value
}

func positiveEnvironmentInteger(name string) int {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return -1
	}
	return value
}

func positiveEnvironmentDuration(name string) time.Duration {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0
	}
	value, err := time.ParseDuration(raw)
	if err != nil || value <= 0 {
		return -1
	}
	return value
}

type Factory struct{ options Options }

func NewFactory(options Options) *Factory { return &Factory{options: options} }

func (f *Factory) ConversationEnabled() bool {
	if f == nil {
		return false
	}
	return f.options.ConversationEnabled || f.options.ConversationProvider != nil || (provider.ConversationModelConfig{Provider: f.options.ConversationProviderName, Protocol: f.options.ConversationProtocol, BaseURL: f.options.ConversationBaseURL, URL: f.options.ConversationURL, APIKey: f.options.ConversationAPIKey, Model: f.options.ConversationModel}).Configured()
}
func (f *Factory) Open(context.Context, agentsdk.ApplicationRef) (agentsdk.Binding, error) {
	return nil, fmt.Errorf("Agent Module host is required")
}
func (f *Factory) OpenModule(ctx context.Context, app agentsdk.ApplicationRef, host modulehost.Host) (result agentsdk.Binding, returnErr error) {
	if err := app.Validate(); err != nil {
		return nil, err
	}
	if host == nil || host.RuntimeID() != app.RuntimeID {
		return nil, fmt.Errorf("Agent Module host identity mismatch")
	}
	if host.Database() == nil || host.Dialect() == nil || host.Migrations() == nil {
		return nil, fmt.Errorf("Agent Module persistence host is incomplete")
	}
	if _, err := sharedoperation.Open(ctx, host.Database(), sharedoperation.AdaptDialect(host.Dialect()), host.Migrations()); err != nil {
		return nil, err
	}
	if _, err := sharedworkerscope.Open(ctx, host.Database(), host.Dialect(), host.Migrations()); err != nil {
		return nil, err
	}
	subjectDialect, ok := host.Dialect().(sharedsubjectlifecycle.Dialect)
	if !ok {
		return nil, fmt.Errorf("Agent Module dialect does not support shared Subject Lifecycle")
	}
	if err := sharedsubjectlifecycle.EnsureSchema(ctx, subjectDialect, host.Migrations()); err != nil {
		return nil, err
	}
	definitionDialect, ok := host.Dialect().(shareddefinition.Dialect)
	if !ok {
		return nil, fmt.Errorf("Agent Module dialect does not support shared Definitions")
	}
	definitionMigrations, err := shareddefinition.SchemaMigrationsForDialect(definitionDialect)
	if err != nil {
		return nil, err
	}
	if err := host.Migrations().ApplyOwnedMigrations(ctx, shareddefinition.MigrationOwner, definitionMigrations); err != nil {
		return nil, fmt.Errorf("apply shared Definition migrations: %w", err)
	}
	migrations, err := agentinfra.SchemaMigrations(host.Migrations().Driver(), host.Migrations().Schema())
	if err != nil {
		return nil, err
	}
	if err := host.Migrations().ApplyOwnedMigrations(ctx, agentstore.MigrationOwner, migrations); err != nil {
		return nil, fmt.Errorf("apply Agent Module migrations: %w", err)
	}
	store, err := agentinfra.NewAgentStore(host.Database(), host.Dialect(), host.Migrations().Driver(), app.RuntimeID)
	if err != nil {
		return nil, err
	}
	externalRunner := provider.New(provider.Config{BaseURL: f.options.BaseURL, APIKey: f.options.APIKey, AgentID: f.options.AgentID, Timeout: f.options.Timeout, Client: f.options.Client})
	modelFactories, err := modeladapter.NewFactoryRegistry(modeladapter.NewHTTPFactory())
	if err != nil {
		return nil, fmt.Errorf("compile Model Adapter Factory registry: %w", err)
	}
	conversationModel := f.options.ConversationProvider
	conversationModelConfig := provider.ConversationModelConfig{Provider: f.options.ConversationProviderName, Protocol: f.options.ConversationProtocol, BaseURL: f.options.ConversationBaseURL, URL: f.options.ConversationURL, APIKey: f.options.ConversationAPIKey, Model: f.options.ConversationModel, MaxOutputTokens: f.options.ConversationMaxOutputTokens, ChatMaxOutputTokensField: f.options.ConversationChatMaxOutputTokensField, ContextTokenLimit: f.options.ConversationContextTokenLimit, ImageInput: f.options.ConversationImageInput, StructuredOutput: f.options.ConversationStructuredOutput, DisableProtocolContinuation: f.options.ConversationDisableProtocolContinuation, ReasoningEfforts: append([]string(nil), f.options.ConversationReasoningEfforts...), DefaultReasoningEffort: f.options.ConversationDefaultReasoningEffort, NoToolReasoningEffort: f.options.ConversationNoToolReasoningEffort, NoToolMaxOutputTokens: f.options.ConversationNoToolMaxOutputTokens, Client: f.options.Client}
	if conversationModel == nil && conversationModelConfig.Configured() {
		conversationModel, err = modelFactories.NewModelAdapter(conversationModelConfig)
		if err != nil {
			return nil, err
		}
	}
	taskModel := f.options.TaskModelProvider
	taskModelConfig := provider.ConversationModelConfig{Provider: f.options.TaskModelProviderName, Protocol: f.options.TaskModelProtocol, BaseURL: f.options.TaskModelBaseURL, URL: f.options.TaskModelURL, APIKey: f.options.TaskModelAPIKey, Model: f.options.TaskModelName, MaxOutputTokens: f.options.TaskModelMaxOutputTokens, ChatMaxOutputTokensField: f.options.TaskModelChatMaxOutputTokensField, ContextTokenLimit: f.options.TaskModelContextTokenLimit, ImageInput: f.options.TaskModelImageInput, StructuredOutput: f.options.TaskModelStructuredOutput, DisableProtocolContinuation: f.options.TaskModelDisableProtocolContinuation, ReasoningEfforts: append([]string(nil), f.options.TaskModelReasoningEfforts...), DefaultReasoningEffort: f.options.TaskModelDefaultReasoningEffort, NoToolReasoningEffort: f.options.TaskModelNoToolReasoningEffort, NoToolMaxOutputTokens: f.options.TaskModelNoToolMaxOutputTokens, Client: f.options.Client}
	if taskModel == nil && taskModelConfig.Configured() {
		taskModel, err = modelFactories.NewModelAdapter(taskModelConfig)
		if err != nil {
			return nil, err
		}
	}
	var taskMemoryRanker agentsdk.MemoryContextRanker
	if ranker, ok := host.(agentsdk.MemoryContextRanker); ok {
		taskMemoryRanker = ranker
	} else if taskModel != nil {
		taskMemoryRanker = provider.NewModelMemoryContextRanker(taskModel)
	}
	taskRunner := agentsdk.TaskRunner(externalRunner)
	var localTaskModelRunner *provider.ModelTaskRunner
	if taskModel != nil {
		localTaskModelRunner = provider.NewModelTaskRunner(taskModel)
		taskRunner = localTaskModelRunner
	}
	interactiveRunner := f.options.InteractiveProvider
	if interactiveRunner == nil && f.ConversationEnabled() && conversationModel != nil {
		interactiveRunner = provider.NewModelInteractiveRunner(conversationModel)
	}
	if interactiveRunner == nil {
		interactiveRunner = externalRunner
	}
	releaseDigest, err := registerConfiguredReleaseManifest(ctx, store, f.options.ReleaseManifestPath, f.options.ReleaseSourceManifestPath, f.options.ReleaseBuildProvenancePath, f.options.ReleaseEvidenceIndexPath, f.options.ReleaseGateReportPath, f.options.ConversationOptions.ReleaseDigest)
	if err != nil {
		return nil, err
	}
	binding, err := newBinding(interactiveRunner, taskRunner, store, agentsdk.DeploymentModeModule)
	if err != nil {
		return nil, err
	}
	binding.localTaskModelRunner = localTaskModelRunner
	opened := false
	defer func() {
		if !opened {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			returnErr = errors.Join(returnErr, binding.Close(cleanupCtx))
		}
	}()
	conversationOptions := f.options.ConversationOptions
	runWorkers := conversationOptions.Workers
	if runWorkers < 2 {
		runWorkers = 2
	}
	if err = binding.taskExecution.ConfigureReleaseDigest(releaseDigest); err != nil {
		return nil, err
	}
	taskEffectLimits := agentexecution.DefaultEffectResourceLimits()
	taskEffectLimits.Model = runWorkers
	if err = binding.taskExecution.ConfigureEffectResourceLimits(taskEffectLimits); err != nil {
		return nil, err
	}
	binding.interactiveEffectLimits = agentexecution.DefaultEffectResourceLimits()
	binding.interactiveEffectLimits.Model = runWorkers
	conversationOptions.ReleaseDigest = releaseDigest
	binding.interactiveRunSlot, err = agentapplication.NewRunExecutionSourceSlot("interactive")
	if err != nil {
		return nil, err
	}
	runSources := []agentapplication.RunExecutionSource{
		agentapplication.NewTaskRunExecutionSource(binding.taskExecution),
		agentapplication.NewChildSupervisionRunExecutionSource(binding.childSupervisor, binding.taskState),
		binding.interactiveRunSlot,
	}
	if f.ConversationEnabled() {
		binding.conversationRunSlot, err = agentapplication.NewRunExecutionSourceSlot("conversation")
		if err != nil {
			return nil, err
		}
		runSources = append(runSources, binding.conversationRunSlot)
	}
	recoveryInterval := runExecutionRecoveryInterval(conversationOptions.Poll)
	binding.runExecution, err = agentapplication.NewRunExecutionRuntime(runWorkers, recoveryInterval, runSources...)
	if err != nil {
		return nil, fmt.Errorf("assemble Agent Run execution runtime: %w", err)
	}
	if conversationOptions.RunPlanningModel == nil && f.options.ConversationPlanningModelConfig.Configured() {
		config := f.options.ConversationPlanningModelConfig
		if config.Client == nil {
			config.Client = f.options.Client
		}
		conversationOptions.RunPlanningModel, err = modelFactories.NewModelAdapter(config)
		if err != nil {
			return nil, fmt.Errorf("configure conversation planning model: %w", err)
		}
	}
	if f.options.TaskAttachmentStorage != nil {
		if err := binding.taskExecution.ConfigureAttachments(f.options.TaskAttachmentStorage, app.RuntimeID); err != nil {
			return nil, err
		}
	}
	deferConversations := false
	if deferred, ok := host.(modulehost.DeferredConversationHost); ok {
		deferConversations = deferred.DeferConversationHostBinding()
	}
	if conversationOptions.MemoryRanker == nil && !deferConversations {
		if ranker, ok := host.(agentsdk.MemoryContextRanker); ok {
			conversationOptions.MemoryRanker = ranker
		} else if conversationModel != nil {
			conversationOptions.MemoryRanker = provider.NewModelMemoryContextRanker(conversationModel)
		}
	}
	if !deferConversations && conversationOptions.PersonalAuthorizer == nil {
		conversationOptions.PersonalAuthorizer, _ = host.(agentsdk.ConversationToolAuthorizer)
	}
	if !deferConversations && conversationOptions.SourceAuthorizationBatcher == nil {
		conversationOptions.SourceAuthorizationBatcher, _ = host.(agentapplication.ConversationSourceAuthorizationBatcher)
	}
	if !deferConversations && conversationOptions.ExecutionAuthorizer == nil {
		conversationOptions.ExecutionAuthorizer, _ = host.(agentsdk.ConversationExecutionAuthorizer)
	}
	if !deferConversations && conversationOptions.CollaborationAuthorizer == nil {
		conversationOptions.CollaborationAuthorizer, _ = host.(agentsdk.ConversationCollaborationAuthorizer)
	}
	if !deferConversations && conversationOptions.MemoryProvider == nil && len(conversationOptions.MemoryProviders) == 0 {
		if registry, ok := host.(agentsdk.MemoryContextProviderRegistry); ok {
			conversationOptions.MemoryProviders = append([]agentsdk.MemoryContextProvider(nil), registry.MemoryContextProviders()...)
		} else {
			conversationOptions.MemoryProvider, _ = host.(agentsdk.MemoryContextProvider)
		}
	}
	conversationRepository := agentstore.NewConversationStore(store)
	conversationProjectors, err := agentstore.ConversationHarnessProjectionHandlers(conversationRepository)
	if err != nil {
		return nil, fmt.Errorf("compile Conversation Harness projectors: %w", err)
	}
	if err = conversationRepository.BindHarnessProjectionHandlers(conversationProjectors...); err != nil {
		return nil, err
	}
	binding.taskExecution.ConfigureMemoryRanker(taskMemoryRanker)
	artifactHost, artifactHosted := host.(modulehost.ArtifactHost)
	if f.ConversationEnabled() && !artifactHosted {
		return nil, fmt.Errorf("Agent conversations require Artifact content storage")
	}
	if artifactHosted {
		artifacts, openErr := sharedartifact.Open(ctx, host.Database(), host.Dialect(), host.Migrations())
		if openErr != nil {
			return nil, fmt.Errorf("open Agent Artifact persistence: %w", openErr)
		}
		if err := store.BindArtifactPersistence(artifacts, artifactHost.ArtifactContentStore(), artifactHost.ArtifactContentWriter()); err != nil {
			return nil, err
		}
		conversationRepository = agentstore.NewConversationStore(store)
		conversationProjectors, err = agentstore.ConversationHarnessProjectionHandlers(conversationRepository)
		if err != nil {
			return nil, fmt.Errorf("compile Conversation Harness projectors: %w", err)
		}
		if err = conversationRepository.BindHarnessProjectionHandlers(conversationProjectors...); err != nil {
			return nil, err
		}
	}
	memoryProviders, err := enterprisememory.NewDefaultProviders(conversationRepository, taskMemoryRanker, agentexecution.WallClock{})
	if err != nil {
		return nil, fmt.Errorf("assemble Enterprise Memory Providers: %w", err)
	}
	if err := binding.taskExecution.ConfigureMemory(memoryProviders, app.RuntimeID); err != nil {
		return nil, err
	}
	if !deferConversations && conversationOptions.ToolHost == nil {
		if authorizer, ok := host.(agentsdk.ConversationToolAuthorizer); ok {
			if _, capable := conversationModel.(agentsdk.ConversationAgentModel); capable {
				conversationOptions.PersonalHost, err = agentapplication.NewPersonalConversationHost(conversationRepository, authorizer, f.options.ConversationTimezone)
				if err != nil {
					return nil, err
				}
				conversationOptions.ToolHost = conversationOptions.PersonalHost
			}
		}
	}
	if !deferConversations && conversationOptions.ToolHost != nil && conversationOptions.ToolAvailability == nil {
		conversationOptions.ToolAvailability, _ = host.(agentsdk.ConversationToolAvailability)
	}
	binding.lifecycleSubjects = []lifecyclecontract.SubjectExecutionHandler{
		agentstore.NewSubjectLifecycle(store, app.RuntimeID),
	}
	if f.ConversationEnabled() {
		assembly := &conversationAssembly{lifetime: ctx, repository: conversationRepository, model: conversationModel, runtimeID: app.RuntimeID, timezone: f.options.ConversationTimezone, options: conversationOptions}
		if deferConversations {
			binding.pendingConversations = assembly
		} else if err := binding.openConversations(assembly, nil); err != nil {
			return nil, err
		}
	}
	if err = binding.runExecution.Start(ctx); err != nil {
		return nil, fmt.Errorf("start Agent Run execution runtime: %w", err)
	}
	adapter, err := agenthttp.NewAdapter(binding)
	if err != nil {
		return nil, err
	}
	binding.adapters = []modulehttp.Adapter{adapter}
	if binding.conversationAdapter != nil {
		binding.adapters = append(binding.adapters, binding.conversationAdapter)
	}
	monitoringProvider, err := agentmonitoring.NewProvider(agentmonitoring.Sources{
		Persistence: conversationRepository,
		Conversation: func() agentmonitoring.RuntimeSource {
			binding.assemblyMu.Lock()
			defer binding.assemblyMu.Unlock()
			return binding.conversations
		},
		Task: binding.taskExecution, Run: binding.runExecution, Control: binding.taskState,
	}, "module")
	if err != nil {
		return nil, fmt.Errorf("assemble Agent monitoring provider: %w", err)
	}
	binding.monitoring = monitoringProvider
	opened = true
	return binding, nil
}

func runExecutionRecoveryInterval(configured time.Duration) time.Duration {
	if configured <= 0 {
		return 500 * time.Millisecond
	}
	return max(configured, 100*time.Millisecond)
}

func registerConfiguredReleaseManifest(ctx context.Context, store *agentstore.Store, path, sourcePath, provenancePath, evidenceIndexPath, gatePath string, configured agentharness.Digest) (agentharness.Digest, error) {
	path, sourcePath, provenancePath, evidenceIndexPath, gatePath = strings.TrimSpace(path), strings.TrimSpace(sourcePath), strings.TrimSpace(provenancePath), strings.TrimSpace(evidenceIndexPath), strings.TrimSpace(gatePath)
	if path == "" {
		if configured != "" || sourcePath != "" || provenancePath != "" || evidenceIndexPath != "" || gatePath != "" {
			return "", fmt.Errorf("AGENT_RELEASE_MANIFEST_FILE is required with release digest, Source Manifest, Build Provenance, Evidence Index, or gate report configuration")
		}
		return agentharness.DevelopmentReleaseDigest(), nil
	}
	if sourcePath == "" || provenancePath == "" || evidenceIndexPath == "" || gatePath == "" {
		return "", fmt.Errorf("AGENT_RELEASE_SOURCE_MANIFEST_FILE, AGENT_RELEASE_BUILD_PROVENANCE_FILE, AGENT_RELEASE_EVIDENCE_INDEX_FILE and AGENT_RELEASE_GATE_REPORT_FILE are required with AGENT_RELEASE_MANIFEST_FILE")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read Release Manifest %s: %w", path, err)
	}
	var manifest releasegovernance.Manifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return "", fmt.Errorf("decode Release Manifest %s: %w", path, err)
	}
	digest := agentharness.Digest(manifest.Digest())
	if configured != "" && configured != digest {
		return "", fmt.Errorf("configured Release Manifest digest does not match %s", path)
	}
	source, err := releaseartifact.DecodeSourceManifestFile(sourcePath)
	if err != nil {
		return "", err
	}
	provenance, err := releaseartifact.DecodeBuildProvenanceFile(provenancePath)
	if err != nil {
		return "", err
	}
	evidenceIndex, err := releaseartifact.DecodeEvidenceIndexFile(evidenceIndexPath)
	if err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve running Agent host binary: %w", err)
	}
	if err = (releaseartifact.ReleaseManifestVerifier{}).Verify(manifest, source, provenance, evidenceIndex, executable); err != nil {
		return "", fmt.Errorf("verify running Release Manifest: %w", err)
	}
	gateRaw, err := os.ReadFile(gatePath)
	if err != nil {
		return "", fmt.Errorf("read Continuous Gate report %s: %w", gatePath, err)
	}
	report, err := agenteval.DecodeContinuousGateReport(gateRaw)
	if err != nil {
		return "", fmt.Errorf("decode Continuous Gate report %s: %w", gatePath, err)
	}
	quality, err := agenteval.NewReleaseQualityAttestation(manifest, report)
	if err != nil {
		return "", fmt.Errorf("bind Continuous Gate report to Release Manifest: %w", err)
	}
	if !quality.Passed() {
		return "", fmt.Errorf("Continuous Gate report for Release %s did not pass", manifest.Digest())
	}
	if err = agentstore.NewReleaseManifestStore(store).RegisterEvaluated(ctx, manifest, quality); err != nil {
		return "", fmt.Errorf("register evaluated Release Manifest: %w", err)
	}
	return digest, nil
}

type binding struct {
	assemblyMu              sync.Mutex
	runner                  agentsdk.InteractiveRunner
	localTaskModelRunner    *provider.ModelTaskRunner
	taskExecution           *agentapplication.TaskExecutionService
	childSupervisor         *agentexecution.ChildSupervisor
	runExecution            *agentapplication.RunExecutionRuntime
	conversationRunSlot     *agentapplication.RunExecutionSourceSlot
	interactiveRunSlot      *agentapplication.RunExecutionSourceSlot
	definitions             agentpersistence.DefinitionRepository
	state                   agentpersistence.AgentStateRepository
	runs                    agentpersistence.AgentTaskRunRepository
	lifecycle               dataaccess.LifecycleBatchRepository
	lifecycleSubjects       []lifecyclecontract.SubjectExecutionHandler
	dialogState             agentsdk.AgentDialogStateService
	taskState               *agentapplication.TaskStateService
	interactive             agentpersistence.AgentInteractiveStateService
	adapters                []modulehttp.Adapter
	mode                    agentsdk.DeploymentMode
	conversations           *agentapplication.ConversationService
	conversationAdapter     modulehttp.Adapter
	pendingConversations    *conversationAssembly
	conversationToolActions []actioncontract.ActionDefinition
	monitoring              monitoringmodulehost.Provider
	monitoringControls      *agentapplication.TaskOperationsService
	interactiveEffectLimits agentexecution.EffectResourceLimits
	applicationHostBound    bool
	closed                  bool
}

func newBinding(r agentsdk.InteractiveRunner, taskRunner agentsdk.TaskRunner, store *agentstore.Store, m agentsdk.DeploymentMode) (*binding, error) {
	repositories := agentstore.NewRepositories(store)
	taskProjectors, err := agentstore.TaskHarnessProjectionHandlers(repositories.TaskRunStore())
	if err != nil {
		return nil, fmt.Errorf("compile Task Harness projectors: %w", err)
	}
	if err = repositories.TaskRunStore().BindHarnessProjectionHandlers(taskProjectors...); err != nil {
		return nil, err
	}
	state := repositories.AgentStateRepository()
	runs := repositories.AgentTaskRunRepository()
	interactiveRuns, _ := runs.(agentpersistence.AgentInteractiveRunRepository)
	taskState := agentapplication.NewTaskStateService(runs)
	if err = taskState.ValidateHarnessCapabilities(); err != nil {
		return nil, fmt.Errorf("compile Task Harness capabilities: %w", err)
	}
	childSupervisor, err := taskState.NewChildSupervisor()
	if err != nil {
		return nil, err
	}
	interactiveState := agentapplication.NewInteractiveStateService(interactiveRuns)
	if err = interactiveState.ValidateHarnessCapabilities(); err != nil {
		return nil, fmt.Errorf("compile Interactive Harness capabilities: %w", err)
	}
	if interactiveState.HarnessCapabilityDigest() != taskState.HarnessCapabilityDigest() {
		return nil, fmt.Errorf("Task and Interactive Harness capability digests differ")
	}
	taskExecution := agentapplication.NewTaskExecutionService(taskState, taskRunner, "")
	if err = taskExecution.ValidateExecutionCapabilities(); err != nil {
		return nil, fmt.Errorf("compile Task execution capabilities: %w", err)
	}
	slog.Info("compiled Agent Harness capabilities", "digest", taskState.HarnessCapabilityDigest(), "task_state_digest", taskState.StateCapabilityDigest(), "interactive_state_digest", interactiveState.StateCapabilityDigest(), "task_execution_digest", taskExecution.ExecutionCapabilityDigest())
	return &binding{runner: r, taskExecution: taskExecution, childSupervisor: childSupervisor, definitions: repositories.DefinitionRepository(), state: state, runs: runs, lifecycle: repositories.LifecycleBatchRepository(), dialogState: agentapplication.NewDialogStateService(state), taskState: taskState, interactive: interactiveState, mode: m}, nil
}
func (b *binding) Descriptor() agentsdk.Descriptor {
	descriptor := agentsdk.Descriptor{ProtocolVersion: agentsdk.ProtocolVersionV2, Mode: b.mode, Capabilities: []string{agentsdk.CapabilityTaskStart, agentsdk.CapabilityTaskPoll, agentsdk.CapabilityTaskCancel, agentsdk.CapabilityInteractiveRun, "dialog.state", "execution.state", "structured_output", "usage", "tool_callback", agentsdk.CapabilityLifecycleExecute}}
	if b.conversations != nil {
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationV1)
	}
	if b.conversations != nil && b.conversations.ConversationStreaming() {
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationStreamV1)
	}
	if b.conversations != nil && b.conversations.ConversationExecutionEnabled() {
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityConversationExecutionV1, agentsdk.CapabilityConversationCollaborationV1)
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityScheduledConversationTask)
		descriptor.Capabilities = append(descriptor.Capabilities, agentsdk.CapabilityBusinessEventConversationTask)
	}
	return descriptor
}
func (b *binding) TaskRunner() agentsdk.TaskRunner                        { return b.taskExecution }
func (b *binding) InteractiveRunner() agentsdk.InteractiveRunner          { return b.runner }
func (b *binding) DialogState() agentsdk.AgentDialogStateService          { return b.dialogState }
func (b *binding) AgentTaskState() agentpersistence.AgentTaskStateService { return b.taskState }
func (b *binding) AgentInteractiveState() agentpersistence.AgentInteractiveStateService {
	return b.interactive
}
func (b *binding) HTTPAdapters() []modulehttp.Adapter {
	b.assemblyMu.Lock()
	defer b.assemblyMu.Unlock()
	return append([]modulehttp.Adapter(nil), b.adapters...)
}
func (b *binding) AuthorizationActions() ([]actioncontract.ActionDefinition, error) {
	definitions, err := capability.AuthorizationActions()
	if err != nil {
		return nil, err
	}
	b.assemblyMu.Lock()
	adapters := append([]modulehttp.Adapter(nil), b.adapters...)
	conversationToolActions := cloneActionDefinitions(b.conversationToolActions)
	applicationHostBound := b.applicationHostBound
	b.assemblyMu.Unlock()
	definitions, err = mergeAuthorizationActions(definitions, conversationToolActions)
	if err != nil {
		return nil, err
	}
	adapters = b.HTTPAdapters()
	mounted := map[string]bool{}
	for _, adapter := range adapters {
		for _, route := range adapter.Routes() {
			mounted[route.Action.Key] = true
		}
	}
	result := make([]actioncontract.ActionDefinition, 0, len(definitions))
	for _, definition := range definitions {
		// The authenticated direct-task ingress and Monitoring recovery grant are
		// configured before Runtime supplies the application authorization host.
		// Keep both Actions visible during project activation while leaving every
		// other unmounted HTTP Action fail-closed.
		prebindAction := definition.Key == agentsdk.ActionAgentTaskRunsStart || definition.Key == agentsdk.ActionAgentTasksRetry
		if definition.HTTP == nil || mounted[definition.Key] || (!applicationHostBound && prebindAction) {
			result = append(result, definition)
		}
	}
	return result, nil
}

func cloneActionDefinitions(definitions []actioncontract.ActionDefinition) []actioncontract.ActionDefinition {
	result := make([]actioncontract.ActionDefinition, 0, len(definitions))
	for _, definition := range definitions {
		result = append(result, actioncontract.CloneDefinition(definition))
	}
	return result
}

func mergeAuthorizationActions(base, additions []actioncontract.ActionDefinition) ([]actioncontract.ActionDefinition, error) {
	result := make([]actioncontract.ActionDefinition, 0, len(base)+len(additions))
	seen := make(map[string]actioncontract.ActionDefinition, len(base)+len(additions))
	for _, source := range append(cloneActionDefinitions(base), additions...) {
		definition, err := actioncontract.NormalizeDefinition(source)
		if err != nil {
			return nil, fmt.Errorf("normalize Agent authorization Action %q: %w", source.Key, err)
		}
		if previous, duplicate := seen[definition.Key]; duplicate {
			if reflect.DeepEqual(previous, definition) {
				continue
			}
			return nil, fmt.Errorf("Agent authorization Action %q has conflicting definitions", definition.Key)
		}
		seen[definition.Key] = definition
		result = append(result, actioncontract.CloneDefinition(definition))
	}
	return result, nil
}
func (b *binding) BindApplicationHost(host modulehost.ApplicationHost) error {
	b.assemblyMu.Lock()
	defer b.assemblyMu.Unlock()
	if b.closed {
		return fmt.Errorf("Agent Module binding is closed")
	}
	if b.applicationHostBound {
		return nil
	}
	var conversationHost modulehost.ConversationApplicationHost
	if b.pendingConversations != nil {
		var ok bool
		conversationHost, ok = host.(modulehost.ConversationApplicationHost)
		if !ok || conversationHost.ConversationAuthorizer() == nil {
			return fmt.Errorf("deferred Agent conversations require a current application authorizer")
		}
	}
	ledger, _ := b.runs.(agentpersistence.AgentToolCallLedger)
	monitoringControls := agentapplication.NewTaskOperationsService(b.taskState, host.AuditAgent(), b.taskExecution.Wake)
	adapter, err := agentcomposition.BindApplicationAdapter(agentcomposition.ApplicationAdapterDependencies{
		Binding: b, DialogState: b.dialogState, TaskState: b.taskState, InteractiveState: b.interactive,
		ToolLedger: ledger, TaskExecution: b.taskExecution, InteractiveRunner: b.runner, Host: host, TaskOperations: monitoringControls,
		InteractiveRunSlot:              b.interactiveRunSlot,
		InteractiveEffectResourceLimits: b.interactiveEffectLimits,
	})
	if err != nil {
		return err
	}
	if b.localTaskModelRunner != nil {
		taskHost := host.TaskAgent()
		proposals := agentapplication.NewProposalService(b.dialogState, host.ProposalAgent(), host.AuditAgent(), b.taskExecution)
		tools := agentapplication.NewTaskToolService(b.taskState, ledger, taskHost, proposals)
		b.localTaskModelRunner.BindToolInvoker(func(ctx context.Context, request agentsdk.TaskRequest, call agentsdk.ConversationToolCall, input map[string]any) (any, error) {
			operationKey, keyErr := agentapplication.DeriveTaskToolIdempotencyKey(request, call.Name, input)
			if keyErr != nil {
				return nil, keyErr
			}
			result, invokeErr := tools.InvokeForTaskRunner(ctx, agentapplication.TaskToolInvocation{
				Credential: request.ExecutionCredential, TenantID: request.TenantID, TaskRunID: request.TaskRunID,
				Tool: call.Name, IdempotencyKey: operationKey, Input: input,
			})
			if invokeErr != nil {
				return nil, invokeErr
			}
			switch result.Status {
			case "executed":
				return result.Output, nil
			case "proposal_required":
				proposal, ok := result.Proposal.(agentsdk.AgentProposal)
				if !ok || strings.TrimSpace(proposal.ProposalID) == "" {
					return nil, fmt.Errorf("Agent task proposal result is invalid")
				}
				return provider.ModelTaskToolResult{Status: result.Status, ApprovalProposalID: proposal.ProposalID}, nil
			default:
				return nil, fmt.Errorf("Agent task tool did not execute")
			}
		})
		if events, ok := taskHost.(modulehost.TaskRuntimeEventHost); ok {
			b.localTaskModelRunner.BindEventPublisher(events.PublishTaskRuntimeEvent)
		}
	}
	if b.pendingConversations != nil {
		if err := b.openConversations(b.pendingConversations, conversationHost); err != nil {
			return err
		}
		b.pendingConversations = nil
	}
	b.adapters = []modulehttp.Adapter{adapter}
	b.monitoringControls = monitoringControls
	if b.conversationAdapter != nil {
		b.adapters = append(b.adapters, b.conversationAdapter)
	}
	b.applicationHostBound = true
	return nil
}
func (b *binding) AgentStateRepository() agentpersistence.AgentStateRepository     { return b.state }
func (b *binding) AgentTaskRunRepository() agentpersistence.AgentTaskRunRepository { return b.runs }
func (b *binding) DefinitionRepository() agentpersistence.DefinitionRepository     { return b.definitions }
func (b *binding) LifecycleExecutor(archives lifecyclecontract.ArchiveWriter) lifecyclecontract.OwnerLifecycleExecutor {
	return agentapplication.NewLifecycleExecutor(b.lifecycle, archives)
}
func (b *binding) LifecycleSubjectHandlers() []lifecyclecontract.SubjectExecutionHandler {
	return append([]lifecyclecontract.SubjectExecutionHandler(nil), b.lifecycleSubjects...)
}
func (b *binding) Conversations() agentsdk.ConversationService {
	if b.conversations == nil {
		return nil
	}
	return b.conversations
}
func (b *binding) MonitoringProvider() monitoringmodulehost.Provider {
	if b == nil {
		return nil
	}
	return b.monitoring
}
func (b *binding) Close(ctx context.Context) error {
	if b == nil {
		return nil
	}
	b.assemblyMu.Lock()
	defer b.assemblyMu.Unlock()
	b.closed = true
	b.pendingConversations = nil
	var closeErr error
	if b.runExecution != nil {
		if _, err := b.runExecution.Drain(ctx); err != nil {
			closeErr = errors.Join(closeErr, err)
		}
	}
	if b.conversations != nil {
		closeErr = errors.Join(closeErr, b.conversations.Close())
	}
	return closeErr
}

var _ agentsdk.Factory = (*Factory)(nil)
var _ agentsdk.Binding = (*binding)(nil)
var _ modulehost.Factory = (*Factory)(nil)
var _ modulehost.ApplicationHostBinder = (*binding)(nil)
var _ agentpersistence.Binding = (*binding)(nil)
var _ agentsdk.AgentDialogStateBinding = (*binding)(nil)
var _ agentpersistence.ExecutionStateBinding = (*binding)(nil)
var _ modulehttp.Provider = (*binding)(nil)
var _ actioncontract.Provider = (*binding)(nil)
var _ agentlifecycle.Binding = (*binding)(nil)
var _ agentlifecycle.SubjectBinding = (*binding)(nil)
