package application

import (
	"context"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// conversationPlanInputBatch validates every Evidence and Artifact reference
// before a Plan is persisted. Immutable records are loaded through collection
// ports; per-record work is limited to current authorization and in-memory
// identity checks.
type conversationPlanInputBatch struct {
	service        *conversationUseCaseRoles
	authority      agentsdk.ConversationAuthority
	conversationID string
	runID          string
	step           int
}

func newConversationPlanInputBatch(service *conversationUseCaseRoles, authority agentsdk.ConversationAuthority, conversationID, runID string, step int) *conversationPlanInputBatch {
	return &conversationPlanInputBatch{service: service, authority: authority, conversationID: conversationID, runID: runID, step: step}
}

func (batch *conversationPlanInputBatch) Validate(ctx context.Context, plan agentsdk.ConversationPlan, current map[string]conversationCompiledTool) error {
	if batch == nil || batch.service == nil {
		return conversationFailure("unavailable", "source_read_unavailable")
	}
	evidence, artifacts := planSourceReferences(plan)
	for _, reference := range evidence {
		if reference.ConversationID == batch.conversationID && reference.RunID == batch.runID && reference.Step >= batch.step {
			return conversationFailure("bad_request", "plan_evidence_invalid")
		}
	}
	audit := batch.service.sourceAudit(batch.authority, batch.conversationID)
	results := newConversationAuthorizedResultSetWithAudit(batch.service, batch.authority, batch.conversationID, current, audit)
	if err := results.Load(ctx, evidence); err != nil {
		return err
	}
	return newConversationPlanArtifactBatch(batch.service, audit, batch.authority).Authorize(ctx, artifacts)
}
