package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const lifecycleCandidateBatchSize = dataaccess.LifecycleBatchLimit

type lifecycleConversationKey struct {
	owner string
	id    string
}

type lifecycleConversationRow struct {
	key               lifecycleConversationKey
	revision, updated int64
	raw               []byte
}

func buildConversationLifecycleCandidateQuery(renderer query.Renderer, tenantID string, queryValue agentpersistence.LifecycleQuery) (string, []any, error) {
	retention := queryValue.Retention
	if value := queryValue.StatusRetention["archived"]; value > 0 {
		retention = value
	}
	active := query.NewSelectBuilder(renderer, agentRunTable).Alias("lifecycle_active_run").
		Projections(query.Project(query.QualifiedColumn("lifecycle_active_run", "run_id"))).
		Where(query.And(
			agentRunKindPredicate(agentRunKindConversation),
			query.EqualExpressions(query.QualifiedColumn("lifecycle_active_run", "owner_key"), query.TableColumn("_agent_conversations", "owner_key")),
			query.EqualExpressions(query.QualifiedColumn("lifecycle_active_run", "conversation_id"), query.TableColumn("_agent_conversations", "conversation_id")),
			query.Or(
				query.Equal("status", "queued"), query.Equal("status", "running"), query.Equal("status", "waiting"),
				query.Equal("status", "waiting_user"), query.Equal("status", "waiting_confirmation"),
				query.Equal("status", "needs_reconciliation"), query.Equal("status", "pending"), query.Equal("status", "uncertain"),
			),
		))
	columns := append([]string{"owner_key"}, conversationProjectionColumns...)
	builder := query.NewSelectBuilder(renderer, "_agent_conversations").Columns(columns...).
		Where(query.And(
			query.Equal("authority_tenant_id", tenantID), query.Equal("archived", 1),
			query.LessThanOrEqual("updated_at", queryValue.Now.Add(-retention).UTC().UnixMilli()),
			query.NotExistsSubquery(active),
		)).OrderBy(query.Ascending("updated_at"), query.Ascending("conversation_id"))
	if queryValue.Limit > 0 {
		builder.Limit(queryValue.Limit)
	}
	return builder.Build()
}

func (s LifecycleStore) listConversationLifecycleCandidates(ctx context.Context, tenantID string, queryValue agentpersistence.LifecycleQuery) ([]agentpersistence.LifecycleCandidate, error) {
	statement, args, err := buildConversationLifecycleCandidateQuery(s.store.Renderer(), tenantID, queryValue)
	if err != nil {
		return nil, fmt.Errorf("build Conversation lifecycle candidate batch: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("query Conversation lifecycle candidate batch: %w", err)
	}
	scanned := make([]lifecycleConversationRow, 0, max(0, queryValue.Limit))
	for rows.Next() {
		var row lifecycleConversationRow
		conversation, _, scanErr := scanConversationProjection(rows, &row.key.owner)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation lifecycle candidate: %w", scanErr), rows)
		}
		row.key.id, row.revision, row.updated = conversation.ID, conversation.Revision, conversation.UpdatedAt.UnixMilli()
		row.raw, err = marshalDurableJSON(conversation)
		if err != nil {
			return nil, errorsJoinClose(fmt.Errorf("encode Conversation lifecycle projection %q: %w", conversation.ID, err), rows)
		}
		scanned = append(scanned, row)
	}
	if err = errorsJoinClose(rows.Err(), rows); err != nil {
		return nil, fmt.Errorf("read Conversation lifecycle candidate batch: %w", err)
	}
	result := make([]agentpersistence.LifecycleCandidate, 0, len(scanned))
	for start := 0; start < len(scanned); start += lifecycleCandidateBatchSize {
		end := min(start+lifecycleCandidateBatchSize, len(scanned))
		payloads, loadErr := s.conversationLifecyclePayloads(ctx, scanned[start:end])
		if loadErr != nil {
			return nil, loadErr
		}
		for index, row := range scanned[start:end] {
			result = append(result, agentpersistence.LifecycleCandidate{
				ResourceType: "agent.conversation", ResourceID: row.key.id, OwnerKey: row.key.owner,
				Revision: row.revision, UpdatedAt: time.UnixMilli(row.updated).UTC(), Payload: payloads[index],
			})
		}
	}
	return result, nil
}

func lifecycleConversationPredicate(rows []lifecycleConversationRow, idColumn string) query.Predicate {
	predicates := make([]query.Predicate, len(rows))
	for index, row := range rows {
		predicates[index] = query.And(query.Equal("owner_key", row.key.owner), query.Equal(idColumn, row.key.id))
	}
	return query.Or(predicates...)
}

func lifecycleConversationKeysPredicate(keys []lifecycleConversationKey, idColumn string) query.Predicate {
	predicates := make([]query.Predicate, len(keys))
	for index, key := range keys {
		predicates[index] = query.And(query.Equal("owner_key", key.owner), query.Equal(idColumn, key.id))
	}
	return query.Or(predicates...)
}

func lifecycleConversationRowsQualifiedPredicate(rows []lifecycleConversationRow, qualifier, idColumn string) query.Predicate {
	predicates := make([]query.Predicate, len(rows))
	for index, row := range rows {
		predicates[index] = query.And(
			query.EqualValue(query.QualifiedColumn(qualifier, "owner_key"), row.key.owner),
			query.EqualValue(query.QualifiedColumn(qualifier, idColumn), row.key.id),
		)
	}
	return query.Or(predicates...)
}

func lifecycleConversationKeysQualifiedPredicate(keys []lifecycleConversationKey, qualifier, idColumn string) query.Predicate {
	predicates := make([]query.Predicate, len(keys))
	for index, key := range keys {
		predicates[index] = query.And(
			query.EqualValue(query.QualifiedColumn(qualifier, "owner_key"), key.owner),
			query.EqualValue(query.QualifiedColumn(qualifier, idColumn), key.id),
		)
	}
	return query.Or(predicates...)
}

func buildConversationLifecycleTaskPlanDelete(renderer query.Renderer, eligible []lifecycleConversationKey) (string, []any, error) {
	taskPlanSource := query.NewSelectBuilder(renderer, conversationTaskTable).Alias("lifecycle_task").
		Projections(query.Project(query.QualifiedColumn("lifecycle_task", "task_id"))).
		Where(query.And(
			query.EqualValue(query.QualifiedColumn("lifecycle_task", "record_kind"), conversationTaskKindTask),
			query.EqualExpressions(query.QualifiedColumn("lifecycle_task", "owner_key"), query.TableColumn(conversationItemTable, "owner_key")),
			query.EqualExpressions(query.QualifiedColumn("lifecycle_task", "task_id"), query.TableColumn(conversationItemTable, "subject_id")),
			lifecycleConversationKeysQualifiedPredicate(eligible, "lifecycle_task", "source_conversation_id"),
		))
	return query.NewDeleteBuilder(renderer, conversationItemTable).
		Where(query.And(query.Equal("item_kind", conversationItemTaskPlan), query.ExistsSubquery(taskPlanSource))).Build()
}

func (s LifecycleStore) conversationLifecyclePayloads(ctx context.Context, rows []lifecycleConversationRow) ([]json.RawMessage, error) {
	graphs := make(map[lifecycleConversationKey]map[string]any, len(rows))
	for _, row := range rows {
		graphs[row.key] = map[string]any{"conversation": json.RawMessage(append([]byte(nil), row.raw...))}
	}
	if err := s.loadConversationLifecycleDirectPayloads(ctx, rows, graphs); err != nil {
		return nil, err
	}
	if err := s.loadConversationLifecycleExecutionPayloads(ctx, rows, graphs); err != nil {
		return nil, err
	}
	if err := s.loadConversationLifecycleTaskPlans(ctx, rows, graphs); err != nil {
		return nil, err
	}
	out := make([]json.RawMessage, len(rows))
	for index, row := range rows {
		raw, err := marshalDurableJSON(graphs[row.key])
		if err != nil {
			return nil, fmt.Errorf("encode Conversation lifecycle graph %q: %w", row.key.id, err)
		}
		out[index] = raw
	}
	return out, nil
}

func (s LifecycleStore) loadConversationLifecycleDirectPayloads(ctx context.Context, candidates []lifecycleConversationRow, graphs map[lifecycleConversationKey]map[string]any) error {
	for _, spec := range []struct {
		table, idColumn string
		predicate       query.Predicate
	}{
		{conversationItemTable, "conversation_id", nil},
		{agentRunTable, "conversation_id", agentRunKindPredicate(agentRunKindConversation)},
		{conversationRunStepTable, "conversation_id", nil},
		{conversationToolCallTable, "conversation_id", nil},
		{interactionTable, "conversation_id", nil},
		{conversationTaskTable, "source_conversation_id", conversationTaskKindPredicate(conversationTaskKindTask)},
		{conversationForkTable, "conversation_id", nil},
	} {
		predicate := lifecycleConversationPredicate(candidates, spec.idColumn)
		if spec.predicate != nil {
			predicate = query.And(spec.predicate, predicate)
		}
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), spec.table).
			Columns("owner_key", spec.idColumn, "payload_json").Where(predicate).Build()
		if err != nil {
			return fmt.Errorf("build Conversation lifecycle %s payload batch: %w", spec.table, err)
		}
		rows, err := s.store.Database().QueryContext(ctx, statement, args...)
		if err != nil {
			return fmt.Errorf("query Conversation lifecycle %s payload batch: %w", spec.table, err)
		}
		for rows.Next() {
			var owner, conversationID string
			var raw []byte
			if err = rows.Scan(&owner, &conversationID, &raw); err != nil {
				return errorsJoinClose(fmt.Errorf("scan Conversation lifecycle %s payload: %w", spec.table, err), rows)
			}
			key := lifecycleConversationKey{owner: owner, id: conversationID}
			graph := graphs[key]
			if graph == nil {
				return errorsJoinClose(fmt.Errorf("Conversation lifecycle %s payload returned unknown scope %s/%s", spec.table, owner, conversationID), rows)
			}
			items, _ := graph[spec.table].([]json.RawMessage)
			graph[spec.table] = append(items, append(json.RawMessage(nil), raw...))
		}
		if err = errorsJoinClose(rows.Err(), rows); err != nil {
			return fmt.Errorf("read Conversation lifecycle %s payload batch: %w", spec.table, err)
		}
	}
	return nil
}

func (s LifecycleStore) loadConversationLifecycleExecutionPayloads(ctx context.Context, candidates []lifecycleConversationRow, graphs map[lifecycleConversationKey]map[string]any) error {
	for _, spec := range []struct {
		table   string
		columns []string
	}{
		{conversationStepInputTable, []string{"run_id", "step_no", "tools_hash", "payload_json", "source_context_json"}},
		{conversationContextFragmentTable, []string{"run_id", "step_no", "input_revision", "fragment_no", "message_no", "provider_visible", "fragment_id", "fragment_kind", "trust_class", "origin_class", "origin_locator", "origin_locator_digest", "source_revision", "source_digest", "scope_digest", "expires_at", "payload_digest", "lineage_digest", "fragment_digest", "fragment_json"}},
		{conversationContextParentTable, []string{"run_id", "step_no", "input_revision", "fragment_no", "parent_no", "parent_id", "parent_digest", "parent_trust"}},
		{conversationToolCatalogTable, []string{"catalog_hash", "payload_json"}},
		{conversationStepSourceTable, []string{"run_id", "step_no", "source_no", "source_conversation_id", "source_run_id", "before_step"}},
	} {
		columns := append([]string{"owner_key", "conversation_id"}, spec.columns...)
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), spec.table).Columns(columns...).
			Where(lifecycleConversationPredicate(candidates, "conversation_id")).Build()
		if err != nil {
			return fmt.Errorf("build Conversation lifecycle %s retention batch: %w", spec.table, err)
		}
		rows, err := s.store.Database().QueryContext(ctx, statement, args...)
		if err != nil {
			return fmt.Errorf("query Conversation lifecycle %s retention batch: %w", spec.table, err)
		}
		for rows.Next() {
			values := make([]any, len(columns))
			targets := make([]any, len(values))
			for index := range values {
				targets[index] = &values[index]
			}
			if err = rows.Scan(targets...); err != nil {
				return errorsJoinClose(fmt.Errorf("scan Conversation lifecycle %s retention payload: %w", spec.table, err), rows)
			}
			owner, ownerOK := lifecycleTextValue(values[0])
			conversationID, conversationOK := lifecycleTextValue(values[1])
			if !ownerOK || !conversationOK {
				return errorsJoinClose(fmt.Errorf("Conversation lifecycle %s retention identity is invalid", spec.table), rows)
			}
			graph := graphs[lifecycleConversationKey{owner: owner, id: conversationID}]
			if graph == nil {
				return errorsJoinClose(fmt.Errorf("Conversation lifecycle %s retention returned unknown scope %s/%s", spec.table, owner, conversationID), rows)
			}
			item := make(map[string]any, len(spec.columns))
			for index, column := range spec.columns {
				value := values[index+2]
				if column == "payload_json" || column == "source_context_json" || column == "fragment_json" {
					text, ok := lifecycleTextValue(value)
					if !ok {
						return errorsJoinClose(fmt.Errorf("Conversation lifecycle %s column %s is not JSON text", spec.table, column), rows)
					}
					value = json.RawMessage(text)
				}
				item[column] = value
			}
			items, _ := graph[spec.table].([]map[string]any)
			graph[spec.table] = append(items, item)
		}
		if err = errorsJoinClose(rows.Err(), rows); err != nil {
			return fmt.Errorf("read Conversation lifecycle %s retention batch: %w", spec.table, err)
		}
	}
	return nil
}

func lifecycleTextValue(value any) (string, bool) {
	switch typed := value.(type) {
	case string:
		return typed, true
	case []byte:
		return string(typed), true
	default:
		return "", false
	}
}

func (s LifecycleStore) loadConversationLifecycleTaskPlans(ctx context.Context, candidates []lifecycleConversationRow, graphs map[lifecycleConversationKey]map[string]any) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Alias("lifecycle_plan").
		Projections(
			query.Project(query.QualifiedColumn("lifecycle_task", "owner_key")),
			query.Project(query.QualifiedColumn("lifecycle_task", "source_conversation_id")),
			query.Project(query.QualifiedColumn("lifecycle_plan", "conversation_id")),
			query.Project(query.QualifiedColumn("lifecycle_plan", "payload_json")),
		).
		Join(query.InnerJoin(conversationTaskTable, "lifecycle_task", query.And(
			query.EqualExpressions(query.QualifiedColumn("lifecycle_task", "owner_key"), query.QualifiedColumn("lifecycle_plan", "owner_key")),
			query.EqualExpressions(query.QualifiedColumn("lifecycle_task", "task_id"), query.QualifiedColumn("lifecycle_plan", "subject_id")),
		))).
		Where(query.And(
			query.EqualValue(query.QualifiedColumn("lifecycle_plan", "item_kind"), conversationItemTaskPlan),
			query.EqualValue(query.QualifiedColumn("lifecycle_task", "record_kind"), conversationTaskKindTask),
			lifecycleConversationRowsQualifiedPredicate(candidates, "lifecycle_task", "source_conversation_id"),
		)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation lifecycle task plan batch: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Conversation lifecycle task plan batch: %w", err)
	}
	for rows.Next() {
		var owner, sourceConversationID, itemConversationID string
		var raw []byte
		if err = rows.Scan(&owner, &sourceConversationID, &itemConversationID, &raw); err != nil {
			return errorsJoinClose(fmt.Errorf("scan Conversation lifecycle task plan: %w", err), rows)
		}
		source := lifecycleConversationKey{owner: owner, id: sourceConversationID}
		if itemConversationID == source.id {
			continue
		}
		graph := graphs[source]
		if graph == nil {
			return errorsJoinClose(fmt.Errorf("Conversation lifecycle task plan returned unknown source %s/%s", owner, sourceConversationID), rows)
		}
		plans, _ := graph["task_plan_history"].([]json.RawMessage)
		graph["task_plan_history"] = append(plans, append(json.RawMessage(nil), raw...))
	}
	return errorsJoinClose(rows.Err(), rows)
}

func (s LifecycleStore) DeleteLifecycleCandidates(ctx context.Context, tenantID string, candidates []dataaccess.LifecycleDeleteCandidate) (int, error) {
	if len(candidates) == 0 {
		return 0, nil
	}
	if len(candidates) > lifecycleCandidateBatchSize {
		return 0, fmt.Errorf("Agent lifecycle delete batch has %d candidates; maximum is %d", len(candidates), lifecycleCandidateBatchSize)
	}
	tenantID, err := normalizeTenantID(tenantID)
	if err != nil {
		return 0, fmt.Errorf("normalize Agent lifecycle tenant: %w", err)
	}
	states, conversations, err := normalizeLifecycleDeleteCandidates(candidates)
	if err != nil {
		return 0, err
	}
	deleted := 0
	conversationStore := &ConversationStore{store: s.store}
	err = conversationStore.transaction(ctx, func(tx *sql.Tx) error {
		deleted = 0
		stateCount, deleteErr := s.deleteLifecycleStateCandidates(ctx, tx, tenantID, states)
		if deleteErr != nil {
			return deleteErr
		}
		conversationCount, deleteErr := s.deleteConversationLifecycleCandidates(ctx, tx, tenantID, conversations)
		if deleteErr != nil {
			return deleteErr
		}
		deleted = stateCount + conversationCount
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("delete Agent lifecycle candidate batch: %w", err)
	}
	return deleted, nil
}

func normalizeLifecycleDeleteCandidates(candidates []dataaccess.LifecycleDeleteCandidate) ([]dataaccess.LifecycleDeleteCandidate, []dataaccess.LifecycleDeleteCandidate, error) {
	states := make([]dataaccess.LifecycleDeleteCandidate, 0, len(candidates))
	conversations := make([]dataaccess.LifecycleDeleteCandidate, 0, len(candidates))
	seen := make(map[string]struct{}, len(candidates))
	for index, candidate := range candidates {
		switch candidate.ResourceType {
		case "agent.state":
			if strings.TrimSpace(candidate.ResourceID) == "" || strings.TrimSpace(candidate.StateKind) == "" || strings.TrimSpace(candidate.StateKey) == "" || candidate.StateUpdatedAt == 0 {
				return nil, nil, fmt.Errorf("Agent lifecycle state candidate %d is invalid", index)
			}
			key := fmt.Sprintf("state\x00%s\x00%s\x00%d", candidate.StateKind, candidate.StateKey, candidate.StateUpdatedAt)
			if _, found := seen[key]; !found {
				seen[key] = struct{}{}
				states = append(states, candidate)
			}
		case "agent.conversation":
			if strings.TrimSpace(candidate.OwnerKey) == "" || strings.TrimSpace(candidate.ResourceID) == "" || candidate.Revision < 1 {
				return nil, nil, fmt.Errorf("Agent lifecycle Conversation candidate %d is invalid", index)
			}
			key := fmt.Sprintf("conversation\x00%s\x00%s\x00%d", candidate.OwnerKey, candidate.ResourceID, candidate.Revision)
			if _, found := seen[key]; !found {
				seen[key] = struct{}{}
				conversations = append(conversations, candidate)
			}
		default:
			return nil, nil, fmt.Errorf("Agent lifecycle candidate %d has unsupported resource type %q", index, candidate.ResourceType)
		}
	}
	return states, conversations, nil
}

func (s LifecycleStore) deleteLifecycleStateCandidates(ctx context.Context, tx *sql.Tx, tenantID string, candidates []dataaccess.LifecycleDeleteCandidate) (int, error) {
	if len(candidates) == 0 {
		return 0, nil
	}
	predicates := make([]query.Predicate, len(candidates))
	for index, candidate := range candidates {
		predicates[index] = query.And(
			query.Equal("kind", candidate.StateKind), query.Equal("state_key", candidate.StateKey),
			query.Equal("updated_at", candidate.StateUpdatedAt),
		)
	}
	statement, args, err := query.NewTenantDeleteBuilder(s.store.Renderer(), "_agent_runtime_states", tenantID).Where(query.Or(predicates...)).Build()
	if err != nil {
		return 0, fmt.Errorf("build Agent lifecycle state delete batch: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return 0, fmt.Errorf("execute Agent lifecycle state delete batch: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read Agent lifecycle state delete count: %w", err)
	}
	return int(count), nil
}

func lifecycleConversationRevisionPredicate(candidates []dataaccess.LifecycleDeleteCandidate) query.Predicate {
	predicates := make([]query.Predicate, len(candidates))
	for index, candidate := range candidates {
		predicates[index] = query.And(
			query.Equal("owner_key", candidate.OwnerKey), query.Equal("conversation_id", candidate.ResourceID),
			query.Equal("revision", candidate.Revision),
		)
	}
	return query.Or(predicates...)
}

func (s LifecycleStore) deleteConversationLifecycleCandidates(ctx context.Context, tx *sql.Tx, tenantID string, candidates []dataaccess.LifecycleDeleteCandidate) (int, error) {
	if len(candidates) == 0 {
		return 0, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_conversations").Columns("owner_key", "conversation_id").
		Where(query.And(query.Equal("authority_tenant_id", tenantID), lifecycleConversationRevisionPredicate(candidates))).Build()
	if err != nil {
		return 0, fmt.Errorf("build Conversation lifecycle delete selection: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return 0, fmt.Errorf("query Conversation lifecycle delete selection: %w", err)
	}
	eligible := make([]lifecycleConversationKey, 0, len(candidates))
	for rows.Next() {
		var key lifecycleConversationKey
		if err = rows.Scan(&key.owner, &key.id); err != nil {
			return 0, errorsJoinClose(fmt.Errorf("scan Conversation lifecycle delete selection: %w", err), rows)
		}
		eligible = append(eligible, key)
	}
	if err = errorsJoinClose(rows.Err(), rows); err != nil {
		return 0, fmt.Errorf("read Conversation lifecycle delete selection: %w", err)
	}
	if len(eligible) == 0 {
		return 0, nil
	}
	statement, args, err = query.NewDeleteBuilder(s.store.Renderer(), "_agent_conversations").
		Where(query.And(query.Equal("authority_tenant_id", tenantID), lifecycleConversationRevisionPredicate(candidates))).Build()
	if err != nil {
		return 0, fmt.Errorf("build Conversation lifecycle parent delete batch: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return 0, fmt.Errorf("execute Conversation lifecycle parent delete batch: %w", err)
	}
	parentCount, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read Conversation lifecycle parent delete count: %w", err)
	}
	if parentCount != int64(len(eligible)) {
		return 0, fmt.Errorf("Conversation lifecycle parent delete changed %d rows after selecting %d candidates", parentCount, len(eligible))
	}
	pairPredicate := lifecycleConversationKeysPredicate(eligible, "conversation_id")
	for _, table := range []string{
		conversationItemTable, agentRunTable, conversationRunStepTable, conversationStepInputTable,
		conversationContextParentTable, conversationContextFragmentTable, conversationToolCallTable,
		conversationStepSourceTable, conversationToolCatalogTable, interactionTable, conversationForkTable,
	} {
		predicate := pairPredicate
		if table == agentRunTable {
			predicate = query.And(agentRunKindPredicate(agentRunKindConversation), predicate)
		}
		statement, args, err = query.NewDeleteBuilder(s.store.Renderer(), table).Where(predicate).Build()
		if err != nil {
			return 0, fmt.Errorf("build Conversation lifecycle %s delete batch: %w", table, err)
		}
		if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
			return 0, fmt.Errorf("execute Conversation lifecycle %s delete batch: %w", table, err)
		}
	}
	statement, args, err = buildConversationLifecycleTaskPlanDelete(s.store.Renderer(), eligible)
	if err != nil {
		return 0, fmt.Errorf("build Conversation lifecycle task plan delete batch: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return 0, fmt.Errorf("execute Conversation lifecycle task plan delete batch: %w", err)
	}
	statement, args, err = query.NewDeleteBuilder(s.store.Renderer(), conversationTaskTable).
		Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), lifecycleConversationKeysPredicate(eligible, "source_conversation_id"))).Build()
	if err != nil {
		return 0, fmt.Errorf("build Conversation lifecycle task delete batch: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return 0, fmt.Errorf("execute Conversation lifecycle task delete batch: %w", err)
	}
	conversationIDs := make([]any, 0, len(eligible))
	seenIDs := map[string]struct{}{}
	for _, key := range eligible {
		if _, found := seenIDs[key.id]; !found {
			seenIDs[key.id] = struct{}{}
			conversationIDs = append(conversationIDs, key.id)
		}
	}
	if _, err = (&ConversationStore{store: s.store}).deleteConversationWorkRows(ctx, tx, query.And(
		query.Equal("tenant_id", tenantID), query.In("root_conversation_id", conversationIDs...),
	)); err != nil {
		return 0, fmt.Errorf("delete Conversation lifecycle work ledger batch: %w", err)
	}
	return len(eligible), nil
}
