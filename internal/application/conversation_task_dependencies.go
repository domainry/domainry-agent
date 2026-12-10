package application

import (
	"context"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

type conversationTaskStateDependencies interface {
	Cancel(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Resume(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	Run(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error)
	collaborationRepository() (persistence.ConversationCollaborationRepository, error)
	dependencyStateCollections(context.Context, []agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) ([][]agentsdk.ConversationDependencyState, error)
	dependencyStates(context.Context, agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) ([]agentsdk.ConversationDependencyState, error)
}

type conversationTaskContentDependencies interface {
	Artifact(context.Context, string, int64, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactVersion, error)
	Artifacts(context.Context, agentsdk.ConversationArtifactQuery, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactPage, error)
	inheritedConversationRunImages(context.Context, string, string, int, agentsdk.ConversationAuthority) ([]agentsdk.ConversationContentBlock, error)
}

type conversationTaskExecutionDependencies interface {
	availableExecutionCatalog(context.Context, agentsdk.ConversationAuthority, []agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	conversationExecutionAgentID(agentsdk.Conversation) string
	conversationModelByKey(string) agentsdk.ConversationModel
	conversationToolAvailable(context.Context, agentsdk.ConversationAuthority, string) (bool, error)
	executionCatalog(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	freezeConversationAgent(context.Context, string, agentsdk.ConversationAuthority) (*agentsdk.ConversationAgentSnapshot, error)
	registeredExecutionCatalog(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	requireConversationImageModel(context.Context, []agentsdk.ConversationContentBlock) error
	resolveConversationModelSelectionWithRequirements(*agentsdk.ConversationModelRequestSelection, string, string, conversationModelRoutingRequirements) (*agentsdk.ConversationModelSelection, error)
	selectConversationAgent(context.Context, *agentsdk.ConversationAgentSnapshot, agentsdk.ConversationAuthority) (context.Context, error)
}

type conversationTaskAuthorizationDependencies interface {
	authorize(agentsdk.ConversationAuthority) error
	authorizeCollaborationConversation(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeCollaborationTask(context.Context, agentsdk.ConversationTask, string, agentsdk.ConversationAuthority) error
	authorizeConversationExecution(context.Context, string, string, string, agentsdk.ConversationAuthority) error
	authorizeConversationRecord(context.Context, string, string, persistence.ConversationToolExecution, agentsdk.ConversationAuthority, map[string]conversationCompiledTool, map[string]bool, string) error
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	checkCompletionAssessments(context.Context, agentsdk.ConversationTaskBrief, []agentsdk.ConversationConditionAssessment, agentsdk.ConversationAuthority, string) error
	checkCompletionReceipts(context.Context, []agentsdk.ConversationResultReference, agentsdk.ConversationAuthority, string) error
	checkRunSourcesBatch(context.Context, []agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) error
	collaborationAuthorizationCollection(context.Context, []conversationCollaborationAuthorizationItem, agentsdk.ConversationAuthority) ([]agentsdk.ConversationCollaborationAuthorization, []error, error)
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
}

type conversationTaskLifecycleDependencies interface {
	dispatchConversationQueuedTaskFinishedLifecycle(context.Context, agentsdk.ConversationTask, agentsdk.ConversationAuthority)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
}
