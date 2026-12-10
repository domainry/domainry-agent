package application

import (
	"context"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	agentexecution "github.com/domainry/domainry-agent/internal/execution"
)

// These five ports are deliberately disjoint. Execution owns their
// orchestration, while composition may supply and test each capability family
// independently without handing the workflow one aggregate graph interface.
type conversationExecutionStateDependencies interface {
	admitConversationInput(context.Context, persistence.ConversationClaim, int, string) error
	admitConversationStepContext(agentsdk.ConversationStepRequest, string, int64) error
	appendConversationDisagreements(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error)
	appendConversationPeerInbox(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error)
	conversationContextLimit(context.Context) int
	conversationContextSourceRequest(context.Context, persistence.ConversationClaim, string, int) (agentsdk.ConversationContextSourceRequest, error)
	conversationInputAuthorizationEpoch(context.Context, persistence.ConversationClaim, int) (string, error)
	conversationRunLimits(persistence.ConversationClaim) (int, int, int, time.Duration)
	conversationStepBudgetPolicy(string) (conversationStepBudgetPolicy, error)
	hydrateConversationStepRequest(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error)
	invalidateConversationInputAfterRevocation(context.Context, persistence.ConversationClaim, int, error) error
	refreshConversationContextSources(context.Context, persistence.ConversationClaim, agentsdk.ConversationStepRequest, int) (agentsdk.ConversationStepRequest, error)
}

type conversationExecutionModelDependencies interface {
	beginConversationModelAttempt(context.Context, persistence.ConversationClaim, int) (agentsdk.ConversationModelAttempt, error)
	completeConversationModelAttempt(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelAttempt, map[string]any) error
	conversationModel(context.Context) agentsdk.ConversationModel
	conversationModelByKey(string) agentsdk.ConversationModel
	conversationModelDescriptor(string) (agentsdk.ConversationModelDescriptor, error)
	conversationModelPolicyVersion(enterpriseconversation.ModelControlDescriptor) string
	conversationModelPrice(string) (agentsdk.ConversationModelPrice, bool)
	currentConversationModelDescriptor(context.Context) (agentsdk.ConversationModelDescriptor, error)
	failConversationModelAttempt(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelAttempt, error) error
	generateConversationSummary(context.Context, persistence.ConversationClaim, int, agentsdk.ConversationModelRequest, enterpriseconversation.ModelInvocationBoundary) (agentsdk.ConversationModelResult, error)
	modelControlForDescriptor(agentsdk.ConversationModelDescriptor) (enterpriseconversation.ModelControlDescriptor, error)
	runConversationModelEffect(context.Context, conversationModelEffectCommand) (enterpriseconversation.ModelEffectResult, error)
}

type conversationExecutionToolDependencies interface {
	beginCatalogEvaluation(context.Context) (context.Context, func())
	catalogEvaluationCache(context.Context, agentsdk.ConversationAuthority) (*conversationCatalogEvaluation, string)
	compileCatalogSnapshot([]byte) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	compiledConversationTools([]agentsdk.ConversationToolDefinition) (map[string]conversationCompiledTool, error)
	executeConversationToolEffectBatch(context.Context, *agentexecution.RunSession, persistence.ConversationClaim, persistence.ConversationExecutionStep, []agentsdk.ConversationToolCall) ([]agentsdk.ConversationToolResult, bool, error)
	executionCatalogForRun(context.Context, persistence.ConversationClaim) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	plannedToolEffectProgressEligible(persistence.ConversationExecutionStep, []agentsdk.ConversationToolCall) bool
}

type conversationExecutionSourceAuthorizationDependencies interface {
	Attachment(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationAttachment, error)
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
	beginSourceAuthorizationEvaluation(context.Context) (context.Context, func() error)
	checkRunSources(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) error
	collaborationRepository() (persistence.ConversationCollaborationRepository, error)
	conversationResultSlice(agentsdk.ConversationResultRead, agentsdk.ConversationToolResult) (agentsdk.ConversationResultSlice, error)
	reauthorizeConversationContextSources(context.Context, persistence.ConversationClaim, *agentsdk.ConversationContextManifest, []agentsdk.ConversationStepMessage, string, int) error
	sourceAccessContext(context.Context) (context.Context, context.CancelFunc)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
	sourceReleaseContext(context.Context, string, string, agentsdk.ConversationAuthority, agentsdk.ConversationAuthority, []agentsdk.ConversationRunReference) (context.Context, error)
}

type conversationExecutionLifecycleDependencies interface {
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	resumePendingConversationModelRetry(context.Context) error
	signal()
	signalConversationFollowUps()
}
