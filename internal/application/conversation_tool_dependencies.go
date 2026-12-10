package application

import (
	"context"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/execution"
)

type conversationToolStateDependencies interface {
	appendConversationRunProgress(context.Context, persistence.ConversationClaim, string, string, string, string, string, string) error
	modelEffectClaim(context.Context, enterpriseconversation.ModelEffectScope) (persistence.ConversationClaim, error)
	signalConversationFollowUps()
	waitConversation(context.Context, *execution.RunSession, persistence.ConversationClaim, persistence.ConversationWait) error
}

type conversationToolModelDependencies interface {
	admitConversationModelInvocation(context.Context, persistence.ConversationClaim, enterpriseconversation.ModelEffectRequest) (conversationModelInvocation, error)
	conversationMemoryEffectRequest(context.Context, persistence.ConversationClaim, []agentsdk.AgentMemoryCandidate) (enterpriseconversation.MemoryEffectRequest, string, error)
	conversationMemorySnapshotRequest(context.Context, persistence.ConversationClaim, agentsdk.Conversation) (agentsdk.MemoryContextRequest, error)
	conversationModelPolicyVersion(enterpriseconversation.ModelControlDescriptor) string
	generateConversationReplyAttemptWithModel(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest, agentsdk.ConversationModel) (agentsdk.ConversationModelResult, error)
	invokeAdmittedConversationExecutionStep(context.Context, admittedConversationExecutionStep) (agentsdk.ConversationStepResult, error)
	modelForEffectControl(enterpriseconversation.ModelControlDescriptor) (agentsdk.ConversationModel, error)
	resolveConversationMemorySnapshot(context.Context, agentsdk.MemoryContextRequest, string, time.Time) (agentsdk.MemoryContextSnapshot, error)
	submitConversationMemoryCandidates(context.Context, agentsdk.MemoryContextRequest, []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error)
}

type conversationToolExecutionDependencies interface {
	conversationToolAvailable(context.Context, agentsdk.ConversationAuthority, string) (bool, error)
	conversationToolSourceAttachments(context.Context, persistence.ConversationClaim, []agentsdk.ConversationStepMessage) ([]agentsdk.ConversationSourceAttachment, error)
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	executionCatalogForRun(context.Context, persistence.ConversationClaim) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	readConversationExecution(context.Context, agentsdk.ConversationToolRequest) agentsdk.ConversationToolResult
	readConversationToolResult(context.Context, agentsdk.ConversationToolRequest) agentsdk.ConversationToolResult
	reauthorizeExecutionInputs(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep) error
	rejectConversationToolArguments(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition, error) (agentsdk.ConversationToolResult, error)
	rejectConversationToolArgumentsBatch(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, []agentsdk.ConversationToolCall, []agentsdk.ConversationToolDefinition, []error) ([]agentsdk.ConversationToolResult, error)
	toolInteraction(context.Context, persistence.ConversationClaim, int, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition, string) (persistence.ConversationInteractionRecord, bool, error)
}

type conversationToolAuthorizationDependencies interface {
	authorizeConversationClaim(context.Context, persistence.ConversationClaim, string) error
	authorizeConversationModelInput(context.Context, persistence.ConversationClaim, agentsdk.ConversationModelRequest) error
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	resolveConversationClaimAuthorization(context.Context, persistence.ConversationClaim, string) (agentsdk.ConversationExecutionAuthorization, error)
}

type conversationToolLifecycleDependencies interface {
	dispatchConversationToolBeforeLifecycle(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition) error
	dispatchConversationToolResultLifecycle(context.Context, persistence.ConversationClaim, persistence.ConversationExecutionStep, agentsdk.ConversationToolCall, agentsdk.ConversationToolDefinition, agentsdk.ConversationToolResult)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
}
