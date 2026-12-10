package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// conversationPlanArtifactBatch owns current read authorization, immutable
// revision loading and source-graph validation for all Artifacts in one Plan.
// Plan validation needs metadata and provenance, not Artifact body bytes.
type conversationPlanArtifactBatch struct {
	service   conversationTaskArtifactDependencies
	content   conversationContentRepositoryPorts
	options   ConversationOptions
	audit     *conversationSourceAudit
	authority agentsdk.ConversationAuthority
}

func newConversationPlanArtifactBatch(service conversationTaskArtifactDependencies, content conversationContentRepositoryPorts, options ConversationOptions, audit *conversationSourceAudit, authority agentsdk.ConversationAuthority) *conversationPlanArtifactBatch {
	return &conversationPlanArtifactBatch{service: service, content: content, options: options, audit: audit, authority: authority}
}

func (batch *conversationPlanArtifactBatch) Authorize(ctx context.Context, references []agentsdk.ConversationArtifactReference) error {
	if len(references) == 0 {
		return nil
	}
	if batch == nil || batch.service == nil || batch.audit == nil {
		return conversationFailure("unavailable", "artifacts_unavailable")
	}
	items := make([]agentsdk.ConversationArtifact, len(references))
	for index, reference := range references {
		items[index] = agentsdk.ConversationArtifact{ID: reference.ID, Version: reference.Version}
	}
	records := make([]persistence.ConversationArtifactRecord, len(items))
	for start := 0; start < len(items); start += conversationTaskArtifactRecordChunk {
		end := min(start+conversationTaskArtifactRecordChunk, len(items))
		loaded, err := newConversationTaskArtifactBatch(batch.service, batch.content, batch.options, batch.authority).Load(ctx, items[start:end])
		if err != nil {
			return fmt.Errorf("read Plan Artifact batch starting at index %d: %w", start, err)
		}
		copy(records[start:end], loaded)
	}
	roots := make([]agentsdk.ConversationRunReference, 0, 256)
	seen := make(map[agentsdk.ConversationRunReference]bool, 256)
	for index, record := range records {
		reference := references[index]
		if record.Artifact.Version != reference.Version || record.Artifact.SHA256 != reference.SHA256 {
			return fmt.Errorf("validate Plan Artifact at index %d: %w", index, conversationFailure("conflict", "plan_artifact_changed"))
		}
		if record.Sources == nil || record.Sources.Version != 1 || len(record.Sources.Omitted) != 0 {
			return fmt.Errorf("validate Plan Artifact sources at index %d: %w", index, conversationFailure("unavailable", "artifact_sources_invalid"))
		}
		for _, root := range record.Sources.Runs {
			if seen[root] {
				continue
			}
			if len(roots) == 256 {
				return conversationFailure("unavailable", "source_limit_exceeded")
			}
			seen[root] = true
			roots = append(roots, root)
		}
	}
	_, err := batch.audit.sources(ctx, &agentsdk.ConversationSources{Version: 1, Runs: roots})
	return err
}
