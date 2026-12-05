package application

import (
	"context"
	"encoding/json"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

type conversationPeerInboxContextItem struct {
	SenderClass string                            `json:"sender_class"`
	Message     agentsdk.ConversationAgentMessage `json:"message"`
}

func conversationPeerInboxSenderClass(message agentsdk.ConversationAgentMessage, executionUserID string) string {
	class := "peer_agent"
	if message.FromUserID != "" {
		class = "delegation_user"
	}
	if message.ParticipantUserID != "" || message.SenderUserID != "" && message.SenderUserID != executionUserID && message.FromUserID != "" {
		class = "delegation_participant"
	}
	if message.Change != nil {
		class = "requirement_change"
	}
	return class
}

func conversationPeerInboxContextMessage(claim persistence.ConversationClaim, items []conversationPeerInboxContextItem) (agentsdk.ConversationStepMessage, error) {
	content, err := conversationContextObjectContent(conversationContextObjectSpec{
		Authority: claim.Authority, ConversationID: claim.Run.ConversationID,
		IDPrefix: "peer-inbox", Kind: agentharness.ContextKindData, Trust: agentharness.ContextTrustUntrustedData,
		OriginClass: agentharness.ContextOriginPeerOutput,
		Locator:     "peer-inbox:" + claim.Run.ConversationID + ":" + claim.Run.ID,
		Revision:    claim.Run.ID,
		Payload:     map[string]any{"context_type": "peer_inbox", "messages": items},
	})
	if err != nil {
		return agentsdk.ConversationStepMessage{}, err
	}
	return agentsdk.ConversationStepMessage{Role: agentharness.ContextDataRole, Content: content}, nil
}

func (s *conversationCollaborationUseCases) appendConversationPeerInbox(ctx context.Context, claim persistence.ConversationClaim, input agentsdk.ConversationStepRequest) (agentsdk.ConversationStepRequest, error) {
	repo := s.repositoryCapabilities().collaboration.collaboration
	if repo == nil || claim.Run.BackgroundTask != nil && claim.Run.BackgroundTask.DelegationID == "" {
		return input, nil
	}
	items, err := repo.ConversationPeerInbox(ctx, claim.Run.ConversationID, claim.Authority)
	if err != nil {
		return input, err
	}
	limit := min(16384, s.options.ContextBytes/4)
	used := 1024 // Reserve the bounded ContextObjectEnvelope manifest.
	accepted := make([]conversationPeerInboxContextItem, 0, len(items))
	acceptedIDs := make([]string, 0, len(items))
	audit := s.sourceAudit(claim.Authority, claim.Run.ConversationID)
	for _, message := range items {
		if err := s.authorizePendingParticipantMessage(ctx, message, claim.Authority); err != nil {
			if !collaborationDenied(err) {
				return input, err
			}
			participants := s.repositoryCapabilities().collaboration.delegationParticipants
			if participants == nil {
				return input, err
			}
			if err := participants.SupersedeConversationParticipantMessage(ctx, message.ID, claim.Authority); err != nil {
				return input, err
			}
			continue
		}
		if message.Source != nil {
			messageCtx, err := s.messageSourceContext(ctx, message, claim.Authority)
			if err != nil {
				return input, err
			}
			if _, err := s.sourceAudit(claim.Authority, claim.Run.ConversationID).run(messageCtx, *message.Source); err != nil {
				return input, err
			}
		}
		if err := audit.peerMessage(ctx, message); err != nil {
			return input, err
		}
		if len(message.Documents) > 0 {
			return input, conversationFailure("conflict", "agent_message_documents_unsupported")
		}
		item := conversationPeerInboxContextItem{SenderClass: conversationPeerInboxSenderClass(message, claim.Authority.UserID), Message: message}
		raw, err := json.Marshal(item)
		if err != nil {
			return input, fmt.Errorf("encode peer inbox item %q: %w", message.ID, err)
		}
		if used+len(raw)+1 > limit {
			if len(accepted) == 0 {
				return input, conversationFailure("bad_request", "agent_message_context_exceeded")
			}
			break
		}
		used += len(raw) + 1
		accepted = append(accepted, item)
		acceptedIDs = append(acceptedIDs, message.ID)
	}
	if len(accepted) == 0 {
		return input, nil
	}
	message, err := conversationPeerInboxContextMessage(claim, accepted)
	if err != nil {
		return input, err
	}
	for len(message.Content) > limit && len(accepted) > 1 {
		accepted = accepted[:len(accepted)-1]
		acceptedIDs = acceptedIDs[:len(acceptedIDs)-1]
		message, err = conversationPeerInboxContextMessage(claim, accepted)
		if err != nil {
			return input, err
		}
	}
	if len(message.Content) > limit {
		return input, conversationFailure("bad_request", "agent_message_context_exceeded")
	}
	input.Messages = append(input.Messages, message)
	input.InboxMessageIDs = append(input.InboxMessageIDs, acceptedIDs...)
	return input, nil
}
