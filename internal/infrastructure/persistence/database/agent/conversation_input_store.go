package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

// Freeze the exact reply input before calling the provider. Recovery and manual
// retry reuse it even if user preferences change while the request is running.
func (s *ConversationStore) ModelInput(ctx context.Context, claim agentpersistence.ConversationClaim, input *agentsdk.ConversationModelRequest) (agentsdk.ConversationModelRequest, bool, error) {
	var out agentsdk.ConversationModelRequest
	found := false
	err := s.claimedRunTransaction(ctx, func(tx *sql.Tx) error {
		row, err := s.lockedClaimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		p := executionScope(claim, -1)
		columns := []string{"input_revision", "input_status", "lineage_digest", "authorization_epoch", "invalidated_code", "payload_json"}
		columns = append(columns, conversationMemoryProjectionColumns...)
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationStepInputTable).
			Columns(columns...).Where(p).Build()
		if err != nil {
			return err
		}
		var raw []byte
		var inputRevision int64
		var inputStatus, lineageDigest, authorizationEpoch, invalidatedCode string
		var memoryProjection conversationMemorySnapshotPhysicalProjection
		targets := []any{&inputRevision, &inputStatus, &lineageDigest, &authorizationEpoch, &invalidatedCode, &raw}
		targets = append(targets, memoryProjection.scanTargets()...)
		err = tx.QueryRowContext(ctx, q, args...).Scan(targets...)
		if err == nil {
			if inputRevision != conversationContextInputRevision || !validConversationAuthorizationEpoch(authorizationEpoch) || inputStatus != "frozen" && inputStatus != "invalidated" || inputStatus == "frozen" && invalidatedCode != "" || inputStatus == "invalidated" && invalidatedCode == "" {
				return conversationError("conflict", "input_projection_drift")
			}
			if inputStatus == "invalidated" {
				return conversationError("conflict", "input_invalidated")
			}
			found = true
			if err = unmarshalDurableJSON(raw, &out); err != nil {
				return err
			}
			if err = memoryProjection.validate(out.MemoryContext); err != nil {
				return err
			}
			if err = s.restoreModelInputSources(ctx, tx, p, &out); err != nil {
				return err
			}
			var sources []agentsdk.ConversationRunReference
			if out.Sources != nil {
				sources = out.Sources.Runs
			}
			lineage, lineageErr := completeConversationModelContextLineage(claim, out.Messages, sources)
			if lineageErr != nil {
				return lineageErr
			}
			actualDigest, lineageErr := conversationContextLineageDigest(lineage)
			if lineageErr != nil || actualDigest != lineageDigest {
				return conversationError("conflict", "input_lineage_drift")
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		found = false
		if input == nil {
			return nil
		}
		if len(input.Messages) == 0 || !validStoredConversationModelMessages(input.Messages, claim.Run.ConversationID) || storedConversationModelMessagesHaveImages(input.Messages) && !input.ModelCapabilities.ImageInput {
			return conversationError("bad_request", "model_input_invalid")
		}
		var sources []agentsdk.ConversationRunReference
		if input.Sources != nil {
			sources = input.Sources.Runs
		}
		lineage, err := completeConversationModelContextLineage(claim, input.Messages, sources)
		if err != nil {
			return err
		}
		lineageDigest, err = conversationContextLineageDigest(lineage)
		if err != nil {
			return err
		}
		old := row
		frozen := *input
		if input.Sources != nil {
			sources := *input.Sources
			// Runs is not omitempty: preserve [] versus null on exact retry.
			if sources.Runs != nil {
				sources.Runs = []agentsdk.ConversationRunReference{}
			}
			frozen.Sources = &sources
			if err = s.writeStepSourceEdges(ctx, tx, claim, -1, input.Sources.Runs); err != nil {
				return err
			}
		}
		projection := modelInputSourceProjection(frozen)
		frozenRaw, err := marshalDurableJSON(frozen)
		if err != nil {
			return fmt.Errorf("encode frozen model input: %w", err)
		}
		projectionRaw, err := marshalDurableJSON(projection)
		if err != nil {
			return fmt.Errorf("encode model input source projection: %w", err)
		}
		memoryProjection, err = newConversationMemorySnapshotPhysicalProjection(input.MemoryContext)
		if err != nil {
			return err
		}
		insertColumns := []string{"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "input_status", "lineage_digest", "authorization_epoch", "invalidated_code", "invalidated_at", "tools_hash", "payload_json", "source_context_json"}
		insertColumns = append(insertColumns, conversationMemoryProjectionColumns...)
		insertValues := []any{conversationOwner(claim.Authority), claim.Run.ConversationID, claim.Run.ID, -1, conversationContextInputRevision, "frozen", lineageDigest, "", "", int64(0), "", frozenRaw, projectionRaw}
		insertValues = append(insertValues, memoryProjection.values()...)
		q, args, err = query.NewInsertBuilder(s.store.Renderer(), conversationStepInputTable).
			Columns(insertColumns...).Values(insertValues...).Build()
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return err
		}
		if err = s.writeContextLineage(ctx, tx, claim, -1, conversationContextInputRevision, lineage); err != nil {
			return err
		}
		if view := conversationContextView(input.ContextWindow, input.Context, nil); view != nil {
			if err = s.event(ctx, tx, &row, "context.assembled", map[string]any{"attempt": row.Run.Attempt, "context": view}); err != nil {
				return err
			}
		}
		if err = s.saveRun(ctx, tx, row, old); err != nil {
			return err
		}
		out = *input
		found = true
		return nil
	})
	return out, found, err
}

func (s *ConversationStore) restoreModelInputSources(ctx context.Context, db conversationDB, predicate query.Predicate, input *agentsdk.ConversationModelRequest) error {
	edges, err := s.readStepSourceEdges(ctx, db, predicate)
	if err != nil {
		return err
	}
	if len(edges) > 0 {
		if input.Sources == nil {
			return conversationError("conflict", "source_reference_invalid")
		}
		input.Sources.Runs = edges[0].Sources
	}
	return nil
}

// The source auditor needs registered context and image references. Other
// user/assistant transcript text is not evidence.
func modelInputSourceProjection(input agentsdk.ConversationModelRequest) agentsdk.ConversationModelRequest {
	indexes := map[int]bool{}
	if input.Context != nil {
		for _, ref := range input.Context.Sources {
			indexes[ref.MessageIndex] = true
		}
	}
	messages := make([]agentsdk.ConversationModelMessage, len(input.Messages))
	for index, message := range input.Messages {
		if indexes[index] {
			messages[index] = message
			continue
		}
		for _, block := range message.ContentBlocks {
			if block.Type == "image" && block.Image != nil {
				messages[index].ContentBlocks = append(messages[index].ContentBlocks, block)
			}
		}
	}
	input.Messages = messages
	return input
}
