package application

import (
	"context"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

// ConversationService is the public API facade and composition owner. Each
// use-case object retains only the compiled state graph and an explicit role
// registry; none of them can reach facade lifecycle or composition methods.
type conversationAgentUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationArtifactUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationCollaborationUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationContentUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationContextUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationExecutionUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationModelUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationTaskUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}
type conversationToolUseCases struct {
	*conversationUseCaseState
	*conversationUseCaseRoles
}

// conversationUseCaseRoles is the cross-role call graph. It contains behavior
// owners only, not the public facade or its lifecycle/composition surface.
type conversationUseCaseRoles struct {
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
		tools := &conversationToolUseCases{conversationUseCaseState: state}
		roles := &conversationUseCaseRoles{
			conversationUseCaseState: state, conversationCoreRole: service,
			conversationAgentUseCases: agents, conversationArtifactUseCases: artifacts,
			conversationCollaborationUseCases: collaboration, conversationContentUseCases: content,
			conversationContextUseCases: contexts, conversationExecutionUseCases: execution,
			conversationModelUseCases: models, conversationTaskUseCases: tasks, conversationToolUseCases: tools,
		}
		agents.conversationUseCaseRoles, artifacts.conversationUseCaseRoles = roles, roles
		collaboration.conversationUseCaseRoles, content.conversationUseCaseRoles = roles, roles
		contexts.conversationUseCaseRoles, execution.conversationUseCaseRoles = roles, roles
		models.conversationUseCaseRoles, tasks.conversationUseCaseRoles, tools.conversationUseCaseRoles = roles, roles, roles
		service.conversationAgentUseCases, service.conversationArtifactUseCases = agents, artifacts
		service.conversationCollaborationUseCases, service.conversationContentUseCases = collaboration, content
		service.conversationContextUseCases, service.conversationExecutionUseCases = contexts, execution
		service.conversationModelUseCases, service.conversationTaskUseCases, service.conversationToolUseCases = models, tasks, tools
	}
	return service
}
