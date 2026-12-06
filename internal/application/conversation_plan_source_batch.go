package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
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
	records, err := newConversationResultRecordBatch(batch.audit.s.repositoryCapabilities().execution.callBatch, batch.producer).Load(ctx, evidence)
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
	items := make([]agentsdk.ConversationArtifact, len(artifacts))
	for index, reference := range artifacts {
		items[index] = agentsdk.ConversationArtifact{ID: reference.ID, Version: reference.Version}
	}
	artifactRecords := make([]persistence.ConversationArtifactRecord, len(items))
	for start := 0; start < len(items); start += conversationTaskArtifactRecordChunk {
		end := min(start+conversationTaskArtifactRecordChunk, len(items))
		loaded, loadErr := newConversationTaskArtifactBatch(batch.audit.s, batch.audit.a).Load(ctx, items[start:end])
		if loadErr != nil {
			return nil, fmt.Errorf("read Plan Artifact batch starting at index %d: %w", start, loadErr)
		}
		copy(artifactRecords[start:end], loaded)
	}
	artifactRoots := make([]agentsdk.ConversationRunReference, 0, 256)
	seenArtifactRoots := make(map[agentsdk.ConversationRunReference]bool, 256)
	for index, record := range artifactRecords {
		reference := artifacts[index]
		if record.Artifact.Version != reference.Version || record.Artifact.SHA256 != reference.SHA256 {
			return nil, fmt.Errorf("validate Plan Artifact at index %d: %w", index, conversationFailure("conflict", "plan_artifact_changed"))
		}
		if record.Sources == nil || record.Sources.Version != 1 || len(record.Sources.Omitted) != 0 {
			return nil, fmt.Errorf("validate Plan Artifact sources at index %d: %w", index, conversationFailure("unavailable", "artifact_sources_invalid"))
		}
		for _, root := range record.Sources.Runs {
			if seenArtifactRoots[root] {
				continue
			}
			if len(artifactRoots) == 256 {
				return nil, conversationFailure("unavailable", "source_limit_exceeded")
			}
			seenArtifactRoots[root] = true
			artifactRoots = append(artifactRoots, root)
		}
	}
	if len(artifactRecords) > 0 {
		if _, err = batch.audit.sources(ctx, &agentsdk.ConversationSources{Version: 1, Runs: mergeConversationSources(artifactRoots)}); err != nil {
			return nil, err
		}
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
