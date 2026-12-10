package application

import (
	"context"
	"encoding/json"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

type conversationCodingAuthorizer struct {
	s conversationCodingAuthorizationDependencies
}

type conversationCodingEffectAuthorizer struct {
	service conversationToolEffectClaimBinder
	base    conversationCodingAuthorizer
}

type conversationToolEffectClaimBinder interface {
	bindConversationToolEffectClaim(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolRequest, error)
}

type conversationCodingAuthorizationDependencies interface {
	conversationOptions() ConversationOptions
	conversationRepository() persistence.ConversationRepository
	repositoryCapabilities() *conversationRepositoryPorts
}

func (authorizer conversationCodingEffectAuthorizer) AuthorizeConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	if authorizer.service == nil {
		return agentsdk.ConversationToolAuthorization{}, conversationFailure("unavailable", "coding_runtime_unavailable")
	}
	bound, err := authorizer.service.bindConversationToolEffectClaim(ctx, in)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, err
	}
	return authorizer.base.AuthorizeConversationTool(ctx, bound)
}

func (authorizer conversationCodingAuthorizer) AuthorizeConversationTool(ctx context.Context, in agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	if authorizer.s == nil || authorizer.s.conversationOptions().PersonalAuthorizer == nil || !agentsdk.IsConversationCodingTool(in.Definition.Key) {
		return agentsdk.ConversationToolAuthorization{}, nil
	}
	actualDigest, err := enterpriseconversation.ToolDefinitionDigest(in.Definition)
	if err != nil {
		return agentsdk.ConversationToolAuthorization{}, fmt.Errorf("compile Coding Tool authorization identity: %w", err)
	}
	known := false
	for _, definition := range agentsdk.ConversationCodingTools() {
		expectedDigest, digestErr := enterpriseconversation.ToolDefinitionDigest(definition)
		if digestErr != nil {
			return agentsdk.ConversationToolAuthorization{}, fmt.Errorf("compile registered Coding Tool identity %q: %w", definition.Key, digestErr)
		}
		if expectedDigest == actualDigest {
			known = true
			break
		}
	}
	if !known || !in.Authority.Known {
		return agentsdk.ConversationToolAuthorization{}, nil
	}
	auth, err := authorizer.s.conversationOptions().PersonalAuthorizer.AuthorizeConversationTool(ctx, in)
	if err != nil || !auth.Granted || in.Definition.Effect != "write" || auth.ConfirmationRequired {
		return auth, err
	}
	auth.ConfirmationRequired = true
	if in.RunID == "" || in.ConversationID == "" {
		return auth, nil
	}
	run, err := authorizer.s.conversationRepository().Run(ctx, in.ConversationID, in.RunID, in.Authority)
	if err != nil {
		return auth, err
	}
	if run.WriteScope.Allows(in.Definition.Key) {
		auth.ConfirmationRequired = false
		return auth, nil
	}
	if in.Confirmation == nil {
		return auth, nil
	}
	claim := personalToolClaim(in)
	record, found, err := authorizer.s.repositoryCapabilities().execution.interactions.ExecutionInteraction(ctx, claim, in.Step, in.Call.ID, "confirmation")
	if err != nil {
		return auth, err
	}
	receipt := confirmationReceipt(record.Interaction, in.Authority)
	argumentsHash, hashErr := conversationJSONStringDigest(in.Call.Arguments)
	if hashErr != nil {
		return auth, fmt.Errorf("hash Coding Tool confirmation arguments: %w", hashErr)
	}
	if found && receipt != nil && mustConversationDigest(receipt) == mustConversationDigest(in.Confirmation) && receipt.ID == in.ConfirmationID && record.Interaction.DefinitionHash == conversationToolDefinitionDigest(in.Definition) && record.Interaction.ArgumentsHash == argumentsHash {
		auth.ConfirmationRequired = false
	}
	return auth, nil
}

func conversationCodingScope(a agentsdk.ConversationAuthority, conversationID, runID string) agentsdk.ConversationCodingScope {
	return agentsdk.ConversationCodingScope{RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: a.UserID, ConversationID: conversationID, RunID: runID}
}

func (s *conversationToolUseCases) executeConversationCoding(ctx context.Context, request agentsdk.ConversationToolRequest, reconcile bool) (agentsdk.ConversationToolResult, error) {
	if s.options.CodingRuntime == nil || !agentsdk.IsConversationCodingTool(request.Call.Name) {
		return personalToolFailure("coding_runtime_unavailable"), nil
	}
	return s.options.CodingRuntime.ExecuteConversationCoding(ctx, agentsdk.ConversationCodingRequest{
		Scope: conversationCodingScope(request.Authority, request.ConversationID, request.RunID), Tool: request.Call.Name,
		Arguments: json.RawMessage(request.Call.Arguments), IdempotencyKey: request.IdempotencyKey, Reconcile: reconcile,
	})
}

func (s *conversationToolUseCases) closeConversationCodingScope(ctx context.Context, a agentsdk.ConversationAuthority, conversationID, runID string) error {
	if s.options.CodingRuntime == nil {
		return nil
	}
	if err := s.options.CodingRuntime.CloseConversationCodingScope(ctx, conversationCodingScope(a, conversationID, runID)); err != nil {
		return fmt.Errorf("close Conversation Coding scope: %w", err)
	}
	return nil
}
