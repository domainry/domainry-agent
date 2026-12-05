package conversation

import agentsdk "github.com/domainry/domainry-agent-sdk"

const (
	RunLifecycleProjectionHandlerKey = "enterprise.conversation.run-lifecycle"
	RunCancelProjectionContract      = "enterprise.conversation.run-cancel-projection"
)

// RunCancelProjection keeps the Enterprise Run projection in the same commit
// as the Kernel Cancel decision. Cancellation is a Run lifecycle transition,
// not an Interaction-only operation; queued, running and waiting Runs all use
// this one projection contract.
type RunCancelProjection struct {
	Authority      agentsdk.ConversationAuthority `json:"authority"`
	ConversationID string                         `json:"conversation_id"`
	RunID          string                         `json:"run_id"`
	Actor          agentsdk.ConversationAuthority `json:"actor"`
}

func (projection RunCancelProjection) Valid() bool {
	return projection.Authority.Known && projection.Actor.Known &&
		projection.Actor.RuntimeID == projection.Authority.RuntimeID &&
		stableEnterpriseText(projection.Authority.RuntimeID, 255) &&
		stableEnterpriseText(projection.Authority.TenantID, 255) &&
		stableEnterpriseText(projection.Authority.UserID, 255) &&
		stableEnterpriseText(projection.Actor.TenantID, 255) &&
		stableEnterpriseText(projection.Actor.UserID, 255) &&
		stableEnterpriseText(projection.ConversationID, 96) &&
		stableEnterpriseText(projection.RunID, 96)
}
