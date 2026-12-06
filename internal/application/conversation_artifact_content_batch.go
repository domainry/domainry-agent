package application

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/artifact"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// conversationArtifactContentBatchStorage is the optional host collection
// boundary for immutable external bodies. Item errors preserve input order;
// the final error represents failure of the whole collection call.
type conversationArtifactContentBatchStorage interface {
	ReadArtifactContents(context.Context, []string, agentsdk.ConversationAuthority) ([][]byte, []error, error)
}

type conversationArtifactContentBatch struct {
	storage   agentsdk.ConversationArtifactStorage
	authority agentsdk.ConversationAuthority
}

func newConversationArtifactContentBatch(storage agentsdk.ConversationArtifactStorage, authority agentsdk.ConversationAuthority) *conversationArtifactContentBatch {
	return &conversationArtifactContentBatch{storage: storage, authority: authority}
}

func (batch *conversationArtifactContentBatch) Validate(ctx context.Context, records []persistence.ConversationArtifactRecord) error {
	if len(records) == 0 {
		return nil
	}
	raw := make([][]byte, len(records))
	externalIndexes := make([]int, 0, len(records))
	references := make([]string, 0, len(records))
	for index, record := range records {
		if (len(record.Body) == 0) == (record.BodyRef == "") {
			return fmt.Errorf("validate Artifact content at index %d: %w", index, conversationFailure("unavailable", "artifact_content_invalid"))
		}
		if record.BodyRef == "" {
			raw[index] = record.Body
			continue
		}
		externalIndexes = append(externalIndexes, index)
		references = append(references, record.BodyRef)
	}
	if len(references) > 0 {
		if batch == nil || batch.storage == nil {
			return conversationFailure("unavailable", "artifact_storage_required")
		}
		var values [][]byte
		if storage, ok := batch.storage.(conversationArtifactContentBatchStorage); ok {
			itemErrors := []error(nil)
			var err error
			values, itemErrors, err = storage.ReadArtifactContents(ctx, references, batch.authority)
			if err != nil {
				return fmt.Errorf("read Artifact content batch: %w", err)
			}
			if len(values) != len(references) || itemErrors != nil && len(itemErrors) != len(references) {
				return conversationFailure("unavailable", "artifact_content_batch_invalid")
			}
			for index := range values {
				if itemErrors != nil && itemErrors[index] != nil {
					return fmt.Errorf("read Artifact content at index %d: %w", externalIndexes[index], itemErrors[index])
				}
			}
		} else if len(references) == 1 {
			value, err := batch.storage.ReadArtifactContent(ctx, references[0], batch.authority)
			if err != nil {
				return fmt.Errorf("read Artifact content at index %d: %w", externalIndexes[0], err)
			}
			values = [][]byte{value}
		} else {
			return conversationFailure("unavailable", "artifact_storage_batch_required")
		}
		for index, value := range values {
			raw[externalIndexes[index]] = value
		}
	}
	for index, record := range records {
		if len(raw[index]) != record.Artifact.Bytes || len(raw[index]) > artifact.MaxBytes || artifact.Hash(raw[index]) != record.Artifact.SHA256 {
			return fmt.Errorf("validate Artifact content at index %d: %w", index, conversationFailure("unavailable", "artifact_content_mismatch"))
		}
		content, err := artifact.Decode(raw[index])
		if err != nil || content.Kind != record.Artifact.Kind {
			return fmt.Errorf("validate Artifact content at index %d: %w", index, conversationFailure("unavailable", "artifact_content_invalid"))
		}
	}
	return ctx.Err()
}
