package application

import (
	"context"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	appdefinition "github.com/domainry/domainry-agent/internal/definition"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	agentexecution "github.com/domainry/domainry-agent/internal/execution"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

// ConversationService is the public API facade and composition owner. Each
// use-case object retains only the compiled state graph and an explicit role
// registry; none of them can reach facade lifecycle or composition methods.
type conversationAgentUseCases struct {
	*conversationUseCaseState
	conversationAgentUseCasesDependencies
}
type conversationArtifactUseCases struct {
	*conversationUseCaseState
	conversationArtifactUseCasesDependencies
}
type conversationCollaborationUseCases struct {
	*conversationUseCaseState
	conversationCollaborationUseCasesDependencies
}
type conversationContentUseCases struct {
	*conversationUseCaseState
	conversationContentUseCasesDependencies
}
type conversationContextUseCases struct {
	*conversationUseCaseState
	conversationContextUseCasesDependencies
}
type conversationExecutionUseCases struct {
	*conversationUseCaseState
	conversationExecutionUseCasesDependencies
}
type conversationModelUseCases struct {
	*conversationUseCaseState
	conversationModelUseCasesDependencies
}
type conversationTaskUseCases struct {
	*conversationUseCaseState
	conversationTaskUseCasesDependencies
}
type conversationToolUseCases struct {
	*conversationUseCaseState
	conversationToolUseCasesDependencies
	modelEffectPreflight conversationModelEffectPreflight
}

// conversationUseCaseGraph exists only at composition time. A use case never
// receives this concrete graph: each role sees its own minimum interface below.
type conversationUseCaseGraph struct {
	*conversationUseCaseState
	conversationCoreRole
	*conversationAgentUseCases
	*conversationArtifactUseCases
	*conversationCollaborationUseCases
	*conversationContentUseCases
	*conversationContextUseCases
	*conversationExecutionUseCases
	*conversationModelUseCases
	*conversationTaskUseCases
	*conversationToolUseCases
}

type conversationAgentUseCasesDependencies interface {
	Artifact(context.Context, string, int64, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactVersion, error)
	ConversationTask(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.ConversationTaskDetail, error)
	authorize(agentsdk.ConversationAuthority) error
	authorizeCollaboration(context.Context, string, *agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) error
	beginCatalogEvaluation(context.Context) (context.Context, func())
	checkProspectiveDelegationSources(context.Context, []agentsdk.ConversationRunReference, agentsdk.ConversationAuthority, agentsdk.ConversationAuthority) error
	conversationModelByKey(string) agentsdk.ConversationModel
	conversationModelDescriptor(string) (agentsdk.ConversationModelDescriptor, error)
	conversationModelPrice(string) (agentsdk.ConversationModelPrice, bool)
	conversationTaskRecord(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.ConversationTask, error)
	delegationExecutionAgent(context.Context, string, agentsdk.ConversationAuthority) (*agentsdk.ConversationAgentSnapshot, agentsdk.ConversationAuthority, error)
	executionCatalog(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	prepareAgentExecutionBinding(context.Context, agentsdk.ConversationAgentWrite, agentsdk.ConversationAuthority) error
	projectConversationDelegation(context.Context, agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) (agentsdk.ConversationDelegationDetail, error)
	projectConversationTask(context.Context, agentsdk.ConversationTask, agentsdk.ConversationAuthority, bool) (agentsdk.ConversationTaskDetail, error)
	registeredExecutionCatalog(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
}

type conversationArtifactUseCasesDependencies interface {
	authorize(agentsdk.ConversationAuthority) error
	sourceAccessContext(context.Context) (context.Context, context.CancelFunc)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
}

type conversationCollaborationUseCasesDependencies interface {
	conversationDelegationAuthorizationDependencies
	Artifact(context.Context, string, int64, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactVersion, error)
	MatchConversationAgents(context.Context, agentsdk.ConversationAgentMatchRequest, agentsdk.ConversationAuthority) (agentsdk.ConversationAgentMatchPage, error)
	authorize(agentsdk.ConversationAuthority) error
	authorizeConversationExecution(context.Context, string, string, string, agentsdk.ConversationAuthority) error
	checkCompletionAssessments(context.Context, agentsdk.ConversationTaskBrief, []agentsdk.ConversationConditionAssessment, agentsdk.ConversationAuthority, string) error
	checkCompletionReceipts(context.Context, []agentsdk.ConversationResultReference, agentsdk.ConversationAuthority, string) error
	checkRunSources(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) error
	checkRunSourcesBatch(context.Context, []agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) error
	checkVerificationSources(context.Context, *agentsdk.ConversationDeliveryVerification, agentsdk.ConversationAuthority, string) error
	collaborationRepository() (persistence.ConversationCollaborationRepository, error)
	conversationAgent(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.ConversationAgent, error)
	conversationResultSlice(agentsdk.ConversationResultRead, agentsdk.ConversationToolResult) (agentsdk.ConversationResultSlice, error)
	conversationTaskRecord(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.ConversationTask, error)
	downloadArtifact(context.Context, string, agentsdk.ConversationAuthority, bool) (agentsdk.ConversationArtifactDownload, error)
	executionPublicationContext(context.Context, string, persistence.ConversationSourceRelease, agentsdk.ConversationAuthority) (context.Context, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	freezeConversationAgent(context.Context, string, agentsdk.ConversationAuthority) (*agentsdk.ConversationAgentSnapshot, error)
	inheritedConversationRunImages(context.Context, string, string, int, agentsdk.ConversationAuthority) ([]agentsdk.ConversationContentBlock, error)
	inspectDelegationOutcome(context.Context, agentsdk.ConversationDelegation, agentsdk.ConversationDelegationUpdate, agentsdk.ConversationAuthority) (agentsdk.ConversationDelegationDetail, error)
	prepareConversationTaskStart(context.Context, agentsdk.ConversationTaskStart, agentsdk.ConversationAuthority, string, string, map[string]struct{}) (agentsdk.ConversationTask, error)
	projectConversationTask(context.Context, agentsdk.ConversationTask, agentsdk.ConversationAuthority, bool) (agentsdk.ConversationTaskDetail, error)
	requireConversationImageModel(context.Context, []agentsdk.ConversationContentBlock) error
	selectConversationAgent(context.Context, *agentsdk.ConversationAgentSnapshot, agentsdk.ConversationAuthority) (context.Context, error)
	signal()
	signalConversationTasks()
	sourceAccessContext(context.Context) (context.Context, context.CancelFunc)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
	validateAgentSharingSubjects(context.Context, agentsdk.ConversationAuthority, []string) error
}

type conversationContentUseCasesDependencies interface {
	DownloadAttachment(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationAttachmentDownload, error)
	authorize(agentsdk.ConversationAuthority) error
	authorizeCollaborationConversation(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeCollaborationID(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationExecution(context.Context, string, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationRecord(context.Context, string, string, persistence.ConversationToolExecution, agentsdk.ConversationAuthority, map[string]conversationCompiledTool, map[string]bool, string) error
	authorizeOwnedExecutionSnapshot(context.Context, string, persistence.ConversationToolExecution, agentsdk.ConversationAuthority, string) error
	authorizeStoredToolResult(context.Context, agentsdk.ConversationToolRequest, agentsdk.ConversationToolResult) error
	checkRunSources(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) error
	collaborationRepository() (persistence.ConversationCollaborationRepository, error)
	conversationToolAvailable(context.Context, agentsdk.ConversationAuthority, string) (bool, error)
	currentConversationModelDescriptor(context.Context) (agentsdk.ConversationModelDescriptor, error)
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	delegationDeliverySourceContext(context.Context, agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) (context.Context, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	freezeConversationAgent(context.Context, string, agentsdk.ConversationAuthority) (*agentsdk.ConversationAgentSnapshot, error)
	projectConversationDelegation(context.Context, agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) (agentsdk.ConversationDelegationDetail, error)
	readConversationImage(context.Context, agentsdk.ConversationImageReference, agentsdk.ConversationAuthority) ([]byte, error)
	selectConversationAgent(context.Context, *agentsdk.ConversationAgentSnapshot, agentsdk.ConversationAuthority) (context.Context, error)
	sharedEvidenceAuthority(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) (agentsdk.ConversationAuthority, error)
	sourceAccessContext(context.Context) (context.Context, context.CancelFunc)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
}

type conversationContextUseCasesDependencies interface {
	conversationSourceAuditDependencies
	Get(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.Conversation, error)
	authorize(agentsdk.ConversationAuthority) error
	conversationArchivedExecutionLinkMessage(context.Context, persistence.ConversationClaim, agentsdk.ConversationSummary) (agentsdk.ConversationModelMessage, error)
	conversationContextLimit(context.Context) int
	conversationForkContext(context.Context, persistence.ConversationClaim) ([]agentsdk.ConversationModelMessage, []agentsdk.ConversationRunReference, error)
	conversationProfile(context.Context) (*appdefinition.Profile, error)
	conversationRunLimits(persistence.ConversationClaim) (int, int, int, time.Duration)
	conversationStepInputBytes(context.Context, agentsdk.ConversationStepRequest) (int, error)
	currentConversationModelDescriptor(context.Context) (agentsdk.ConversationModelDescriptor, error)
	executionCatalogForRun(context.Context, persistence.ConversationClaim) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	generateConversationSummary(context.Context, persistence.ConversationClaim, int, agentsdk.ConversationModelRequest, enterpriseconversation.ModelInvocationBoundary) (agentsdk.ConversationModelResult, error)
	interactiveConversationTerminalContract(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest, int) (interactiveTerminalContract, error)
}

type conversationExecutionUseCasesDependencies interface {
	conversationAuthorizedResultDependencies
	conversationExecutionTerminalDependencies
	Attachment(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationAttachment, error)
	admitConversationInput(context.Context, persistence.ConversationClaim, int, string) error
	admitConversationStepContext(agentsdk.ConversationStepRequest, string, int64) error
	appendConversationDisagreements(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error)
	appendConversationPeerInbox(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error)
	authorize(agentsdk.ConversationAuthority) error
	authorizeCollaboration(context.Context, string, *agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) error
	authorizeCollaborationConversation(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeCollaborationID(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
	authorizeConversationExecution(context.Context, string, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationModelInput(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) error
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	authorizeStoredToolResult(context.Context, agentsdk.ConversationToolRequest, agentsdk.ConversationToolResult) error
	authorizedConversationResult(context.Context, agentsdk.ConversationResultReference, agentsdk.ConversationAuthority, map[string]conversationCompiledTool, map[string]bool, string) (agentsdk.ConversationToolResult, error)
	beginCatalogEvaluation(context.Context) (context.Context, func())
	beginConversationModelAttempt(context.Context, persistence.ConversationClaim, int) (agentsdk.ConversationModelAttempt, error)
	beginSourceAuthorizationEvaluation(context.Context) (context.Context, func() error)
	catalogEvaluationCache(context.Context, agentsdk.ConversationAuthority) (*conversationCatalogEvaluation, string)
	checkRunSources(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) error
	collaborationRepository() (persistence.ConversationCollaborationRepository, error)
	compileCatalogSnapshot([]byte) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	compiledConversationTools([]agentsdk.ConversationToolDefinition) (map[string]conversationCompiledTool, error)
	completeConversationModelAttempt(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelAttempt, map[string]any) error
	conversationContextLimit(context.Context) int
	conversationContextSourceRequest(context.Context, persistence.ConversationClaim, string, int) (agentsdk.ConversationContextSourceRequest, error)
	conversationInputAuthorizationEpoch(context.Context, persistence.ConversationClaim, int) (string, error)
	conversationModel(context.Context) agentsdk.ConversationModel
	conversationModelByKey(string) agentsdk.ConversationModel
	conversationModelDescriptor(string) (agentsdk.ConversationModelDescriptor, error)
	conversationModelPolicyVersion(enterpriseconversation.ModelControlDescriptor) string
	conversationModelPrice(string) (agentsdk.ConversationModelPrice, bool)
	conversationResultSlice(agentsdk.ConversationResultRead, agentsdk.ConversationToolResult) (agentsdk.ConversationResultSlice, error)
	conversationRunLimits(persistence.ConversationClaim) (int, int, int, time.Duration)
	conversationStepBudgetPolicy(string) (conversationStepBudgetPolicy, error)
	currentConversationModelDescriptor(context.Context) (agentsdk.ConversationModelDescriptor, error)
	executeConversationToolEffectBatch(context.Context, *agentexecution.RunSession, persistence.ConversationClaim, persistence.ConversationExecutionStep, []agentsdk.ConversationToolCall) ([]agentsdk.ConversationToolResult, bool, error)
	executionCatalogForRun(context.Context, persistence.ConversationClaim) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	failConversationModelAttempt(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelAttempt, error) error
	generateConversationSummary(context.Context, persistence.ConversationClaim, int, agentsdk.ConversationModelRequest, enterpriseconversation.ModelInvocationBoundary) (agentsdk.ConversationModelResult, error)
	hydrateConversationStepRequest(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error)
	invalidateConversationInputAfterRevocation(context.Context, persistence.ConversationClaim, int, error) error
	modelControlForDescriptor(agentsdk.ConversationModelDescriptor) (enterpriseconversation.ModelControlDescriptor, error)
	plannedToolEffectProgressEligible(persistence.ConversationExecutionStep, []agentsdk.ConversationToolCall) bool
	reauthorizeConversationContextSources(context.Context, persistence.ConversationClaim, *agentsdk.ConversationContextManifest, []agentsdk.ConversationStepMessage, string, int) error
	refreshConversationContextSources(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest, int) (agentsdk.ConversationStepRequest, error)
	resumePendingConversationModelRetry(context.Context) error
	runConversationModelEffect(context.Context, conversationModelEffectCommand) (enterpriseconversation.ModelEffectResult, error)
	signal()
	signalConversationFollowUps()
	sourceAccessContext(context.Context) (context.Context, context.CancelFunc)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
	sourceReleaseContext(context.Context, string, string, agentsdk.ConversationAuthority, agentsdk.ConversationAuthority, []agentsdk.ConversationRunReference) (context.Context, error)
}

type conversationModelUseCasesDependencies interface {
	admitConversationExecutionStep(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationAgentModel) (admittedConversationExecutionStep, error)
	admitConversationModelInput(context.Context, agentsdk.ConversationModel, agentsdk.ConversationModelRequest) error
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
	authorizeConversationModelInput(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) error
	conversationLifecycleModelKey(context.Context) string
	conversationModelPolicyVersion(enterpriseconversation.ModelControlDescriptor) string
	conversationStepInputMeasurement(context.Context, agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, bool, error)
	dispatchConversationModelCompletedLifecycle(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelAttempt, string, map[string]any)
	dispatchConversationModelRequestLifecycle(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelAttempt, *agentsdk.ConversationModelRequest, *agentsdk.ConversationStepRequest) error
	evaluateConversationLifecyclePolicies(context.Context, agentsdk.ConversationLifecycleEvent) (agentsdk.ConversationLifecycleDecision, error)
	finalizeConversationStepContext(context.Context, agentsdk.ConversationStepRequest, int) (agentsdk.ConversationStepRequest, error)
	hydrateConversationModelRequest(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) (agentsdk.ConversationModelRequest, error)
	observeConversationLifecycle(context.Context, agentsdk.ConversationLifecycleEvent)
}

type conversationTaskUseCasesDependencies interface {
	conversationAuthorizedResultDependencies
	conversationDelegationAuthorizationDependencies
	conversationTaskArtifactDependencies
	Artifact(context.Context, string, int64, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactVersion, error)
	Artifacts(context.Context, agentsdk.ConversationArtifactQuery, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactPage, error)
	Cancel(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Resume(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Run(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	authorize(agentsdk.ConversationAuthority) error
	authorizeCollaborationTask(context.Context, agentsdk.ConversationTask, string, agentsdk.ConversationAuthority) error
	authorizeConversationExecution(context.Context, string, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	availableExecutionCatalog(context.Context, agentsdk.ConversationAuthority, []agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	checkCompletionAssessments(context.Context, agentsdk.ConversationTaskBrief, []agentsdk.ConversationConditionAssessment, agentsdk.ConversationAuthority, string) error
	checkCompletionReceipts(context.Context, []agentsdk.ConversationResultReference, agentsdk.ConversationAuthority, string) error
	checkRunSourcesBatch(context.Context, []agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) error
	collaborationRepository() (persistence.ConversationCollaborationRepository, error)
	conversationExecutionAgentID(agentsdk.Conversation) string
	conversationModelByKey(string) agentsdk.ConversationModel
	conversationToolAvailable(context.Context, agentsdk.ConversationAuthority, string) (bool, error)
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	dependencyStateCollections(context.Context, []agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) ([][]agentsdk.ConversationDependencyState, error)
	dependencyStates(context.Context, agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) ([]agentsdk.ConversationDependencyState, error)
	dispatchConversationQueuedTaskFinishedLifecycle(context.Context, agentsdk.ConversationTask, agentsdk.ConversationAuthority)
	executionCatalog(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	freezeConversationAgent(context.Context, string, agentsdk.ConversationAuthority) (*agentsdk.ConversationAgentSnapshot, error)
	inheritedConversationRunImages(context.Context, string, string, int, agentsdk.ConversationAuthority) ([]agentsdk.ConversationContentBlock, error)
	registeredExecutionCatalog(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	requireConversationImageModel(context.Context, []agentsdk.ConversationContentBlock) error
	resolveConversationModelSelectionWithRequirements(*agentsdk.ConversationModelRequestSelection, string, string, conversationModelRoutingRequirements) (*agentsdk.ConversationModelSelection, error)
	selectConversationAgent(context.Context, *agentsdk.ConversationAgentSnapshot, agentsdk.ConversationAuthority) (context.Context, error)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
}

type conversationToolUseCasesDependencies interface {
	admitConversationModelInvocation(context.Context, persistence.ConversationClaim, enterpriseconversation.ModelEffectRequest) (conversationModelInvocation, error)
	appendConversationRunProgress(context.Context, persistence.ConversationClaim, string, string, string, string, string, string) error
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
	bindConversationToolEffectClaim(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolRequest, error)
	bindConversationToolEffectClaims(context.Context, []agentsdk.ConversationToolRequest) ([]agentsdk.ConversationToolRequest, error)
	conversationOptions() ConversationOptions
	conversationRepository() persistence.ConversationRepository
	conversationToolProtocols() *conversationToolProtocolRegistry
	conversationMemoryEffectRequest(context.Context, persistence.ConversationClaim, []agentsdk.AgentMemoryCandidate) (enterpriseconversation.MemoryEffectRequest, string, error)
	conversationMemorySnapshotRequest(context.Context, persistence.ConversationClaim, agentsdk.Conversation) (agentsdk.MemoryContextRequest, error)
	conversationModelAdmissions() *conversationModelAdmissionController
	conversationModelPolicyVersion(enterpriseconversation.ModelControlDescriptor) string
	conversationToolSourceAttachments(context.Context, persistence.ConversationClaim, []agentsdk.ConversationStepMessage) ([]agentsdk.ConversationSourceAttachment, error)
	conversationToolAvailable(context.Context, agentsdk.ConversationAuthority, string) (bool, error)
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	dispatchConversationToolBeforeLifecycle(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition) error
	dispatchConversationToolResultLifecycle(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition, agentsdk.ConversationToolResult)
	executionCatalogForRun(context.Context, persistence.ConversationClaim) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	executeConversationCode(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall) (agentsdk.ConversationToolResult, error)
	executeConversationCoding(context.Context, agentsdk.ConversationToolRequest, bool) (agentsdk.ConversationToolResult, error)
	generateConversationReplyAttemptWithModel(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest, agentsdk.ConversationModel) (agentsdk.ConversationModelResult, error)
	invokeAdmittedConversationExecutionStep(context.Context, admittedConversationExecutionStep) (agentsdk.ConversationStepResult, error)
	modelForEffectControl(enterpriseconversation.ModelControlDescriptor) (agentsdk.ConversationModel, error)
	rejectConversationToolArguments(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition, error) (agentsdk.ConversationToolResult, error)
	rejectConversationToolArgumentsBatch(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, []agentsdk.ConversationToolCall, []agentsdk.ConversationToolDefinition, []error) ([]agentsdk.ConversationToolResult, error)
	readConversationExecution(context.Context, agentsdk.ConversationToolRequest) agentsdk.ConversationToolResult
	readConversationToolResult(context.Context, agentsdk.ConversationToolRequest) agentsdk.ConversationToolResult
	reauthorizeExecutionInputs(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep) error
	repositoryCapabilities() *conversationRepositoryPorts
	resolveConversationClaimAuthorization(context.Context, persistence.ConversationClaim, string) (agentsdk.ConversationExecutionAuthorization, error)
	resolveConversationMemorySnapshot(context.Context, agentsdk.MemoryContextRequest, string, time.Time) (agentsdk.MemoryContextSnapshot, error)
	signalConversationFollowUps()
	submitConversationMemoryCandidates(context.Context, agentsdk.MemoryContextRequest, []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error)
	toolInteraction(context.Context, persistence.ConversationClaim, int, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition, string) (persistence.ConversationInteractionRecord, bool, error)
	waitConversation(context.Context, *agentexecution.RunSession, persistence.ConversationClaim, persistence.ConversationWait) error
	modelEffectClaim(context.Context, enterpriseconversation.ModelEffectScope) (persistence.ConversationClaim, error)
	authorizeConversationModelInput(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) error
}

type conversationCoreRole interface {
	authorize(agentsdk.ConversationAuthority) error
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	Get(context.Context, string, agentsdk.ConversationAuthority) (agentsdk.Conversation, error)
	Run(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Cancel(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Resume(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Memories(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error)
	conversationExecutionAgentID(agentsdk.Conversation) string
	authorizeConversationExecution(context.Context, string, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
	resolveConversationClaimAuthorization(context.Context, persistence.ConversationClaim, string) (agentsdk.ConversationExecutionAuthorization, error)
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	authorizeStoredToolResult(context.Context, agentsdk.ConversationToolRequest, agentsdk.ConversationToolResult) error
	conversationModelPolicyVersion(enterpriseconversation.ModelControlDescriptor) string
	signal()
}

func (service *ConversationService) bindConversationUseCases() *ConversationService {
	if service == nil {
		return nil
	}
	if service.conversationUseCaseState == nil {
		service.conversationUseCaseState = &conversationUseCaseState{}
	}
	if service.toolProtocols == nil {
		service.toolProtocols = standardConversationToolProtocolRegistry()
	}
	if service.conversationAgentUseCases == nil {
		state := service.conversationUseCaseState
		agents := &conversationAgentUseCases{conversationUseCaseState: state}
		artifacts := &conversationArtifactUseCases{conversationUseCaseState: state}
		collaboration := &conversationCollaborationUseCases{conversationUseCaseState: state}
		content := &conversationContentUseCases{conversationUseCaseState: state}
		contexts := &conversationContextUseCases{conversationUseCaseState: state}
		execution := &conversationExecutionUseCases{conversationUseCaseState: state}
		models := &conversationModelUseCases{conversationUseCaseState: state}
		tasks := &conversationTaskUseCases{conversationUseCaseState: state}
		preflight := conversationModelEffectPreflight{
			modelInput: func(ctx context.Context, claim persistence.ConversationClaim, input agentsdk.ConversationModelRequest) error {
				return validateConversationModelInput(contexts, ctx, claim, input)
			},
			executionInput: func(ctx context.Context, claim persistence.ConversationClaim, step persistence.ConversationExecutionStep) error {
				return validateConversationExecutionInputs(execution, ctx, claim, step)
			},
		}
		tools := &conversationToolUseCases{conversationUseCaseState: state, modelEffectPreflight: preflight}
		graph := &conversationUseCaseGraph{
			conversationUseCaseState: state, conversationCoreRole: service,
			conversationAgentUseCases: agents, conversationArtifactUseCases: artifacts,
			conversationCollaborationUseCases: collaboration, conversationContentUseCases: content,
			conversationContextUseCases: contexts, conversationExecutionUseCases: execution,
			conversationModelUseCases: models, conversationTaskUseCases: tasks, conversationToolUseCases: tools,
		}
		agents.conversationAgentUseCasesDependencies = graph
		artifacts.conversationArtifactUseCasesDependencies = graph
		collaboration.conversationCollaborationUseCasesDependencies = graph
		content.conversationContentUseCasesDependencies = graph
		contexts.conversationContextUseCasesDependencies = graph
		execution.conversationExecutionUseCasesDependencies = graph
		models.conversationModelUseCasesDependencies = graph
		tasks.conversationTaskUseCasesDependencies = graph
		tools.conversationToolUseCasesDependencies = graph
		service.conversationAgentUseCases, service.conversationArtifactUseCases = agents, artifacts
		service.conversationCollaborationUseCases, service.conversationContentUseCases = collaboration, content
		service.conversationContextUseCases, service.conversationExecutionUseCases = contexts, execution
		service.conversationModelUseCases, service.conversationTaskUseCases, service.conversationToolUseCases = models, tasks, tools
	}
	return service
}
