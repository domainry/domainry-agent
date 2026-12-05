package agent

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func (s *ConversationStore) ConversationAgentAncestors(ctx context.Context, conversationID string, a agentsdk.ConversationAuthority) ([]string, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	ancestors := map[string]bool{}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		_, err := s.conversationDelegationRoot(ctx, tx, conversationID, "", a, ancestors)
		return err
	})
	if err != nil {
		return nil, err
	}
	out := []string{}
	for id := range ancestors {
		if id != "" {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out, nil
}

var _ persistence.ConversationAgentAncestryRepository = (*ConversationStore)(nil)

func visibleConversationAgentPredicate(column, owner string, visible map[string]bool, defaultValues ...string) query.Predicate {
	defaults := make([]any, len(defaultValues))
	for index := range defaultValues {
		defaults[index] = defaultValues[index]
	}
	predicates := []query.Predicate{query.And(query.In(column, defaults...), query.Equal("owner_key", owner))}
	ids := make([]string, 0, len(visible))
	for id := range visible {
		if id != "default" {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	if len(ids) > 0 {
		values := make([]any, len(ids))
		for index := range ids {
			values[index] = ids[index]
		}
		predicates = append(predicates, query.In(column, values...))
	}
	return query.Or(predicates...)
}

type conversationAgentCoordinationProjection struct {
	status               string
	createdAt, updatedAt int64
}

func (s *ConversationStore) conversationAgentCoordinations(ctx context.Context, tx *sql.Tx, ids map[string]struct{}, a agentsdk.ConversationAuthority) (map[string]conversationAgentCoordinationProjection, error) {
	out := make(map[string]conversationAgentCoordinationProjection, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	values := orderedAdmissionValues(ids)
	owner := conversationOwner(a)
	sourceOwners := make(map[string]string, len(ids))
	for id := range ids {
		sourceOwners[id] = owner
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationDelegationSubjectTable).
		Columns("delegation_id", "owner_key", "execution_owner_key").
		Where(query.And(query.In("delegation_id", values...), query.Or(query.Equal("owner_key", owner), query.Equal("execution_owner_key", owner)))).Build()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, sourceOwner, executionOwner string
		if err = rows.Scan(&id, &sourceOwner, &executionOwner); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if _, requested := ids[id]; !requested || sourceOwner == "" || sourceOwner != owner && executionOwner != owner {
			return nil, errorsJoinClose(conversationError("forbidden", "execution_subject_mismatch"), rows)
		}
		sourceOwners[id] = sourceOwner
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Agent coordination subjects: %w", err)
	}

	scopes := make([]query.Predicate, 0, len(sourceOwners))
	orderedIDs := make([]string, 0, len(sourceOwners))
	for id := range sourceOwners {
		orderedIDs = append(orderedIDs, id)
	}
	sort.Strings(orderedIDs)
	for _, id := range orderedIDs {
		scopes = append(scopes, query.And(query.Equal("owner_key", sourceOwners[id]), query.Equal("link_id", id)))
	}
	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
		Columns("link_id", "status", "created_at", "updated_at").
		Where(query.And(query.Equal("link_kind", conversationPeerLinkKindDelegation), query.Equal("peer_key", ""), query.Or(scopes...))).Build()
	if err != nil {
		return nil, err
	}
	rows, err = tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		var projection conversationAgentCoordinationProjection
		if err = rows.Scan(&id, &projection.status, &projection.createdAt, &projection.updatedAt); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if _, duplicate := out[id]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_projection_conflict"), rows)
		}
		out[id] = projection
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Agent coordination projections: %w", err)
	}
	for id := range ids {
		if _, found := out[id]; !found {
			return nil, conversationError("not_found", "delegation_not_found")
		}
	}
	return out, nil
}

func (s *ConversationStore) ConversationAgentObservations(ctx context.Context, a agentsdk.ConversationAuthority) (persistence.ConversationAgentObservations, error) {
	out := persistence.ConversationAgentObservations{Load: map[string]persistence.ConversationAgentLoad{}, HistoryComplete: true}
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		out = persistence.ConversationAgentObservations{Load: map[string]persistence.ConversationAgentLoad{}, HistoryComplete: true}
		owner := query.Equal("owner_key", conversationOwner(a))
		visible, err := s.visibleConversationAgentIDs(ctx, tx, a)
		if err != nil {
			return err
		}
		runTenant := query.Or(owner, query.And(query.Equal("runtime_id", a.RuntimeID), query.Equal("tenant_id", conversationRunTenantKey(a))))
		taskTenant := query.Or(owner, query.And(query.Equal("runtime_id", a.RuntimeID), query.Equal("tenant_key", conversationRunTenantKey(a))))
		// Aggregate visible Agent load across tenant users, without exposing
		// their task identities. Queued tasks and their runs are mutually
		// exclusive in the launch transaction; default stays caller-scoped.
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns("conversation_agent_id", "status", "lease_expires_at").Where(query.And(
			agentRunKindPredicate(agentRunKindConversation), runTenant,
			visibleConversationAgentPredicate("conversation_agent_id", conversationOwner(a), visible, "default"),
			query.Or(query.Equal("status", "queued"), query.Equal("status", "running"), query.Equal("status", "waiting_user"), query.Equal("status", "waiting_confirmation"), query.Equal("status", "needs_reconciliation")),
		)).Build()
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		now := time.Now().UnixMilli()
		for rows.Next() {
			var id, status string
			var expires int64
			if err = rows.Scan(&id, &status, &expires); err != nil {
				return errorsJoinClose(err, rows)
			}
			load := out.Load[id]
			if status == "waiting_user" || status == "waiting_confirmation" || status == "needs_reconciliation" {
				load.Waiting++
			} else if status == "running" && expires > now {
				load.Running++
			} else {
				load.Queued++
			}
			out.Load[id] = load
		}
		if err = closeConversationRows(rows); err != nil {
			return fmt.Errorf("finish Conversation Agent active Run projections: %w", err)
		}
		q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns("agent_id").Where(query.And(
			conversationTaskKindPredicate(conversationTaskKindTask), taskTenant,
			visibleConversationAgentPredicate("agent_id", conversationOwner(a), visible, "", "default"), query.Equal("status", "queued"),
		)).Build()
		if err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				return errorsJoinClose(err, rows)
			}
			if id == "" {
				id = "default"
			}
			load := out.Load[id]
			load.Queued++
			out.Load[id] = load
		}
		if err = closeConversationRows(rows); err != nil {
			return fmt.Errorf("finish Conversation Agent queued Task projections: %w", err)
		}
		// Recent history is explicitly sampled; it is not a lifetime success rate.
		q, args, err = query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(conversationRunColumns...).Where(query.And(agentRunKindPredicate(agentRunKindConversation), owner, query.Or(query.Equal("status", "completed"), query.Equal("status", "failed"), query.Equal("status", "cancelled")))).OrderBy(query.Descending("created_at"), query.Descending("run_id")).Limit(201).Build()
		if err != nil {
			return err
		}
		rows, err = tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		var history []agentsdk.ConversationRun
		for rows.Next() {
			if len(history) == 200 {
				out.HistoryComplete = false
				break
			}
			row, scanErr := scanConversationRun(rows)
			if scanErr != nil {
				return errorsJoinClose(fmt.Errorf("scan Conversation Agent history Run: %w", scanErr), rows)
			}
			history = append(history, row.Run)
		}
		if err = closeConversationRows(rows); err != nil {
			return fmt.Errorf("finish Conversation Agent history projections: %w", err)
		}
		coordinationIDs := map[string]struct{}{}
		for _, run := range history {
			if run.BackgroundTask != nil && run.BackgroundTask.DelegationID != "" {
				coordinationIDs[run.BackgroundTask.DelegationID] = struct{}{}
			}
		}
		coordinations, err := s.conversationAgentCoordinations(ctx, tx, coordinationIDs, a)
		if err != nil {
			return err
		}
		seen := map[string]bool{}
		for _, run := range history {
			if run.Agent == nil {
				continue
			} // legacy runs have no verifiable configuration identity
			item := persistence.ConversationAgentObservation{AgentID: run.Agent.ID, Revision: run.Agent.Revision, Model: run.Agent.ModelIdentity, Status: run.Status, Usage: run.Usage, DurationMillis: run.DurationMilliseconds, ToolCalls: run.Metrics.ToolCalls}
			item.ConfigurationDigest = run.Agent.Digest
			if run.BackgroundTask != nil {
				item.TaskType = run.BackgroundTask.Requirements.TaskType
				if id := run.BackgroundTask.DelegationID; id != "" {
					coordination := coordinations[id]
					if !seen[id] && (coordination.status == "accepted_delivery" || coordination.status == "needs_changes") {
						out.History = append(out.History, persistence.ConversationAgentObservation{ConfigurationDigest: item.ConfigurationDigest, AgentID: item.AgentID, Revision: item.Revision, Model: item.Model, TaskType: item.TaskType, Status: coordination.status, CoordinationMillis: max(0, coordination.updatedAt-coordination.createdAt)})
						seen[id] = true
					}
				}
			}
			out.History = append(out.History, item)
		}
		return nil
	})
	return out, err
}

var _ persistence.ConversationAgentDiscoveryRepository = (*ConversationStore)(nil)
