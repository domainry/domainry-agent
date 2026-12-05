package application

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

const builtInConversationAuthorizationRevision = "enterprise.conversation.owner-auth-v1"

func (s *ConversationService) authorizeConversationExecution(ctx context.Context, id, run, stage string, a agentsdk.ConversationAuthority) error {
	_, err := s.resolveConversationExecutionAuthorization(ctx, id, run, stage, a)
	return err
}

func (s *ConversationService) resolveConversationExecutionAuthorization(ctx context.Context, id, run, stage string, a agentsdk.ConversationAuthority) (agentsdk.ConversationExecutionAuthorization, error) {
	if err := s.authorize(a); err != nil {
		return agentsdk.ConversationExecutionAuthorization{}, err
	}
	if err := ctx.Err(); err != nil {
		return agentsdk.ConversationExecutionAuthorization{}, err
	}
	if s.options.ExecutionAuthorizer == nil {
		// A service without an external Identity port still has one explicit,
		// code-owned owner policy. Give that policy a stable revision instead of
		// manufacturing an empty authorization scope.
		return agentsdk.ConversationExecutionAuthorization{Granted: true, Revision: builtInConversationAuthorizationRevision}, nil
	}
	ctx, cancel := s.externalCallContext(ctx, 5*time.Second)
	defer cancel()
	authorization, err := s.options.ExecutionAuthorizer.AuthorizeConversationExecution(ctx, agentsdk.ConversationExecutionAuthorizationRequest{Authority: a, ConversationID: id, RunID: run, Stage: stage})
	if err != nil || ctx.Err() != nil {
		// Host errors can contain credentials or private Identity details.
		return agentsdk.ConversationExecutionAuthorization{}, conversationFailure("unavailable", "execution_authorization_unavailable")
	}
	if !authorization.Granted {
		return agentsdk.ConversationExecutionAuthorization{}, conversationFailure("forbidden", "execution_access_denied")
	}
	authorization.Revision = strings.TrimSpace(authorization.Revision)
	if authorization.Revision == "" || len(authorization.Revision) > 255 {
		return agentsdk.ConversationExecutionAuthorization{}, fmt.Errorf("resolve Conversation execution authorization: %w", conversationFailure("unavailable", "execution_authorization_unavailable"))
	}
	return authorization, nil
}

type conversationResultAuthorizationFailure interface {
	error
	ConversationResultAuthorizationFailed()
}

func resultAuthorizationFailed(err error) bool {
	var failure conversationResultAuthorizationFailure
	return errors.As(err, &failure)
}

func (s *ConversationService) authorizeStoredToolResult(ctx context.Context, in agentsdk.ConversationToolRequest, result agentsdk.ConversationToolResult) error {
	if result.Status != "completed" {
		return nil
	}
	policy, ok := s.options.ToolHost.(agentsdk.ConversationToolResultAuthorizer)
	if !ok {
		return nil
	}
	ctx, cancel := s.externalCallContext(ctx, time.Duration(in.Definition.TimeoutMillis)*time.Millisecond)
	defer cancel()
	return policy.AuthorizeConversationToolResult(ctx, in, result)
}

func (s *ConversationService) authorizeConversationClaim(ctx context.Context, claim persistence.ConversationClaim, stage string) error {
	_, err := s.resolveConversationClaimAuthorization(ctx, claim, stage)
	return err
}

func (s *ConversationService) resolveConversationClaimAuthorization(ctx context.Context, claim persistence.ConversationClaim, stage string) (agentsdk.ConversationExecutionAuthorization, error) {
	authorization, err := s.resolveConversationExecutionAuthorization(ctx, claim.Run.ConversationID, claim.Run.ID, stage, claim.Authority)
	if err != nil {
		return agentsdk.ConversationExecutionAuthorization{}, err
	}
	if _, err := s.selectConversationAgent(ctx, claim.Run.Agent, claim.Authority); err != nil {
		return agentsdk.ConversationExecutionAuthorization{}, err
	}
	if task := claim.Run.BackgroundTask; task != nil && task.DelegationID != "" {
		repo, err := s.collaborationRepository()
		if err != nil {
			return agentsdk.ConversationExecutionAuthorization{}, err
		}
		d, err := repo.ConversationDelegation(ctx, task.DelegationID, claim.Authority)
		if err != nil {
			return agentsdk.ConversationExecutionAuthorization{}, err
		}
		if err := s.authorizeDelegationExecutionBinding(ctx, d, claim.Run.Agent, claim.Authority); err != nil {
			return agentsdk.ConversationExecutionAuthorization{}, err
		}
		if err = s.authorizeCollaboration(ctx, "receive", &d, claim.Authority); err != nil {
			return agentsdk.ConversationExecutionAuthorization{}, err
		}
		if d.TaskID != task.TaskID || d.ConversationID != claim.Run.ConversationID || d.Brief.Version != task.BriefVersion || max(1, task.AgreementRevision) != max(1, d.AgreementRevision) || len(d.PendingChanges) > 0 || d.Status != "running" && d.Status != "delivered" {
			return agentsdk.ConversationExecutionAuthorization{}, conversationFailure("conflict", "delegation_superseded")
		}
	}
	return authorization, nil
}
