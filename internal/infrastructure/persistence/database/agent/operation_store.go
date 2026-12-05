package agent

import (
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-foundation/entityid"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
)

func agentOperationCommand(kind, action, clientID string, input any, a agentsdk.ConversationAuthority) (sharedoperation.Command, error) {
	key := conversationStringsHash(conversationOwner(a), clientID)
	id, err := entityid.Derive("op", "agent.operation", a.TenantID, kind, key)
	if err != nil {
		return sharedoperation.Command{}, fmt.Errorf("derive Agent operation identity: %w", err)
	}
	requestFingerprint, err := conversationValueHash([]any{action, input})
	if err != nil {
		return sharedoperation.Command{}, fmt.Errorf("hash Agent operation request: %w", err)
	}
	return sharedoperation.Command{
		OperationID: id, Scope: sharedoperation.Scope{TenantID: a.TenantID, ResourceType: "agent_owner", ResourceID: conversationOwner(a)},
		Owner: "agent", Kind: kind, ActionKey: action, IdempotencyKey: key, RequestFingerprint: requestFingerprint,
		RequestedBy: a.UserID, Reason: "Agent mutation", Reference: clientID, StatusURL: "agent://operations/" + id, CreatedAt: time.Now().UTC(),
	}, nil
}

func agentOperationError(err error) error {
	if errors.Is(err, sharedoperation.ErrIdempotencyConflict) {
		return conversationError("conflict", "idempotency_conflict")
	}
	return err
}
