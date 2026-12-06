package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-orm/query"
)

type conversationInteractionExpiryEvent struct {
	authority      agentsdk.ConversationAuthority
	conversationID string
	runID          string
	sequence       int64
	createdAt      time.Time
	kind           string
	data           map[string]any
}

type conversationInteractionExpiryProjectionItem struct {
	projection          enterpriseconversation.InteractionExpireProjection
	conversation        agentsdk.Conversation
	conversationChanged bool
	old                 conversationRunRow
	projected           conversationRunRow
	record              agentpersistence.ConversationInteractionRecord
	runPayload          []byte
	events              []conversationInteractionExpiryEvent
}

func (item conversationInteractionExpiryProjectionItem) owner() string {
	return conversationOwner(item.projection.Scope.Authority)
}

func (item conversationInteractionExpiryProjectionItem) runKey() string {
	return conversationInteractionExpiryProjectionKey(item.owner(), item.projection.Scope.ConversationID, item.projection.Scope.RunID)
}

func (item conversationInteractionExpiryProjectionItem) interactionKey() string {
	return item.runKey() + "\x00" + item.projection.InteractionID
}

func conversationInteractionExpiryProjectionKey(owner, conversationID, runID string) string {
	return owner + "\x00" + conversationID + "\x00" + runID
}

type conversationInteractionExpiryProjectionBatch struct {
	store       *ConversationStore
	projections []enterpriseconversation.InteractionExpireProjection
	now         time.Time
	items       []conversationInteractionExpiryProjectionItem
}

func (s *ConversationStore) expireProjectedInteractions(ctx context.Context, tx *sql.Tx, projections []enterpriseconversation.InteractionExpireProjection) error {
	batch, err := newConversationInteractionExpiryProjectionBatch(s, projections, time.Now().UTC().Truncate(time.Millisecond))
	if err != nil {
		return err
	}
	return batch.Apply(ctx, tx)
}

func newConversationInteractionExpiryProjectionBatch(store *ConversationStore, projections []enterpriseconversation.InteractionExpireProjection, now time.Time) (*conversationInteractionExpiryProjectionBatch, error) {
	if store == nil || store.store == nil || len(projections) == 0 || len(projections) > 500 || now.IsZero() {
		return nil, fmt.Errorf("Conversation Interaction expiry projection batch is invalid")
	}
	seen := make(map[string]bool, len(projections))
	for index, projection := range projections {
		key := conversationInteractionExpiryProjectionKey(conversationOwner(projection.Scope.Authority), projection.Scope.ConversationID, projection.Scope.RunID)
		if !projection.Valid() || seen[key] {
			return nil, fmt.Errorf("Conversation Interaction expiry projection at index %d is invalid", index)
		}
		seen[key] = true
	}
	return &conversationInteractionExpiryProjectionBatch{
		store: store, projections: append([]enterpriseconversation.InteractionExpireProjection(nil), projections...), now: now.UTC(),
	}, nil
}

func (batch *conversationInteractionExpiryProjectionBatch) Apply(ctx context.Context, tx *sql.Tx) error {
	if tx == nil {
		return fmt.Errorf("Conversation Interaction expiry projection requires the Harness SQL transaction")
	}
	conversations, err := batch.loadConversations(ctx, tx)
	if err != nil {
		return err
	}
	runs, err := batch.loadRuns(ctx, tx)
	if err != nil {
		return err
	}
	interactions, err := batch.loadInteractions(ctx, tx)
	if err != nil {
		return err
	}
	if err = batch.prepare(conversations, runs, interactions); err != nil {
		return err
	}
	if err = batch.interruptGeneratedMessages(ctx, tx); err != nil {
		return err
	}
	if err = batch.updateInteractions(ctx, tx); err != nil {
		return err
	}
	if err = batch.updateConversations(ctx, tx); err != nil {
		return err
	}
	if err = batch.insertEvents(ctx, tx); err != nil {
		return err
	}
	if err = batch.updateRuns(ctx, tx); err != nil {
		return err
	}
	return nil
}

func (batch *conversationInteractionExpiryProjectionBatch) loadConversations(ctx context.Context, tx *sql.Tx) (map[string]agentsdk.Conversation, error) {
	predicates := make([]query.Predicate, len(batch.projections))
	for index, projection := range batch.projections {
		predicates[index] = conversationScope(projection.Scope.Authority, projection.Scope.ConversationID)
	}
	columns := append([]string{"owner_key"}, conversationProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(batch.store.store.Renderer(), "_agent_conversations").Columns(columns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Interaction expiry conversation batch read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Interaction expiry conversations: %w", err)
	}
	conversations := make(map[string]agentsdk.Conversation, len(batch.projections))
	for rows.Next() {
		var owner string
		conversation, _, scanErr := scanConversationProjection(rows, &owner)
		if scanErr != nil {
			return nil, errors.Join(fmt.Errorf("scan Conversation Interaction expiry conversation: %w", scanErr), rows.Close())
		}
		key := owner + "\x00" + conversation.ID
		if _, duplicate := conversations[key]; duplicate {
			return nil, errors.Join(conversationError("conflict", "conversation_projection_drift"), rows.Close())
		}
		conversations[key] = conversation
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("finish Conversation Interaction expiry conversation batch read: %w", err)
	}
	return conversations, nil
}

func (batch *conversationInteractionExpiryProjectionBatch) loadRuns(ctx context.Context, tx *sql.Tx) (map[string]conversationRunRow, error) {
	predicates := make([]query.Predicate, len(batch.projections))
	for index, projection := range batch.projections {
		predicates[index] = query.And(conversationRunScope(projection.Scope.Authority, projection.Scope.ConversationID), query.Equal("run_id", projection.Scope.RunID))
	}
	statement, args, err := query.NewSelectBuilder(batch.store.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Interaction expiry Run batch read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Interaction expiry Runs: %w", err)
	}
	runs := make(map[string]conversationRunRow, len(batch.projections))
	for rows.Next() {
		row, scanErr := scanConversationRun(rows)
		if scanErr != nil {
			return nil, errors.Join(fmt.Errorf("scan Conversation Interaction expiry Run: %w", scanErr), rows.Close())
		}
		key := conversationInteractionExpiryProjectionKey(conversationOwner(row.Authority), row.Run.ConversationID, row.Run.ID)
		if _, duplicate := runs[key]; duplicate {
			return nil, errors.Join(conversationError("conflict", "run_projection_drift"), rows.Close())
		}
		runs[key] = row
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("finish Conversation Interaction expiry Run batch read: %w", err)
	}
	return runs, nil
}

func (batch *conversationInteractionExpiryProjectionBatch) loadInteractions(ctx context.Context, tx *sql.Tx) (map[string]agentpersistence.ConversationInteractionRecord, error) {
	predicates := make([]query.Predicate, len(batch.projections))
	for index, projection := range batch.projections {
		predicates[index] = query.And(
			conversationScope(projection.Scope.Authority, projection.Scope.ConversationID),
			query.Equal("run_id", projection.Scope.RunID), query.Equal("interaction_id", projection.InteractionID),
		)
	}
	columns := append([]string{"owner_key"}, conversationInteractionRecordColumns...)
	statement, args, err := query.NewSelectBuilder(batch.store.store.Renderer(), interactionTable).Columns(columns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Interaction expiry record batch read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Interaction expiry records: %w", err)
	}
	interactions := make(map[string]agentpersistence.ConversationInteractionRecord, len(batch.projections))
	for rows.Next() {
		var owner string
		record, scanErr := scanConversationInteractionRecord(rows, &owner)
		if scanErr != nil {
			return nil, errors.Join(fmt.Errorf("scan Conversation Interaction expiry record: %w", scanErr), rows.Close())
		}
		key := conversationInteractionExpiryProjectionKey(owner, record.Interaction.ConversationID, record.Interaction.RunID) + "\x00" + record.Interaction.ID
		if _, duplicate := interactions[key]; duplicate {
			return nil, errors.Join(conversationError("conflict", "interaction_projection_drift"), rows.Close())
		}
		interactions[key] = record
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("finish Conversation Interaction expiry record batch read: %w", err)
	}
	return interactions, nil
}

func (batch *conversationInteractionExpiryProjectionBatch) prepare(conversations map[string]agentsdk.Conversation, runs map[string]conversationRunRow, interactions map[string]agentpersistence.ConversationInteractionRecord) error {
	batch.items = make([]conversationInteractionExpiryProjectionItem, len(batch.projections))
	for index, projection := range batch.projections {
		owner := conversationOwner(projection.Scope.Authority)
		conversation, conversationFound := conversations[owner+"\x00"+projection.Scope.ConversationID]
		old, runFound := runs[conversationInteractionExpiryProjectionKey(owner, projection.Scope.ConversationID, projection.Scope.RunID)]
		interactionKey := conversationInteractionExpiryProjectionKey(owner, projection.Scope.ConversationID, projection.Scope.RunID) + "\x00" + projection.InteractionID
		record, interactionFound := interactions[interactionKey]
		interaction := record.Interaction
		if !conversationFound || !runFound || !interactionFound || interaction.Status != "pending" || interaction.Revision != projection.ExpectedRevision ||
			!interaction.ExpiresAt.Equal(projection.ExpectedExpiresAt) || interaction.ExpiresAt.After(batch.now) ||
			old.Run.Interaction == nil || old.Run.Interaction.ID != interaction.ID || !old.Run.Waiting() {
			return conversationError("conflict", "interaction_expiry_changed")
		}
		item := conversationInteractionExpiryProjectionItem{projection: projection, conversation: conversation, old: old, projected: old, record: record}
		item.record.Interaction.Status = "expired"
		item.record.Interaction.Revision++
		item.projected.Run.Interaction = &item.record.Interaction
		if err := item.appendEvent(batch.now, "interaction.expired", map[string]any{"interaction": item.record.Interaction}); err != nil {
			return fmt.Errorf("project Conversation Interaction expiry event at index %d: %w", index, err)
		}
		item.projected.Run.Status, item.projected.Run.ErrorCode = "failed", "interaction_expired"
		item.projected.Owner, item.projected.Expires = "", 0
		item.projected.Fence++
		if item.conversation.ActiveRunID == item.projected.Run.ID {
			item.conversation.ActiveRunID = ""
			item.conversationChanged = true
		}
		if err := item.appendEvent(batch.now, "run.failed", map[string]any{"attempt": item.projected.Run.Attempt, "error_code": item.projected.Run.ErrorCode}); err != nil {
			return fmt.Errorf("project expired Conversation Run failure event at index %d: %w", index, err)
		}
		var payloadErr error
		item.runPayload, payloadErr = conversationRunPayload(item.projected)
		if payloadErr != nil {
			return fmt.Errorf("encode expired Conversation Run %q: %w", item.projected.Run.ID, payloadErr)
		}
		batch.items[index] = item
	}
	return nil
}

func (item *conversationInteractionExpiryProjectionItem) appendEvent(now time.Time, kind string, data map[string]any) error {
	if _, err := newConversationCompactionProjection(kind, data, item.projected.Run.Attempt); err != nil {
		return err
	}
	if err := projectConversationExecutionEvent(&item.projected.Run, kind, data); err != nil {
		return err
	}
	item.projected.EventSeq++
	item.projected.Run.LastEventSeq = item.projected.EventSeq
	item.projected.Run.UpdatedAt = now
	item.events = append(item.events, conversationInteractionExpiryEvent{
		authority: item.projected.Authority, conversationID: item.projected.Run.ConversationID, runID: item.projected.Run.ID,
		sequence: item.projected.EventSeq, createdAt: now, kind: kind, data: data,
	})
	return nil
}

type conversationInteractionExpiryMessageUpdate struct {
	owner   string
	record  conversationMessageRecord
	payload []byte
}

func (batch *conversationInteractionExpiryProjectionBatch) interruptGeneratedMessages(ctx context.Context, tx *sql.Tx) error {
	predicates := make([]query.Predicate, len(batch.items))
	targets := make(map[string]bool, len(batch.items))
	for index, item := range batch.items {
		predicates[index] = query.And(conversationItemScope(item.projected.Authority, item.projected.Run.ConversationID, conversationItemMessage), query.Equal("run_id", item.projected.Run.ID))
		targets[item.runKey()] = true
	}
	columns := append([]string{"owner_key"}, conversationMessageRecordColumns...)
	statement, args, err := query.NewSelectBuilder(batch.store.store.Renderer(), conversationItemTable).Columns(columns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return fmt.Errorf("build expired Conversation generated-message batch read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read expired Conversation generated messages: %w", err)
	}
	updates := make([]conversationInteractionExpiryMessageUpdate, 0)
	for rows.Next() {
		var owner string
		record, scanErr := scanConversationMessageRecord(rows, &owner)
		if scanErr != nil {
			return errors.Join(fmt.Errorf("scan expired Conversation generated message: %w", scanErr), rows.Close())
		}
		key := conversationInteractionExpiryProjectionKey(owner, record.conversationID, record.runID)
		if !targets[key] {
			return errors.Join(conversationError("conflict", "message_projection_drift"), rows.Close())
		}
		if record.message.Generation == nil || record.message.Generation.Status != "generating" {
			continue
		}
		if record.message.Role != "assistant" {
			return errors.Join(conversationError("conflict", "message_projection_drift"), rows.Close())
		}
		generation := *record.message.Generation
		generation.Status = "interrupted"
		record.message.Generation = &generation
		payload, encodeErr := marshalDurableJSON(conversationMessagePayloadOf(record.message))
		if encodeErr != nil {
			return errors.Join(fmt.Errorf("encode interrupted Conversation generated message %q: %w", record.messageID, encodeErr), rows.Close())
		}
		updates = append(updates, conversationInteractionExpiryMessageUpdate{owner: owner, record: record, payload: payload})
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("finish expired Conversation generated-message batch read: %w", err)
	}
	if len(updates) == 0 {
		return nil
	}
	matches := make([]query.Predicate, len(updates))
	for index, update := range updates {
		matches[index] = query.And(query.Equal("id", update.record.physicalID), query.Equal("owner_key", update.owner), query.Equal("item_kind", conversationItemMessage), query.Equal("reference_id", update.record.messageID))
	}
	statement, args, err = query.NewUpdateBuilder(batch.store.store.Renderer(), conversationItemTable).
		SetExpression("payload_json", conversationInteractionExpiryCase(matches, func(index int) any { return updates[index].payload }, "payload_json")).
		Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build expired Conversation generated-message batch update: %w", err)
	}
	return executeConversationInteractionExpiryBatch(ctx, tx, statement, args, len(updates), "interrupt Conversation generated messages")
}

func (batch *conversationInteractionExpiryProjectionBatch) updateInteractions(ctx context.Context, tx *sql.Tx) error {
	matches := make([]query.Predicate, len(batch.items))
	for index, item := range batch.items {
		matches[index] = query.And(
			conversationScope(item.projection.Scope.Authority, item.projection.Scope.ConversationID),
			query.Equal("run_id", item.projection.Scope.RunID), query.Equal("interaction_id", item.projection.InteractionID),
			query.Equal("status", "pending"), query.Equal("revision", item.projection.ExpectedRevision),
			query.Equal("expires_at", item.projection.ExpectedExpiresAt.UnixMilli()),
		)
	}
	statement, args, err := query.NewUpdateBuilder(batch.store.store.Renderer(), interactionTable).
		Set("status", "expired").
		SetExpression("revision", conversationInteractionExpiryCase(matches, func(index int) any { return batch.items[index].record.Interaction.Revision }, "revision")).
		Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation Interaction expiry batch update: %w", err)
	}
	return executeConversationInteractionExpiryBatch(ctx, tx, statement, args, len(batch.items), "expire Conversation Interactions")
}

func (batch *conversationInteractionExpiryProjectionBatch) updateConversations(ctx context.Context, tx *sql.Tx) error {
	changed := make([]conversationInteractionExpiryProjectionItem, 0, len(batch.items))
	for _, item := range batch.items {
		if item.conversationChanged {
			changed = append(changed, item)
		}
	}
	if len(changed) == 0 {
		return nil
	}
	matches := make([]query.Predicate, len(changed))
	for index, item := range changed {
		matches[index] = query.And(
			conversationScope(item.projection.Scope.Authority, item.projection.Scope.ConversationID),
			query.Equal("revision", item.conversation.Revision), query.Equal("active_run_id", item.projection.Scope.RunID),
		)
	}
	statement, args, err := query.NewUpdateBuilder(batch.store.store.Renderer(), "_agent_conversations").
		Set("active_run_id", "").
		SetExpression("revision", conversationInteractionExpiryCase(matches, func(index int) any { return changed[index].conversation.Revision + 1 }, "revision")).
		SetExpression("updated_at", conversationInteractionExpiryCase(matches, func(int) any { return batch.now.UnixMilli() }, "updated_at")).
		Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build expired Conversation batch update: %w", err)
	}
	return executeConversationInteractionExpiryBatch(ctx, tx, statement, args, len(changed), "release expired Conversations")
}

func (batch *conversationInteractionExpiryProjectionBatch) insertEvents(ctx context.Context, tx *sql.Tx) error {
	columns := []string{"owner_key", "conversation_id", "item_kind", "item_key", "reference_id", "run_id", "seq", "created_at", "payload_json"}
	columns = append(columns, conversationCompactionProjectionColumns...)
	insert := query.NewInsertBuilder(batch.store.store.Renderer(), conversationItemTable).Columns(columns...)
	eventCount := 0
	for _, item := range batch.items {
		for _, event := range item.events {
			durable := agentsdk.ConversationEvent{RunID: event.runID, Seq: event.sequence, Type: event.kind, Data: event.data, CreatedAt: event.createdAt}
			itemKey := conversationRunEventItemKey(event.runID, event.sequence)
			values := []any{conversationOwner(event.authority), event.conversationID, conversationItemRunEvent, itemKey, itemKey, event.runID, event.sequence, event.createdAt.UnixMilli(), conversationJSONParam(durable)}
			values = append(values, (conversationCompactionProjection{}).values()...)
			insert.Values(values...)
			eventCount++
		}
	}
	if eventCount != len(batch.items)*2 {
		return fmt.Errorf("Conversation Interaction expiry event batch is incomplete")
	}
	statement, args, err := insert.Build()
	if err != nil {
		return fmt.Errorf("build Conversation Interaction expiry event batch: %w", err)
	}
	return executeConversationInteractionExpiryBatch(ctx, tx, statement, args, eventCount, "insert Conversation Interaction expiry events")
}

func (batch *conversationInteractionExpiryProjectionBatch) updateRuns(ctx context.Context, tx *sql.Tx) error {
	whereMatches := make([]query.Predicate, len(batch.items))
	caseMatches := make([]query.Predicate, len(batch.items))
	for index, item := range batch.items {
		caseMatches[index] = query.And(
			agentRunKindPredicate(agentRunKindConversation), query.Equal("owner_key", item.owner()),
			query.Equal("conversation_id", item.projected.Run.ConversationID), query.Equal("run_id", item.projected.Run.ID),
		)
		whereMatches[index] = query.And(
			caseMatches[index], query.Equal("fencing_token", item.old.Fence), query.Equal("status", item.old.Run.Status), query.Equal("event_seq", item.old.EventSeq),
		)
	}
	statement, args, err := query.NewUpdateBuilder(batch.store.store.Renderer(), agentRunTable).
		SetExpression("payload_json", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].runPayload }, "payload_json")).
		SetExpression("status", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].projected.Run.Status }, "status")).
		SetExpression("lease_owner", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].projected.Owner }, "lease_owner")).
		SetExpression("fencing_token", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].projected.Fence }, "fencing_token")).
		SetExpression("lease_expires_at", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].projected.Expires }, "lease_expires_at")).
		SetExpression("event_seq", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].projected.EventSeq }, "event_seq")).
		SetExpression("conversation_error_code", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].projected.Run.ErrorCode }, "conversation_error_code")).
		SetExpression("updated_at", conversationInteractionExpiryCase(caseMatches, func(index int) any { return batch.items[index].projected.Run.UpdatedAt.UnixMilli() }, "updated_at")).
		Where(query.Or(whereMatches...)).Build()
	if err != nil {
		return fmt.Errorf("build expired Conversation Run batch update: %w", err)
	}
	return executeConversationInteractionExpiryBatch(ctx, tx, statement, args, len(batch.items), "update expired Conversation Runs")
}

func conversationInteractionExpiryCase(matches []query.Predicate, value func(int) any, fallback string) query.Expression {
	expression := query.CaseWhen(matches[0], value(0))
	for index := 1; index < len(matches); index++ {
		expression = expression.When(matches[index], value(index))
	}
	return expression.Else(query.Column(fallback))
}

func executeConversationInteractionExpiryBatch(ctx context.Context, tx *sql.Tx, statement string, args []any, expected int, operation string) error {
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("%s: %w", operation, err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read %s row count: %w", operation, err)
	}
	if affected != int64(expected) {
		return fmt.Errorf("%s updated %d of %d rows: %w", operation, affected, expected, conversationError("conflict", "interaction_expiry_changed"))
	}
	return nil
}
