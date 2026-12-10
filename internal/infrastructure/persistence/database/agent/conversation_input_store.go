package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
)

type preparedConversationModelInputFreeze struct {
	input                         agentsdk.ConversationModelRequest
	lineage                       []conversationContextLineageRecord
	inputInsert, sourceInsert     agentdriver.AtomicRowsInsert
	fragmentInsert                agentdriver.AtomicRowsInsert
	parentInserts                 []agentdriver.AtomicRowsInsert
	view                          *agentsdk.ConversationContextView
	eventPayloadJSON, contextJSON string
	occurredAt                    time.Time
}

func prepareConversationModelInputFreeze(claim agentpersistence.ConversationClaim, input agentsdk.ConversationModelRequest) (preparedConversationModelInputFreeze, error) {
	prepared := preparedConversationModelInputFreeze{input: input, occurredAt: time.Now().UTC()}
	if len(input.Messages) == 0 || !validStoredConversationModelMessages(input.Messages, claim.Run.ConversationID) || storedConversationModelMessagesHaveImages(input.Messages) && !input.ModelCapabilities.ImageInput {
		return prepared, conversationError("bad_request", "model_input_invalid")
	}
	var sources []agentsdk.ConversationRunReference
	if input.Sources != nil {
		sources = input.Sources.Runs
	}
	lineage, err := completeConversationModelContextLineage(claim, input.Messages, sources)
	if err != nil {
		return prepared, err
	}
	lineageDigest, err := conversationContextLineageDigest(lineage)
	if err != nil {
		return prepared, err
	}
	prepared.lineage = lineage
	frozen := input
	if input.Sources != nil {
		frozenSources := *input.Sources
		if frozenSources.Runs != nil {
			frozenSources.Runs = []agentsdk.ConversationRunReference{}
		}
		frozen.Sources = &frozenSources
		prepared.sourceInsert, err = conversationStepSourceInsert(claim, -1, input.Sources.Runs)
		if err != nil {
			return prepared, err
		}
	}
	projection := modelInputSourceProjection(frozen)
	frozenRaw, err := marshalDurableJSON(frozen)
	if err != nil {
		return prepared, fmt.Errorf("encode frozen model input: %w", err)
	}
	projectionRaw, err := marshalDurableJSON(projection)
	if err != nil {
		return prepared, fmt.Errorf("encode model input source projection: %w", err)
	}
	memoryProjection, err := newConversationMemorySnapshotPhysicalProjection(input.MemoryContext)
	if err != nil {
		return prepared, err
	}
	columns := []string{"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "input_status", "lineage_digest", "authorization_epoch", "invalidated_code", "invalidated_at", "tools_hash", "payload_json", "source_context_json"}
	columns = append(columns, conversationMemoryProjectionColumns...)
	values := []any{conversationOwner(claim.Authority), claim.Run.ConversationID, claim.Run.ID, -1, conversationContextInputRevision, "frozen", lineageDigest, "", "", int64(0), "", frozenRaw, projectionRaw}
	values = append(values, memoryProjection.values()...)
	prepared.inputInsert = agentdriver.AtomicRowsInsert{Table: conversationStepInputTable, Columns: columns, Rows: [][]any{values}}
	prepared.fragmentInsert, prepared.parentInserts, err = conversationContextLineageInserts(claim, -1, conversationContextInputRevision, lineage)
	if err != nil {
		return prepared, err
	}
	prepared.view = conversationContextView(input.ContextWindow, input.Context, nil)
	if prepared.view != nil {
		data := map[string]any{"attempt": claim.Run.Attempt, "context": prepared.view}
		projected := claim.Run
		if err = projectConversationExecutionEvent(&projected, "context.assembled", data); err != nil {
			return prepared, err
		}
		contextRaw, encodeErr := marshalDurableJSON(prepared.view)
		if encodeErr != nil {
			return prepared, fmt.Errorf("encode frozen model context view: %w", encodeErr)
		}
		eventRaw, encodeErr := marshalDurableJSON(agentsdk.ConversationEvent{RunID: claim.Run.ID, Type: "context.assembled", Data: data, CreatedAt: prepared.occurredAt})
		if encodeErr != nil {
			return prepared, fmt.Errorf("encode frozen model context event: %w", encodeErr)
		}
		prepared.contextJSON, prepared.eventPayloadJSON = string(contextRaw), string(eventRaw)
	}
	return prepared, nil
}

// Freeze the exact reply input before calling the provider. Recovery and manual
// retry reuse it even if user preferences change while the request is running.
func (s *ConversationStore) ModelInput(ctx context.Context, claim agentpersistence.ConversationClaim, input *agentsdk.ConversationModelRequest) (agentsdk.ConversationModelRequest, bool, error) {
	if input == nil {
		eligibleRun := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns("id").Where(query.And(
			conversationRunScope(claim.Authority, claim.Run.ConversationID),
			query.Equal("run_id", claim.Run.ID),
			query.Equal("status", "running"),
			query.Equal("lease_owner", claim.Owner),
			query.Equal("fencing_token", claim.Fence),
			query.GreaterThan("lease_expires_at", time.Now().UnixMilli()),
			query.Equal("conversation_attempt", claim.Run.Attempt),
		))
		return s.readModelInput(ctx, s.store.Database(), claim, query.And(executionScope(claim, -1), query.ExistsSubquery(eligibleRun)))
	}
	prepared, err := prepareConversationModelInputFreeze(claim, *input)
	if err != nil {
		return agentsdk.ConversationModelRequest{}, false, err
	}
	atomic, err := s.store.DatabaseEngine().CommitConversationModelInputFreeze(ctx, s.store.Database(), s.store.Renderer(), agentdriver.ConversationModelInputFreezePlan{
		RunTable: agentRunTable, ItemTable: conversationItemTable,
		RunKind: agentRunKindConversation, ScopeKey: conversationRunScopeKey(claim.Authority, claim.Run.ConversationID), OwnerKey: conversationOwner(claim.Authority),
		ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, RunStatus: "running", LeaseOwner: claim.Owner,
		Fence: claim.Fence, LeaseValidAfter: time.Now().UnixMilli(), ExpectedAttempt: claim.Run.Attempt, Step: -1, InputRevision: conversationContextInputRevision,
		Input: prepared.inputInsert, Sources: prepared.sourceInsert, Fragments: prepared.fragmentInsert, Parents: prepared.parentInserts,
		EventItemKind: conversationItemRunEvent, EventPayloadJSON: prepared.eventPayloadJSON, ContextJSON: prepared.contextJSON, OccurredAt: prepared.occurredAt.UnixMilli(),
	})
	if err != nil {
		return agentsdk.ConversationModelRequest{}, false, err
	}
	if atomic.Supported {
		switch atomic.Outcome {
		case agentdriver.ConversationModelInputFreezeApplied:
			return *input, true, nil
		case agentdriver.ConversationModelInputFreezeReplayed:
			out, found, readErr := s.readModelInput(ctx, s.store.Database(), claim, executionScope(claim, -1))
			if readErr != nil {
				return out, false, readErr
			}
			if !found {
				return out, false, conversationError("conflict", "input_projection_drift")
			}
			return out, true, nil
		case agentdriver.ConversationModelInputFreezeLeaseLost:
			return agentsdk.ConversationModelRequest{}, false, conversationError("conflict", "lease_lost")
		case agentdriver.ConversationModelInputFreezeConflict:
			return agentsdk.ConversationModelRequest{}, false, conversationError("conflict", "input_projection_drift")
		default:
			return agentsdk.ConversationModelRequest{}, false, fmt.Errorf("Conversation model input freeze returned unknown outcome %q", atomic.Outcome)
		}
	}
	var out agentsdk.ConversationModelRequest
	found := false
	err = s.claimedRunTransaction(ctx, func(tx *sql.Tx) error {
		row, err := s.lockedClaimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		p := executionScope(claim, -1)
		out, found, err = s.readModelInput(ctx, tx, claim, p)
		if err != nil || found {
			return err
		}
		old := row
		if input.Sources != nil {
			if err = s.writeStepSourceEdges(ctx, tx, claim, -1, input.Sources.Runs); err != nil {
				return err
			}
		}
		q, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationStepInputTable).
			Columns(prepared.inputInsert.Columns...).Values(prepared.inputInsert.Rows[0]...).Build()
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return err
		}
		if err = s.writeContextLineage(ctx, tx, claim, -1, conversationContextInputRevision, prepared.lineage); err != nil {
			return err
		}
		if prepared.view != nil {
			if err = s.event(ctx, tx, &row, "context.assembled", map[string]any{"attempt": row.Run.Attempt, "context": prepared.view}); err != nil {
				return err
			}
		}
		if err = s.saveRun(ctx, tx, row, old); err != nil {
			return err
		}
		out = prepared.input
		found = true
		return nil
	})
	return out, found, err
}

func (s *ConversationStore) readModelInput(ctx context.Context, db conversationDB, claim agentpersistence.ConversationClaim, predicate query.Predicate) (agentsdk.ConversationModelRequest, bool, error) {
	var out agentsdk.ConversationModelRequest
	columns := []string{"input_revision", "input_status", "lineage_digest", "authorization_epoch", "invalidated_code", "payload_json"}
	columns = append(columns, conversationMemoryProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationStepInputTable).Columns(columns...).Where(predicate).Build()
	if err != nil {
		return out, false, err
	}
	var raw []byte
	var inputRevision int64
	var inputStatus, lineageDigest, authorizationEpoch, invalidatedCode string
	var memoryProjection conversationMemorySnapshotPhysicalProjection
	targets := []any{&inputRevision, &inputStatus, &lineageDigest, &authorizationEpoch, &invalidatedCode, &raw}
	targets = append(targets, memoryProjection.scanTargets()...)
	err = db.QueryRowContext(ctx, statement, args...).Scan(targets...)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	if inputRevision != conversationContextInputRevision || !validConversationAuthorizationEpoch(authorizationEpoch) || inputStatus != "frozen" && inputStatus != "invalidated" || inputStatus == "frozen" && invalidatedCode != "" || inputStatus == "invalidated" && invalidatedCode == "" {
		return out, false, conversationError("conflict", "input_projection_drift")
	}
	if inputStatus == "invalidated" {
		return out, false, conversationError("conflict", "input_invalidated")
	}
	if err = unmarshalDurableJSON(raw, &out); err != nil {
		return out, false, err
	}
	if err = memoryProjection.validate(out.MemoryContext); err != nil {
		return out, false, err
	}
	if err = s.restoreModelInputSources(ctx, db, executionScope(claim, -1), &out); err != nil {
		return out, false, err
	}
	var sources []agentsdk.ConversationRunReference
	if out.Sources != nil {
		sources = out.Sources.Runs
	}
	lineage, err := completeConversationModelContextLineage(claim, out.Messages, sources)
	if err != nil {
		return out, false, err
	}
	actualDigest, err := conversationContextLineageDigest(lineage)
	if err != nil || actualDigest != lineageDigest {
		return out, false, conversationError("conflict", "input_lineage_drift")
	}
	return out, true, nil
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
