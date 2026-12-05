package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentstate "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

type LifecycleStore struct{ store *Store }

func NewLifecycleStore(store *Store) LifecycleStore { return LifecycleStore{store: store} }

func (s LifecycleStore) ListLifecycleCandidates(ctx context.Context, tenantID string, queryValue agentpersistence.LifecycleQuery) ([]agentpersistence.LifecycleCandidate, error) {
	tenantID, err := normalizeTenantID(tenantID)
	if err != nil {
		return nil, err
	}
	type kindRetention struct {
		kind      string
		retention time.Duration
	}
	kinds := []kindRetention{}
	switch strings.TrimSpace(queryValue.PolicyKey) {
	case "agent.dialog.v1":
		kinds = []kindRetention{{"session", queryValue.Retention}, {"proposal", queryValue.Retention}}
	}
	result := []agentpersistence.LifecycleCandidate{}
	if strings.TrimSpace(queryValue.PolicyKey) == "agent.dialog.v1" {
		conversations, conversationErr := s.listConversationLifecycleCandidates(ctx, tenantID, queryValue)
		if conversationErr != nil {
			return nil, conversationErr
		}
		result = append(result, conversations...)
		if queryValue.Limit > 0 && len(result) >= queryValue.Limit {
			return result[:queryValue.Limit], nil
		}
	}
	for _, item := range kinds {
		builder := query.NewTenantSelectBuilder(s.store.Renderer(), "_agent_runtime_states", tenantID).
			Columns("state_key", "user_id", "role_key", "payload_json", "updated_at").
			Where(query.And(query.Equal("kind", item.kind), query.LessThanOrEqual("updated_at", queryValue.Now.Add(-item.retention).UTC().UnixNano()))).
			OrderBy(query.Ascending("updated_at"), query.Ascending("state_key"))
		statement, args, buildErr := builder.Build()
		if buildErr != nil {
			return nil, buildErr
		}
		rows, queryErr := s.store.Database().QueryContext(ctx, statement, args...)
		if queryErr != nil {
			return nil, queryErr
		}
		for rows.Next() {
			value := agentstate.AgentStateRecord{TenantID: tenantID, Kind: item.kind}
			var payload []byte
			if scanErr := rows.Scan(&value.Key, &value.UserID, &value.RoleKey, &payload, &value.UpdatedAt); scanErr != nil {
				return nil, errorsJoinClose(scanErr, rows)
			}
			value.Payload = payload
			if !agentLifecycleEligible(value.Kind, payload) {
				continue
			}
			result = append(result, agentpersistence.LifecycleCandidate{State: value, ResourceType: "agent.state", ResourceID: value.Kind + ":" + value.Key, UpdatedAt: time.Unix(0, value.UpdatedAt).UTC(), Payload: append(json.RawMessage(nil), payload...)})
			if queryValue.Limit > 0 && len(result) >= queryValue.Limit {
				if closeErr := rows.Close(); closeErr != nil {
					return nil, closeErr
				}
				return result, nil
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return nil, errorsJoinClose(rowsErr, rows)
		}
		if closeErr := rows.Close(); closeErr != nil {
			return nil, closeErr
		}
	}
	return result, nil
}

func (s LifecycleStore) listConversationLifecycleCandidates(ctx context.Context, tenantID string, queryValue agentpersistence.LifecycleQuery) ([]agentpersistence.LifecycleCandidate, error) {
	retention := queryValue.Retention
	if value := queryValue.StatusRetention["archived"]; value > 0 {
		retention = value
	}
	cutoff := queryValue.Now.Add(-retention).UTC().UnixMilli()
	columns := append([]string{"owner_key"}, conversationProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_conversations").Columns(columns...).Where(query.And(query.Equal("authority_tenant_id", tenantID), query.Equal("archived", 1), query.LessThanOrEqual("updated_at", cutoff))).OrderBy(query.Ascending("updated_at"), query.Ascending("conversation_id")).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	type conversationRow struct {
		owner, id         string
		revision, updated int64
		raw               []byte
	}
	scanned := []conversationRow{}
	for rows.Next() {
		var row conversationRow
		conversation, _, scanErr := scanConversationProjection(rows, &row.owner)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		row.id, row.revision, row.updated = conversation.ID, conversation.Revision, conversation.UpdatedAt.UnixMilli()
		row.raw, err = marshalDurableJSON(conversation)
		if err != nil {
			return nil, errorsJoinClose(fmt.Errorf("encode Conversation lifecycle projection %q: %w", conversation.ID, err), rows)
		}
		scanned = append(scanned, row)
	}
	if err := rows.Err(); err != nil {
		return nil, errorsJoinClose(err, rows)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	result := []agentpersistence.LifecycleCandidate{}
	for _, row := range scanned {
		active, activeErr := s.conversationLifecycleActive(ctx, row.owner, row.id)
		if activeErr != nil {
			return nil, activeErr
		}
		if active {
			continue
		}
		payload, payloadErr := s.conversationLifecyclePayload(ctx, row.owner, row.id, row.raw)
		if payloadErr != nil {
			return nil, payloadErr
		}
		result = append(result, agentpersistence.LifecycleCandidate{ResourceType: "agent.conversation", ResourceID: row.id, OwnerKey: row.owner, Revision: row.revision, UpdatedAt: time.UnixMilli(row.updated).UTC(), Payload: payload})
		if queryValue.Limit > 0 && len(result) >= queryValue.Limit {
			break
		}
	}
	return result, rows.Err()
}

func (s LifecycleStore) conversationLifecycleActive(ctx context.Context, owner, id string) (bool, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns("status").Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("owner_key", owner), query.Equal("conversation_id", id))).Build()
	if err != nil {
		return false, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			return false, errorsJoinClose(err, rows)
		}
		switch strings.ToLower(strings.TrimSpace(status)) {
		case "queued", "running", "waiting", "pending", "uncertain":
			return true, rows.Close()
		}
	}
	return false, errorsJoinClose(rows.Err(), rows)
}

func (s LifecycleStore) conversationLifecyclePayload(ctx context.Context, owner, id string, conversation []byte) (json.RawMessage, error) {
	graph := map[string]any{"conversation": json.RawMessage(append([]byte(nil), conversation...))}
	for _, table := range []string{conversationItemTable, agentRunTable, conversationRunStepTable, conversationToolCallTable, interactionTable, conversationTaskTable, conversationForkTable} {
		predicate := query.And(query.Equal("owner_key", owner), query.Equal("conversation_id", id))
		if table == agentRunTable {
			predicate = query.And(agentRunKindPredicate(agentRunKindConversation), predicate)
		}
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).Columns("payload_json").Where(predicate).Build()
		if table == conversationTaskTable {
			statement, args, err = query.NewSelectBuilder(s.store.Renderer(), table).Columns("payload_json").Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("owner_key", owner), query.Equal("source_conversation_id", id))).Build()
		}
		if err != nil {
			return nil, err
		}
		rows, err := s.store.Database().QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, err
		}
		items := []json.RawMessage{}
		for rows.Next() {
			var raw json.RawMessage
			if err := rows.Scan(&raw); err != nil {
				return nil, errorsJoinClose(err, rows)
			}
			items = append(items, append(json.RawMessage(nil), raw...))
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if len(items) > 0 {
			graph[table] = items
		}
	}
	execution, err := (&ConversationStore{store: s.store}).executionRetentionPayloads(ctx, s.store.Database(), owner, id)
	if err != nil {
		return nil, err
	}
	for table, items := range execution {
		graph[table] = items
	}
	plans, err := (&ConversationStore{store: s.store}).conversationTaskPlanPayloadsForSource(ctx, s.store.Database(), owner, id)
	if err != nil {
		return nil, err
	}
	if len(plans) > 0 {
		graph["task_plan_history"] = plans
	}
	return marshalDurableJSON(graph)
}

func agentLifecycleEligible(kind string, payload []byte) bool {
	var value map[string]any
	if unmarshalDurableJSON(payload, &value) != nil {
		return false
	}
	switch kind {
	case "session":
		archived, _ := value["archived"].(bool)
		return archived
	case "proposal":
		status := strings.ToLower(strings.TrimSpace(fmt.Sprint(value["status"])))
		return status != "" && status != "draft" && status != "pending" && status != "open"
	default:
		return false
	}
}

func (s LifecycleStore) DeleteLifecycleCandidate(ctx context.Context, tenantID string, candidate agentpersistence.LifecycleCandidate) (bool, error) {
	if candidate.ResourceType == "agent.conversation" {
		return s.deleteConversationLifecycleCandidate(ctx, tenantID, candidate)
	}
	statement, args, err := query.NewTenantDeleteBuilder(s.store.Renderer(), "_agent_runtime_states", tenantID).
		Where(query.And(query.Equal("kind", candidate.State.Kind), query.Equal("state_key", candidate.State.Key), query.Equal("updated_at", candidate.State.UpdatedAt))).Build()
	if err != nil {
		return false, err
	}
	result, err := s.store.Database().ExecContext(ctx, statement, args...)
	if err != nil {
		return false, err
	}
	rows, err := result.RowsAffected()
	return rows == 1, err
}

func (s LifecycleStore) deleteConversationLifecycleCandidate(ctx context.Context, tenantID string, candidate agentpersistence.LifecycleCandidate) (bool, error) {
	tenantID, err := normalizeTenantID(tenantID)
	if err != nil || candidate.OwnerKey == "" || candidate.ResourceID == "" || candidate.Revision < 1 {
		return false, err
	}
	var deleted bool
	err = (&ConversationStore{store: s.store}).transaction(ctx, func(tx *sql.Tx) error {
		lookup, lookupArgs, buildErr := query.NewSelectBuilder(s.store.Renderer(), "_agent_conversations").Columns("authority_tenant_id").Where(query.And(query.Equal("owner_key", candidate.OwnerKey), query.Equal("conversation_id", candidate.ResourceID), query.Equal("revision", candidate.Revision))).Build()
		if buildErr != nil {
			return buildErr
		}
		var storedTenantID string
		if scanErr := tx.QueryRowContext(ctx, lookup, lookupArgs...).Scan(&storedTenantID); errors.Is(scanErr, sql.ErrNoRows) {
			return nil
		} else if scanErr != nil {
			return scanErr
		}
		if storedTenantID != tenantID {
			return nil
		}
		statement, args, buildErr := query.NewDeleteBuilder(s.store.Renderer(), "_agent_conversations").Where(query.And(query.Equal("owner_key", candidate.OwnerKey), query.Equal("conversation_id", candidate.ResourceID), query.Equal("revision", candidate.Revision))).Build()
		if buildErr != nil {
			return buildErr
		}
		result, execErr := tx.ExecContext(ctx, statement, args...)
		if execErr != nil {
			return execErr
		}
		rows, execErr := result.RowsAffected()
		if execErr != nil || rows != 1 {
			return execErr
		}
		deleted = true
		for _, table := range []string{conversationItemTable, agentRunTable, conversationRunStepTable, conversationStepInputTable, conversationContextParentTable, conversationContextFragmentTable, conversationToolCallTable, conversationStepSourceTable, conversationToolCatalogTable, interactionTable, conversationForkTable} {
			predicate := query.And(query.Equal("owner_key", candidate.OwnerKey), query.Equal("conversation_id", candidate.ResourceID))
			if table == agentRunTable {
				predicate = query.And(agentRunKindPredicate(agentRunKindConversation), predicate)
			}
			statement, args, buildErr = query.NewDeleteBuilder(s.store.Renderer(), table).Where(predicate).Build()
			if buildErr != nil {
				return buildErr
			}
			if _, execErr = tx.ExecContext(ctx, statement, args...); execErr != nil {
				return execErr
			}
		}
		if execErr = (&ConversationStore{store: s.store}).deleteConversationTaskPlansForSource(ctx, tx, candidate.OwnerKey, candidate.ResourceID); execErr != nil {
			return execErr
		}
		statement, args, buildErr = query.NewDeleteBuilder(s.store.Renderer(), conversationTaskTable).Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.Equal("owner_key", candidate.OwnerKey), query.Equal("source_conversation_id", candidate.ResourceID))).Build()
		if buildErr != nil {
			return buildErr
		}
		_, execErr = tx.ExecContext(ctx, statement, args...)
		if execErr != nil {
			return execErr
		}
		_, execErr = (&ConversationStore{store: s.store}).deleteConversationWorkRows(ctx, tx, query.And(
			query.Equal("tenant_id", tenantID),
			query.Equal("root_conversation_id", candidate.ResourceID),
		))
		return execErr
	})
	return deleted, err
}

var _ agentpersistence.AgentLifecycleRepository = LifecycleStore{}
