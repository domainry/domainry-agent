package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// conversationPlanSourceBatch owns the collection boundary for every
// immutable Evidence and Artifact reference embedded in one saved Plan. The
// object batches persistence and current-policy authorization before any
// per-record in-memory source traversal.
type conversationPlanSourceBatch struct {
	audit    *conversationSourceAudit
	producer agentsdk.ConversationAuthority
}

func newConversationPlanSourceBatch(audit *conversationSourceAudit, producer agentsdk.ConversationAuthority) *conversationPlanSourceBatch {
	return &conversationPlanSourceBatch{audit: audit, producer: producer}
}

func (batch *conversationPlanSourceBatch) Authorize(ctx context.Context, plan agentsdk.ConversationPlan) ([]agentsdk.ConversationRunReference, error) {
	if batch == nil || batch.audit == nil || batch.audit.s == nil {
		return nil, conversationFailure("unavailable", "source_read_unavailable")
	}
	evidence, artifacts := planSourceReferences(plan)
	records, err := newConversationResultRecordBatch(batch.audit.state.repositoryCapabilities().execution.callBatch, batch.producer).Load(ctx, evidence)
	if err != nil {
		return nil, err
	}
	candidates := make([]sourceToolRecordCandidate, len(records))
	for index, record := range records {
		candidates[index] = sourceToolRecordCandidate{
			owner:  agentsdk.ConversationRunReference{ConversationID: evidence[index].ConversationID, RunID: evidence[index].RunID},
			record: record,
		}
	}
	for start := 0; start < len(candidates); start += conversationResultRecordBatchChunk {
		end := min(start+conversationResultRecordBatchChunk, len(candidates))
		if err = batch.audit.preauthorizeProductRecordGroups(ctx, candidates[start:end]); err != nil {
			return nil, fmt.Errorf("authorize Plan Evidence batch starting at index %d: %w", start, err)
		}
	}
	if err = newConversationPlanArtifactBatch(batch.audit.s, batch.audit.state.repositoryCapabilities().content, batch.audit.state.options, batch.audit, batch.audit.a).Authorize(ctx, artifacts); err != nil {
		return nil, err
	}
	parts := make([][]agentsdk.ConversationRunReference, 0, len(records))
	for index, record := range records {
		owner := agentsdk.ConversationRunReference{ConversationID: evidence[index].ConversationID, RunID: evidence[index].RunID}
		part, readErr := batch.audit.record(ctx, owner, record)
		if readErr != nil {
			return nil, fmt.Errorf("authorize Plan Evidence at index %d: %w", index, readErr)
		}
		parts = append(parts, part)
	}
	return mergeConversationSources(parts...), ctx.Err()
}

func planSourceReferences(plan agentsdk.ConversationPlan) ([]agentsdk.ConversationResultReference, []agentsdk.ConversationArtifactReference) {
	evidence := make([]agentsdk.ConversationResultReference, 0)
	artifacts := make([]agentsdk.ConversationArtifactReference, 0)
	for _, step := range plan.Steps {
		evidence = append(evidence, step.Evidence...)
		artifacts = append(artifacts, step.Artifacts...)
	}
	return evidence, artifacts
}
