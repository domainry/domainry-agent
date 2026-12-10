package application

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
)

const conversationTaskArtifactRecordChunk = 256

// conversationTaskArtifactBatch owns the complete collection boundary for
// immutable Artifact metadata embedded in Task receipts. Authorization crosses
// an Enterprise host once, while persistence uses bounded collection reads;
// neither path loops over a single-item I/O method.
type conversationTaskArtifactBatch struct {
	service   conversationTaskArtifactDependencies
	content   conversationContentRepositoryPorts
	options   ConversationOptions
	authority agentsdk.ConversationAuthority
}

type conversationTaskArtifactDependencies interface {
	authorize(agentsdk.ConversationAuthority) error
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
}

func newConversationTaskArtifactBatch(service conversationTaskArtifactDependencies, content conversationContentRepositoryPorts, options ConversationOptions, authority agentsdk.ConversationAuthority) *conversationTaskArtifactBatch {
	return &conversationTaskArtifactBatch{service: service, content: content, options: options, authority: authority}
}

func (batch *conversationTaskArtifactBatch) Load(ctx context.Context, items []agentsdk.ConversationArtifact) ([]persistence.ConversationArtifactRecord, error) {
	if len(items) == 0 {
		return []persistence.ConversationArtifactRecord{}, nil
	}
	if batch == nil || batch.service == nil {
		return nil, conversationFailure("unavailable", "artifacts_unavailable")
	}
	if err := batch.service.authorize(batch.authority); err != nil {
		return nil, err
	}
	ports := batch.content
	definition, known := artifactTool("artifact_read")
	if !known || ports.artifacts == nil || ports.artifactRecords == nil || batch.options.PersonalAuthorizer == nil {
		return nil, conversationFailure("unavailable", "artifacts_unavailable")
	}
	requests := make([]agentsdk.ConversationToolRequest, len(items))
	queries := make([]dataaccess.ConversationArtifactRecordQuery, len(items))
	for index, item := range items {
		raw, err := json.Marshal(map[string]any{"id": item.ID, "version": item.Version})
		if err != nil {
			return nil, fmt.Errorf("encode Task Artifact read authorization at index %d: %w", index, err)
		}
		requests[index] = agentsdk.ConversationToolRequest{
			Authority:  batch.authority,
			Definition: definition,
			Call:       agentsdk.ConversationToolCall{Name: definition.Key, Arguments: string(raw)},
		}
		queries[index] = dataaccess.ConversationArtifactRecordQuery{ArtifactID: item.ID, Version: item.Version}
	}
	for start := 0; start < len(requests); start += conversationTaskArtifactRecordChunk {
		end := min(start+conversationTaskArtifactRecordChunk, len(requests))
		if err := batch.authorize(ctx, requests[start:end]); err != nil {
			return nil, fmt.Errorf("authorize Task Artifact read chunk starting at index %d: %w", start, err)
		}
	}
	records := make([]persistence.ConversationArtifactRecord, len(queries))
	for start := 0; start < len(queries); start += conversationTaskArtifactRecordChunk {
		end := min(start+conversationTaskArtifactRecordChunk, len(queries))
		loaded, err := newConversationArtifactRecordBatch(ports.artifactRecords, batch.authority).Load(ctx, queries[start:end])
		if err != nil {
			return nil, fmt.Errorf("read Task Artifact record chunk starting at index %d: %w", start, err)
		}
		copy(records[start:end], loaded)
	}
	return records, nil
}

func (batch *conversationTaskArtifactBatch) authorize(ctx context.Context, requests []agentsdk.ConversationToolRequest) error {
	policy := batch.options.PersonalAuthorizer
	if authorizer, ok := policy.(enterpriseconversation.ToolBatchAuthorizer); ok {
		callCtx, cancel := batch.service.externalCallContext(ctx, 0)
		decisions, itemErrors, err := authorizer.AuthorizeConversationTools(callCtx, requests)
		callErr := callCtx.Err()
		cancel()
		if callErr != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return conversationFailure("unavailable", "tool_authorization_timeout")
		}
		if err != nil {
			return fmt.Errorf("authorize Task Artifact read batch: %w", err)
		}
		if len(decisions) != len(requests) || itemErrors != nil && len(itemErrors) != len(requests) {
			return conversationFailure("unavailable", "artifact_authorization_batch_invalid")
		}
		for index, decision := range decisions {
			if itemErrors != nil && itemErrors[index] != nil {
				return fmt.Errorf("authorize Task Artifact read at index %d: %w", index, itemErrors[index])
			}
			if !decision.Granted || decision.ConfirmationRequired {
				return conversationFailure("forbidden", "tool_access_denied")
			}
		}
		return nil
	}
	if len(requests) != 1 {
		return conversationFailure("unavailable", "artifact_authorization_batch_unavailable")
	}
	decision, err := batch.service.authorizeConversationTool(ctx, policy, requests[0])
	if err != nil {
		return err
	}
	if !decision.Granted || decision.ConfirmationRequired {
		return conversationFailure("forbidden", "tool_access_denied")
	}
	return nil
}
