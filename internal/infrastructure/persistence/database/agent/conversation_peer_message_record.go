package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const (
	conversationPeerMessagePayloadVersion = int64(1)
	peerMessageDeliveryPending            = "pending"
	peerMessageDeliveryConsumed           = "consumed"
	peerMessageDeliverySuperseded         = "superseded"
)

// conversationPeerMessageColumns contains the complete typed projection. Hot
// identity, routing, lifecycle and recovery fields are physical columns. The
// JSON value contains only content that is read as one immutable value.
var conversationPeerMessageColumns = []string{
	"message_id", "delegation_id", "conversation_id",
	"sender_user_id", "sender_role_key", "participant_user_id", "participant_role_key", "participant_revision",
	"disagreement_id", "disagreement_revision", "agreement_revision", "delivery_mode", "after_run_id", "reply_to_id", "answered_by_id", "superseded",
	"from_agent_id", "from_user_id", "to_agent_id", "kind", "brief_version", "question_match_key",
	"delivery_status", "terminal_code", "consumed_run_id", "consumed_at_step", "consumed_at",
	"payload_version", "payload_json", "created_at",
}

var conversationPeerMessageAuthorityColumns = []string{"owner_key", "runtime_id", "authority_tenant_id", "user_id", "role_key"}

var conversationPeerMessageInsertColumns = append(
	append([]string{}, conversationPeerMessageAuthorityColumns...),
	append([]string{"agent_json"}, conversationPeerMessageColumns...)...,
)

type conversationPeerMessageAuthorityProjection struct {
	ownerKey, runtimeID, tenantID, userID, roleKey string
}

func (projection *conversationPeerMessageAuthorityProjection) destinations() []any {
	return []any{&projection.ownerKey, &projection.runtimeID, &projection.tenantID, &projection.userID, &projection.roleKey}
}

func (projection conversationPeerMessageAuthorityProjection) authority() (agentsdk.ConversationAuthority, error) {
	authority := agentsdk.ConversationAuthority{
		Known: true, RuntimeID: projection.runtimeID, TenantID: projection.tenantID,
		UserID: projection.userID, RoleKey: projection.roleKey,
	}
	if conversationAuthority(authority) != nil || conversationOwner(authority) != projection.ownerKey {
		return agentsdk.ConversationAuthority{}, conversationError("conflict", "peer_candidate_identity_invalid")
	}
	return authority, nil
}

func conversationPeerMessageHeaderValues(authority agentsdk.ConversationAuthority, agent any) []any {
	return []any{
		conversationOwner(authority), authority.RuntimeID, authority.TenantID, authority.UserID, authority.RoleKey,
		conversationJSONParam(agent),
	}
}

type conversationPeerMessageValue struct {
	Version             int64                                    `json:"version"`
	Documents           []agentsdk.ConversationDocumentReference `json:"documents,omitempty"`
	DocumentsOmitted    bool                                     `json:"documents_omitted,omitempty"`
	AnsweredQuestionIDs []string                                 `json:"answered_question_ids,omitempty"`
	Change              *agentsdk.ConversationRequirementChange  `json:"change,omitempty"`
	Source              *agentsdk.ConversationRunReference       `json:"source,omitempty"`
	Content             string                                   `json:"content"`
}

type conversationPeerQuestionMatch struct {
	SenderUserID        string                                   `json:"sender_user_id,omitempty"`
	SenderRoleKey       string                                   `json:"sender_role_key,omitempty"`
	ParticipantUserID   string                                   `json:"participant_user_id,omitempty"`
	ParticipantRevision int64                                    `json:"participant_revision,omitempty"`
	FromAgentID         string                                   `json:"from_agent_id,omitempty"`
	ToAgentID           string                                   `json:"to_agent_id"`
	ConversationID      string                                   `json:"conversation_id"`
	Content             string                                   `json:"content"`
	Documents           []agentsdk.ConversationDocumentReference `json:"documents,omitempty"`
	Source              *agentsdk.ConversationRunReference       `json:"source,omitempty"`
}

func conversationPeerQuestionMatchKey(message agentsdk.ConversationAgentMessage) (string, error) {
	if message.Kind != "question" {
		return "", nil
	}
	match := conversationPeerQuestionMatch{
		SenderUserID: message.SenderUserID, SenderRoleKey: message.SenderRoleKey,
		ParticipantUserID: message.ParticipantUserID, ParticipantRevision: message.ParticipantRevision,
		FromAgentID: message.FromAgentID, ToAgentID: message.ToAgentID, ConversationID: message.ConversationID,
		Content:   strings.ToLower(strings.Join(strings.Fields(message.Content), " ")),
		Documents: message.Documents, Source: message.Source,
	}
	payload, err := marshalDurableJSON(match)
	if err != nil {
		return "", fmt.Errorf("encode peer question match key for %s: %w", message.ID, err)
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}

func conversationPeerMessagePayload(message agentsdk.ConversationAgentMessage) ([]byte, error) {
	payload, err := marshalDurableJSON(conversationPeerMessageValue{
		Version:   conversationPeerMessagePayloadVersion,
		Documents: message.Documents, DocumentsOmitted: message.DocumentsOmitted,
		AnsweredQuestionIDs: message.AnsweredQuestionIDs, Change: message.Change, Source: message.Source,
		Content: message.Content,
	})
	if err != nil {
		return nil, fmt.Errorf("encode peer message value %s: %w", message.ID, err)
	}
	return payload, nil
}

func conversationPeerMessageDelivery(message agentsdk.ConversationAgentMessage, terminalCode string) (string, error) {
	if message.Superseded {
		if message.ConsumedByRunID != "" || message.ConsumedAt != nil || message.ConsumedAtStep != 0 || terminalCode == "" {
			return "", conversationError("conflict", "peer_message_delivery_invalid")
		}
		return peerMessageDeliverySuperseded, nil
	}
	if terminalCode != "" {
		return "", conversationError("conflict", "peer_message_delivery_invalid")
	}
	if message.ConsumedByRunID == "" {
		if message.ConsumedAt != nil || message.ConsumedAtStep != 0 {
			return "", conversationError("conflict", "peer_message_delivery_invalid")
		}
		return peerMessageDeliveryPending, nil
	}
	if message.ConsumedAt == nil {
		return "", conversationError("conflict", "peer_message_delivery_invalid")
	}
	return peerMessageDeliveryConsumed, nil
}

func conversationPeerMessageValues(message agentsdk.ConversationAgentMessage, terminalCode string) ([]any, error) {
	payload, err := conversationPeerMessagePayload(message)
	if err != nil {
		return nil, err
	}
	questionMatchKey, err := conversationPeerQuestionMatchKey(message)
	if err != nil {
		return nil, err
	}
	deliveryStatus, err := conversationPeerMessageDelivery(message, terminalCode)
	if err != nil {
		return nil, err
	}
	consumedAt := int64(0)
	if message.ConsumedAt != nil {
		consumedAt = message.ConsumedAt.UTC().UnixMilli()
	}
	return []any{
		message.ID, message.DelegationID, message.ConversationID,
		message.SenderUserID, message.SenderRoleKey, message.ParticipantUserID, message.ParticipantRoleKey, message.ParticipantRevision,
		message.DisagreementID, message.DisagreementRevision, message.AgreementRevision, message.DeliveryMode, message.AfterRunID, message.ReplyToID, message.AnsweredByID, message.Superseded,
		message.FromAgentID, message.FromUserID, message.ToAgentID, message.Kind, message.BriefVersion, questionMatchKey,
		deliveryStatus, terminalCode, message.ConsumedByRunID, message.ConsumedAtStep, consumedAt,
		conversationPeerMessagePayloadVersion, payload, message.CreatedAt.UTC().UnixMilli(),
	}, nil
}

func scanConversationPeerMessage(scanner conversationRowScanner, leading ...any) (agentsdk.ConversationAgentMessage, error) {
	var message agentsdk.ConversationAgentMessage
	var payload conversationPeerMessageValue
	var raw []byte
	var questionMatchKey, deliveryStatus, terminalCode string
	var consumedAt, createdAt, payloadVersion int64
	destinations := append(append([]any(nil), leading...),
		&message.ID, &message.DelegationID, &message.ConversationID,
		&message.SenderUserID, &message.SenderRoleKey, &message.ParticipantUserID, &message.ParticipantRoleKey, &message.ParticipantRevision,
		&message.DisagreementID, &message.DisagreementRevision, &message.AgreementRevision, &message.DeliveryMode, &message.AfterRunID, &message.ReplyToID, &message.AnsweredByID, &message.Superseded,
		&message.FromAgentID, &message.FromUserID, &message.ToAgentID, &message.Kind, &message.BriefVersion, &questionMatchKey,
		&deliveryStatus, &terminalCode, &message.ConsumedByRunID, &message.ConsumedAtStep, &consumedAt,
		&payloadVersion, &raw, &createdAt,
	)
	if err := scanner.Scan(destinations...); err != nil {
		return message, err
	}
	if payloadVersion != conversationPeerMessagePayloadVersion {
		return message, conversationError("conflict", "peer_message_payload_version_invalid")
	}
	if err := unmarshalDurableJSON(raw, &payload); err != nil {
		return message, fmt.Errorf("decode peer message value %s: %w", message.ID, err)
	}
	if payload.Version != payloadVersion {
		return message, conversationError("conflict", "peer_message_projection_drift")
	}
	message.Documents, message.DocumentsOmitted = payload.Documents, payload.DocumentsOmitted
	message.AnsweredQuestionIDs, message.Change, message.Source, message.Content = payload.AnsweredQuestionIDs, payload.Change, payload.Source, payload.Content
	message.CreatedAt = time.UnixMilli(createdAt).UTC()
	if consumedAt > 0 {
		consumed := time.UnixMilli(consumedAt).UTC()
		message.ConsumedAt = &consumed
	}
	derivedStatus, err := conversationPeerMessageDelivery(message, terminalCode)
	if err != nil || derivedStatus != deliveryStatus {
		return agentsdk.ConversationAgentMessage{}, conversationError("conflict", "peer_message_projection_drift")
	}
	derivedMatchKey, err := conversationPeerQuestionMatchKey(message)
	if err != nil {
		return agentsdk.ConversationAgentMessage{}, err
	}
	if derivedMatchKey != questionMatchKey {
		return agentsdk.ConversationAgentMessage{}, conversationError("conflict", "peer_message_projection_drift")
	}
	return message, nil
}
