package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	sharedoperation "github.com/domainry/domainry-foundation/operation"
	lifecyclecontract "github.com/domainry/domainry-lifecycle-sdk/contract"
	lifecyclemodel "github.com/domainry/domainry-lifecycle-sdk/model"
	"github.com/domainry/domainry-orm/query"
)

type SubjectLifecycle struct {
	store     *Store
	runtimeID string
}

const sharedSubjectStepsTable = "_subject_steps"

func NewSubjectLifecycle(store *Store, runtimeID string) SubjectLifecycle {
	return SubjectLifecycle{store: store, runtimeID: strings.TrimSpace(runtimeID)}
}

func (SubjectLifecycle) Owner(context.Context) string { return "agent" }

func (s SubjectLifecycle) authority(tenantID, subjectID string) (agentsdk.ConversationAuthority, error) {
	a := agentsdk.ConversationAuthority{Known: true, RuntimeID: s.runtimeID, TenantID: strings.TrimSpace(tenantID), UserID: strings.TrimSpace(subjectID)}
	if s.store == nil || s.runtimeID == "" || conversationAuthority(a) != nil {
		return agentsdk.ConversationAuthority{}, fmt.Errorf("Agent subject scope is required")
	}
	return a, nil
}

var agentSubjectOwnerTables = []string{
	conversationContractPublicationTable, conversationSourceReleaseTable, conversationAgentMessageTable, conversationPeerLinkTable,
	"_agent_conversation_interactions", conversationRunStepTable,
	conversationStepInputTable, conversationToolCallTable, conversationToolCatalogTable,
	conversationItemTable, agentRunTable, conversationTaskTable, conversationForkTable,
	conversationCapabilityFeedbackTable, conversationImprovementCandidateTable, conversationCapabilityConfigTable,
	conversationMemoryChangeTable, "_agent_user_memories", "_agent_artifact_mutations", "_agent_artifact_versions",
	"_agent_artifacts",
}

func agentSubjectOwnerPredicate(table, owner string) query.Predicate {
	owned := query.Equal("owner_key", owner)
	if table == agentRunTable {
		return query.And(agentRunKindPredicate(agentRunKindConversation), owned)
	}
	if table == conversationSourceReleaseTable {
		return query.Or(owned, query.Equal("producer_key", owner))
	}
	if table == conversationPeerLinkTable {
		return query.Or(
			owned,
			query.And(
				query.In("link_kind", conversationPeerLinkKindParticipant, conversationPeerLinkKindUseGrant),
				query.Equal("peer_key", owner),
			),
		)
	}
	return owned
}

func agentSubjectIndexedTables() map[string][]string {
	return map[string][]string{
		"_agent_conversations": append([]string{"id"}, conversationInsertColumns...),
		conversationDelegationSubjectTable: {
			"owner_key", "delegation_id", "execution_owner_key", "revision", "runtime_id", "tenant_id",
			"source_user_id", "source_role_key", "execution_user_id", "execution_role_key", "created_at",
		},
		conversationStepSourceTable: {"owner_key", "conversation_id", "run_id", "step_no", "source_no", "source_conversation_id", "source_run_id", "before_step"},
		conversationContextFragmentTable: {
			"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no", "message_no", "provider_visible", "fragment_id",
			"fragment_kind", "trust_class", "origin_class", "origin_locator", "origin_locator_digest", "source_revision", "source_digest",
			"scope_digest", "expires_at", "payload_digest", "lineage_digest", "fragment_digest", "fragment_json",
		},
		conversationContextParentTable: {"owner_key", "conversation_id", "run_id", "step_no", "input_revision", "fragment_no", "parent_no", "parent_id", "parent_digest", "parent_trust"},
	}
}

func agentSubjectIndexPredicate(table, owner string) query.Predicate {
	if table != conversationDelegationSubjectTable {
		return query.Equal("owner_key", owner)
	}
	return query.Or(query.Equal("owner_key", owner), query.Equal("execution_owner_key", owner))
}

func (s SubjectLifecycle) PreviewSubject(ctx context.Context, tenantID, subjectID string) (json.RawMessage, error) {
	a, err := s.authority(tenantID, subjectID)
	if err != nil {
		return nil, err
	}
	counts := map[string]int64{}
	for table := range agentSubjectIndexedTables() {
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).Projections(query.Project(query.CountAll())).Where(agentSubjectIndexPredicate(table, conversationOwner(a))).Build()
		if err != nil {
			return nil, err
		}
		var count int64
		if err := s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count); err != nil {
			return nil, err
		}
		counts[table] = count
	}
	for _, table := range agentSubjectOwnerTables {
		statement, args, buildErr := query.NewSelectBuilder(s.store.Renderer(), table).Projections(query.Project(query.CountAll())).Where(agentSubjectOwnerPredicate(table, conversationOwner(a))).Build()
		if buildErr != nil {
			return nil, buildErr
		}
		var count int64
		if err := s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count); err != nil {
			return nil, err
		}
		counts[table] = count
	}
	for key, table := range map[string]string{"runtime_states": "_agent_runtime_states", "interactive_runs": agentRunTable} {
		predicate := query.Equal("user_id", a.UserID)
		if table == agentRunTable {
			predicate = query.And(agentRunKindPredicate(agentRunKindInteractive), predicate)
		}
		statement, args, buildErr := query.NewTenantSelectBuilder(s.store.Renderer(), table, a.TenantID).Projections(query.Project(query.CountAll())).Where(predicate).Build()
		if buildErr != nil {
			return nil, buildErr
		}
		var count int64
		if err := s.store.Database().QueryRowContext(ctx, statement, args...).Scan(&count); err != nil {
			return nil, err
		}
		counts[key] = count
	}
	return marshalDurableJSON(counts)
}

func (s SubjectLifecycle) ExportSubjectForRequest(ctx context.Context, _ string, tenantID, subjectID string) (json.RawMessage, error) {
	a, err := s.authority(tenantID, subjectID)
	if err != nil {
		return nil, err
	}
	export := map[string][]json.RawMessage{}
	for table, columns := range agentSubjectIndexedTables() {
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).Columns(columns...).Where(agentSubjectIndexPredicate(table, conversationOwner(a))).Build()
		if err != nil {
			return nil, err
		}
		rows, err := s.store.Database().QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, err
		}
		items, readErr := subjectIndexRecords(rows, columns)
		readErr = errorsJoinClose(readErr, rows)
		if readErr != nil {
			return nil, readErr
		}
		if len(items) > 0 {
			export[table] = items
		}
	}
	for _, table := range agentSubjectOwnerTables {
		items, readErr := s.payloads(ctx, table, agentSubjectOwnerPredicate(table, conversationOwner(a)))
		if readErr != nil {
			return nil, readErr
		}
		if len(items) > 0 {
			export[table] = items
		}
	}
	for key, table := range map[string]string{"runtime_states": "_agent_runtime_states", "interactive_runs": agentRunTable} {
		predicate := query.And(query.Equal("tenant_id", a.TenantID), query.Equal("user_id", a.UserID))
		if table == agentRunTable {
			predicate = query.And(agentRunKindPredicate(agentRunKindInteractive), predicate)
		}
		items, readErr := s.payloads(ctx, table, predicate)
		if readErr != nil {
			return nil, readErr
		}
		if len(items) > 0 {
			export[key] = items
		}
	}
	return marshalDurableJSON(map[string]any{"records": export})
}

func (s SubjectLifecycle) payloads(ctx context.Context, table string, predicate query.Predicate) ([]json.RawMessage, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), table).Columns("payload_json").Where(predicate).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	items := []json.RawMessage{}
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		items = append(items, append(json.RawMessage(nil), raw...))
	}
	return items, errorsJoinClose(rows.Err(), rows)
}

func (s SubjectLifecycle) EraseSubjectForRequest(ctx context.Context, requestID, tenantID, subjectID string, holds []lifecyclemodel.LegalHold) (json.RawMessage, error) {
	if len(holds) > 0 {
		return nil, fmt.Errorf("Agent subject erasure blocked by legal hold")
	}
	a, err := s.authority(tenantID, subjectID)
	requestID = strings.TrimSpace(requestID)
	if err != nil || requestID == "" || len(requestID) > 96 {
		return nil, fmt.Errorf("Agent subject erasure request is required")
	}
	owner := conversationOwner(a)
	var receipt json.RawMessage
	err = (&ConversationStore{store: s.store}).transaction(ctx, func(tx *sql.Tx) error {
		collaboration := &ConversationStore{store: s.store}
		if err := collaboration.lockConversationTenantCapacity(ctx, tx, a); err != nil {
			return err
		}
		lookup, args, buildErr := query.NewTenantSelectBuilder(s.store.Renderer(), sharedSubjectStepsTable, a.TenantID).
			Columns("payload_json").
			Where(query.And(query.Equal("request_id", requestID), query.Equal("owner", "agent"), query.Equal("operation", "erase"))).Build()
		if buildErr != nil {
			return buildErr
		}
		var stored string
		if scanErr := tx.QueryRowContext(ctx, lookup, args...).Scan(&stored); scanErr == nil {
			var step lifecyclemodel.SubjectExecutionStep
			if unmarshalDurableJSON([]byte(stored), &step) != nil || step.TenantID != a.TenantID || step.RequestID != requestID || step.Owner != "agent" || step.Operation != "erase" || !json.Valid(step.Payload) {
				return fmt.Errorf("Agent shared subject execution step is invalid")
			}
			receipt = append(json.RawMessage(nil), step.Payload...)
			return nil
		} else if !errors.Is(scanErr, sql.ErrNoRows) {
			return scanErr
		}
		changed := map[string]int64{}
		conversationIDs, err := s.subjectConversationIDs(ctx, tx, owner)
		if err != nil {
			return err
		}
		if err := collaboration.eraseSubjectCollaboration(ctx, tx, a, changed); err != nil {
			return err
		}
		for table := range agentSubjectIndexedTables() {
			statement, args, err := query.NewDeleteBuilder(s.store.Renderer(), table).Where(agentSubjectIndexPredicate(table, owner)).Build()
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, statement, args...)
			if err != nil {
				return err
			}
			changed[table], err = result.RowsAffected()
			if err != nil {
				return fmt.Errorf("read %s subject-erasure row count: %w", table, err)
			}
		}
		if len(conversationIDs) > 0 {
			values := make([]any, len(conversationIDs))
			for index, id := range conversationIDs {
				values[index] = id
			}
			counts, deleteErr := (&ConversationStore{store: s.store}).deleteConversationWorkRows(ctx, tx, query.And(
				query.Equal("tenant_id", a.TenantID),
				query.In("root_conversation_id", values...),
			))
			if deleteErr != nil {
				return deleteErr
			}
			for table, count := range counts {
				changed[table] = count
			}
		}
		for _, table := range agentSubjectOwnerTables {
			statement, deleteArgs, deleteErr := query.NewDeleteBuilder(s.store.Renderer(), table).Where(agentSubjectOwnerPredicate(table, owner)).Build()
			if deleteErr != nil {
				return deleteErr
			}
			result, deleteErr := tx.ExecContext(ctx, statement, deleteArgs...)
			if deleteErr != nil {
				return deleteErr
			}
			changed[table], err = result.RowsAffected()
			if err != nil {
				return fmt.Errorf("read %s subject-owner row count: %w", table, err)
			}
		}
		for key, table := range map[string]string{"runtime_states": "_agent_runtime_states", "interactive_runs": agentRunTable} {
			predicate := query.Equal("user_id", a.UserID)
			if table == agentRunTable {
				predicate = query.And(agentRunKindPredicate(agentRunKindInteractive), predicate)
			}
			statement, deleteArgs, deleteErr := query.NewTenantDeleteBuilder(s.store.Renderer(), table, a.TenantID).Where(predicate).Build()
			if deleteErr != nil {
				return deleteErr
			}
			result, deleteErr := tx.ExecContext(ctx, statement, deleteArgs...)
			if deleteErr != nil {
				return deleteErr
			}
			changed[key], err = result.RowsAffected()
			if err != nil {
				return fmt.Errorf("read %s subject-runtime row count: %w", key, err)
			}
		}
		changed["operation_receipts"], err = s.store.operations.DeleteRecords(sharedoperation.WithExecutor(ctx, tx), sharedoperation.RecordFilter{TenantID: a.TenantID, Owner: "agent", RequestedBy: a.UserID})
		if err != nil {
			return err
		}
		completedAt := time.Now().UTC()
		receipt, err = marshalDurableJSON(map[string]any{"request_id": requestID, "changed": changed, "completed_at": completedAt})
		if err != nil {
			return fmt.Errorf("encode subject erasure receipt: %w", err)
		}
		step, marshalErr := marshalDurableJSON(lifecyclemodel.SubjectExecutionStep{TenantID: a.TenantID, RequestID: requestID, Owner: "agent", Operation: "erase", Payload: append(json.RawMessage(nil), receipt...), CompletedAt: completedAt})
		if marshalErr != nil {
			return marshalErr
		}
		statement, insertArgs, buildErr := query.NewTenantInsertBuilder(s.store.Renderer(), sharedSubjectStepsTable, a.TenantID).
			Columns("request_id", "owner", "operation", "payload_json", "completed_at").
			Values(requestID, "agent", "erase", string(step), completedAt.UnixMilli()).Build()
		if buildErr != nil {
			return buildErr
		}
		_, buildErr = tx.ExecContext(ctx, statement, insertArgs...)
		return buildErr
	})
	return receipt, err
}

func (s SubjectLifecycle) subjectConversationIDs(ctx context.Context, tx *sql.Tx, owner string) ([]string, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), "_agent_conversations").Columns("conversation_id").Where(query.Equal("owner_key", owner)).Build()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		ids = append(ids, id)
	}
	return ids, errorsJoinClose(rows.Err(), rows)
}

var _ lifecyclecontract.SubjectExecutionHandler = SubjectLifecycle{}
