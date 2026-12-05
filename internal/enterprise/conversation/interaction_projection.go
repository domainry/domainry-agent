package conversation

import (
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

const (
	InteractionProjectionHandlerKey      = "enterprise.conversation.interaction-projection"
	InteractionWaitProjectionContract    = "enterprise.conversation.interaction-wait-projection"
	InteractionRespondProjectionContract = "enterprise.conversation.interaction-respond-projection"
	InteractionResumeProjectionContract  = "enterprise.conversation.interaction-resume-projection"
	InteractionCancelProjectionContract  = "enterprise.conversation.interaction-cancel-projection"
	InteractionExpireProjectionContract  = "enterprise.conversation.interaction-expire-projection"
)

// InteractionProjectionScope binds a product interaction mutation to the
// exact claimed Run whose Kernel Decision owns the transaction.
type InteractionProjectionScope struct {
	Authority      agentsdk.ConversationAuthority `json:"authority"`
	ConversationID string                         `json:"conversation_id"`
	RunID          string                         `json:"run_id"`
	LeaseOwner     string                         `json:"lease_owner,omitempty"`
	Fence          int64                          `json:"fence,omitempty"`
}

func (scope InteractionProjectionScope) ValidClaim() bool {
	return scope.validIdentity() && stableEnterpriseText(scope.LeaseOwner, 255) && scope.Fence > 0
}

func (scope InteractionProjectionScope) ValidIdentity() bool { return scope.validIdentity() }

func (scope InteractionProjectionScope) validIdentity() bool {
	return scope.Authority.Known && stableEnterpriseText(scope.Authority.RuntimeID, 255) && stableEnterpriseText(scope.Authority.TenantID, 255) && stableEnterpriseText(scope.Authority.UserID, 255) &&
		stableEnterpriseText(scope.ConversationID, 96) && stableEnterpriseText(scope.RunID, 96)
}

type InteractionWaitProjection struct {
	Scope            InteractionProjectionScope `json:"scope"`
	Step             int                        `json:"step"`
	CallID           string                     `json:"call_id"`
	Kind             string                     `json:"kind"`
	Question         string                     `json:"question"`
	AttentionKey     string                     `json:"attention_key,omitempty"`
	AttentionScope   string                     `json:"attention_scope,omitempty"`
	Choices          []string                   `json:"choices,omitempty"`
	OperationCallIDs []string                   `json:"operation_call_ids,omitempty"`
	TTLMillis        int64                      `json:"ttl_millis,omitempty"`
}

func (projection InteractionWaitProjection) Valid() bool {
	attentionPresent := projection.AttentionKey != "" || projection.AttentionScope != ""
	if !projection.Scope.ValidClaim() || projection.Step < 0 || !stableEnterpriseText(projection.CallID, 255) ||
		!stableEnterpriseText(projection.Question, 4096) || len(projection.Choices) > 8 || len(projection.OperationCallIDs) > 128 ||
		projection.TTLMillis < 0 || projection.TTLMillis > (7*24*time.Hour).Milliseconds() ||
		attentionPresent && (!stableEnterpriseText(projection.AttentionKey, 96) || !stableEnterpriseText(projection.AttentionScope, 96)) {
		return false
	}
	switch projection.Kind {
	case "input", "confirmation", "reconciliation":
	default:
		return false
	}
	for _, choice := range projection.Choices {
		if !stableEnterpriseText(choice, 512) {
			return false
		}
	}
	for _, callID := range projection.OperationCallIDs {
		if !stableEnterpriseText(callID, 255) {
			return false
		}
	}
	return true
}

type InteractionRespondProjection struct {
	Scope    InteractionProjectionScope               `json:"scope"`
	Response agentsdk.ConversationInteractionResponse `json:"response"`
	Actor    agentsdk.ConversationAuthority           `json:"actor"`
}

func (projection InteractionRespondProjection) Valid() bool {
	response := projection.Response
	if !projection.Scope.ValidIdentity() || projection.Actor.RuntimeID != projection.Scope.Authority.RuntimeID ||
		!stableEnterpriseText(projection.Actor.UserID, 255) || !stableEnterpriseText(response.InteractionID, 96) ||
		!stableEnterpriseText(response.ClientID, 96) || response.ExpectedRevision < 1 || len(response.Answer) > 16384 || strings.ContainsRune(response.Answer, 0) {
		return false
	}
	if response.Scope != "" && (response.Scope != "listed_operations" || response.Decision != "approve") {
		return false
	}
	return response.Decision == "answer" || response.Decision == "approve" || response.Decision == "reject"
}

type InteractionExpireProjection struct {
	Scope             InteractionProjectionScope `json:"scope"`
	InteractionID     string                     `json:"interaction_id"`
	ExpectedRevision  int64                      `json:"expected_revision"`
	ExpectedExpiresAt time.Time                  `json:"expected_expires_at"`
}

type InteractionResumeProjection struct {
	Scope InteractionProjectionScope     `json:"scope"`
	Actor agentsdk.ConversationAuthority `json:"actor"`
}

type InteractionCancelProjection struct {
	Scope InteractionProjectionScope     `json:"scope"`
	Actor agentsdk.ConversationAuthority `json:"actor"`
}

func (projection InteractionCancelProjection) Valid() bool {
	return projection.Scope.ValidIdentity() && projection.Actor.Known && projection.Actor.RuntimeID == projection.Scope.Authority.RuntimeID &&
		stableEnterpriseText(projection.Actor.TenantID, 255) && stableEnterpriseText(projection.Actor.UserID, 255)
}

func (projection InteractionResumeProjection) Valid() bool {
	return projection.Scope.ValidIdentity() && projection.Actor.Known && projection.Actor.RuntimeID == projection.Scope.Authority.RuntimeID &&
		stableEnterpriseText(projection.Actor.TenantID, 255) && stableEnterpriseText(projection.Actor.UserID, 255)
}

func (projection InteractionExpireProjection) Valid() bool {
	return projection.Scope.ValidIdentity() && stableEnterpriseText(projection.InteractionID, 96) &&
		projection.ExpectedRevision > 0 && !projection.ExpectedExpiresAt.IsZero()
}
