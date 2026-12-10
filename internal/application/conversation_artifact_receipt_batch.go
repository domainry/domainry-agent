package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// conversationArtifactReceiptBatch verifies an immutable Artifact list or
// version-page receipt through one authorization batch, one revision batch and
// one merged source-graph traversal. It is deliberately separate from the
// single-resource body validation used by artifact_read.
type conversationArtifactReceiptBatch struct {
	service   conversationTaskArtifactDependencies
	content   conversationContentRepositoryPorts
	options   ConversationOptions
	audit     *conversationSourceAudit
	authority agentsdk.ConversationAuthority
}

func newConversationArtifactReceiptBatch(service conversationTaskArtifactDependencies, content conversationContentRepositoryPorts, options ConversationOptions, audit *conversationSourceAudit, authority agentsdk.ConversationAuthority) *conversationArtifactReceiptBatch {
	return &conversationArtifactReceiptBatch{service: service, content: content, options: options, audit: audit, authority: authority}
}

func (batch *conversationArtifactReceiptBatch) Authorize(ctx context.Context, items []agentsdk.ConversationArtifact) ([]agentsdk.ConversationRunReference, error) {
	if len(items) == 0 {
		return nil, nil
	}
	if batch == nil || batch.service == nil || batch.audit == nil {
		return nil, conversationFailure("unavailable", "artifacts_unavailable")
	}
	records, err := newConversationTaskArtifactBatch(batch.service, batch.content, batch.options, batch.authority).Load(ctx, items)
	if err != nil {
		return nil, fmt.Errorf("read Artifact receipt batch: %w", err)
	}
	rootSet := make(map[agentsdk.ConversationRunReference]bool, 256)
	roots := make([]agentsdk.ConversationRunReference, 0, 256)
	for index, record := range records {
		if items[index].Version < 1 || mustConversationDigest(record.Artifact) != mustConversationDigest(items[index]) || record.Sources == nil || record.Sources.Version != 1 || len(record.Sources.Omitted) != 0 {
			return nil, fmt.Errorf("validate Artifact receipt at index %d: %w", index, conversationFailure("conflict", "artifact_result_invalid"))
		}
		for _, root := range record.Sources.Runs {
			if rootSet[root] {
				continue
			}
			if len(roots) == 256 {
				return nil, conversationFailure("unavailable", "source_limit_exceeded")
			}
			rootSet[root] = true
			roots = append(roots, root)
		}
	}
	return batch.audit.sources(ctx, &agentsdk.ConversationSources{Version: 1, Runs: roots})
}
