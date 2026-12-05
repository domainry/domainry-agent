package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func validateAgentSharingUsers(users []string, owner string) error {
	if len(users) > 64 {
		return conversationError("bad_request", "agent_sharing_invalid")
	}
	seen := map[string]bool{}
	for _, user := range users {
		if user == "" || len(user) > 255 || strings.TrimSpace(user) != user || user == owner || seen[user] || strings.ContainsAny(user, "\x00\r\n\t") {
			return conversationError("bad_request", "agent_sharing_invalid")
		}
		seen[user] = true
	}
	return nil
}

func (s *ConversationStore) conversationAgentGrantUsers(ctx context.Context, db conversationDB, owner sdk.ConversationAuthority, agentIDs []string) (map[string][]string, error) {
	out := make(map[string][]string, len(agentIDs))
	if len(agentIDs) == 0 {
		return out, nil
	}
	values := make([]any, len(agentIDs))
	for index, id := range agentIDs {
		values[index] = id
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
		Columns("link_id", "peer_key", "owner_user_id", "grantee_user_id").
		Where(query.And(query.Equal("link_kind", conversationPeerLinkKindUseGrant), query.Equal("owner_key", conversationOwner(owner)), query.In("link_id", values...))).
		OrderBy(query.Ascending("link_id"), query.Ascending("grantee_user_id")).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, peerKey, ownerUserID, granteeUserID string
		if err = rows.Scan(&id, &peerKey, &ownerUserID, &granteeUserID); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		grantee := sdk.ConversationAuthority{Known: true, RuntimeID: owner.RuntimeID, TenantID: owner.TenantID, UserID: granteeUserID}
		if ownerUserID != owner.UserID || granteeUserID == "" || peerKey != conversationOwner(grantee) {
			return nil, errorsJoinClose(conversationError("conflict", "agent_grant_projection_invalid"), rows)
		}
		out[id] = append(out[id], granteeUserID)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Agent grant batch: %w", err)
	}
	return out, nil
}

func (s *ConversationStore) saveConversationAgentGrants(ctx context.Context, tx *sql.Tx, agent sdk.ConversationAgent, a sdk.ConversationAuthority) error {
	if err := validateAgentSharingUsers(agent.SharedWithUserIDs, a.UserID); err != nil {
		return err
	}
	q, args, err := query.NewDeleteBuilder(s.store.Renderer(), conversationPeerLinkTable).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindUseGrant), query.Equal("owner_key", conversationOwner(a)), query.Equal("link_id", agent.ID))).Build()
	if err = conversationExec(ctx, tx, q, args, err); err != nil {
		return err
	}
	if len(agent.SharedWithUserIDs) == 0 {
		return nil
	}
	viewerOwners := make(map[string]string, len(agent.SharedWithUserIDs))
	ownerValues := make([]any, 0, len(agent.SharedWithUserIDs))
	for _, user := range agent.SharedWithUserIDs {
		viewer := sdk.ConversationAuthority{RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: user}
		owner := conversationOwner(viewer)
		viewerOwners[user] = owner
		ownerValues = append(ownerValues, owner)
	}
	counts, err := s.visibleConversationAgentCounts(ctx, tx, ownerValues)
	if err != nil {
		return err
	}
	for _, user := range agent.SharedWithUserIDs {
		if counts[viewerOwners[user]] >= 64 {
			return conversationError("rate_limited", "agent_limit")
		}
	}
	insert := query.NewInsertBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("link_kind", "owner_key", "link_id", "peer_key", "scope_key", "owner_user_id", "grantee_user_id", "revision", "created_at", "updated_at", "payload_json")
	for _, user := range agent.SharedWithUserIDs {
		insert.Values(conversationPeerLinkKindUseGrant, conversationOwner(a), agent.ID, viewerOwners[user], agent.ID, a.UserID, user, agent.Revision, agent.UpdatedAt.UnixMilli(), agent.UpdatedAt.UnixMilli(), "{}")
	}
	q, args, err = insert.Build()
	return conversationExec(ctx, tx, q, args, err)
}

func (s *ConversationStore) visibleConversationAgentCounts(ctx context.Context, db conversationDB, ownerValues []any) (map[string]int, error) {
	counts := make(map[string]int, len(ownerValues))
	if len(ownerValues) == 0 {
		return counts, nil
	}
	for _, source := range []struct{ kind, key string }{{conversationPeerLinkKindInstance, "owner_key"}, {conversationPeerLinkKindUseGrant, "peer_key"}} {
		statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
			Projections(query.Project(query.Column(source.key)), query.Project(query.CountAll())).
			Where(query.And(query.Equal("link_kind", source.kind), query.In(source.key, ownerValues...))).
			GroupBy(query.Column(source.key)).Build()
		if err != nil {
			return nil, err
		}
		rows, err := db.QueryContext(ctx, statement, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var owner string
			var count int
			if err = rows.Scan(&owner, &count); err != nil {
				return nil, errorsJoinClose(err, rows)
			}
			counts[owner] += count
		}
		if err = closeConversationRows(rows); err != nil {
			return nil, fmt.Errorf("finish visible Conversation Agent counts by %s: %w", source.key, err)
		}
	}
	return counts, nil
}

func (s *ConversationStore) visibleConversationAgentCount(ctx context.Context, db conversationDB, a sdk.ConversationAuthority) (int, error) {
	total := 0
	for _, source := range []struct{ kind, key string }{{conversationPeerLinkKindInstance, "owner_key"}, {conversationPeerLinkKindUseGrant, "peer_key"}} {
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Projections(query.Project(query.CountAll())).Where(query.And(query.Equal("link_kind", source.kind), query.Equal(source.key, conversationOwner(a)))).Build()
		if err != nil {
			return 0, err
		}
		var count int
		if err = db.QueryRowContext(ctx, q, args...).Scan(&count); err != nil {
			return 0, err
		}
		total += count
	}
	return total, nil
}

func (s *ConversationStore) visibleConversationAgentIDs(ctx context.Context, tx *sql.Tx, a sdk.ConversationAuthority) (map[string]bool, error) {
	out := map[string]bool{"default": true}
	for _, source := range []struct{ kind, key string }{{conversationPeerLinkKindInstance, "owner_key"}, {conversationPeerLinkKindUseGrant, "peer_key"}} {
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("link_id").Where(query.And(query.Equal("link_kind", source.kind), query.Equal(source.key, conversationOwner(a)))).Build()
		if err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				return nil, errorsJoinClose(err, rows)
			}
			out[id] = true
		}
		if err = closeConversationRows(rows); err != nil {
			return nil, fmt.Errorf("finish visible Conversation Agent IDs: %w", err)
		}
	}
	return out, nil
}

func (s *ConversationStore) conversationAgent(ctx context.Context, db conversationDB, id string, a sdk.ConversationAuthority) (sdk.ConversationAgent, error) {
	owned, err := s.ownedConversationAgent(ctx, db, id, a)
	var coded *sdk.Error
	if err == nil || !errors.As(err, &coded) || coded.Code != "agent.conversation.agent_not_found" {
		return owned, err
	}
	return s.sharedConversationAgent(ctx, db, id, a)
}

func (s *ConversationStore) sharedConversationAgent(ctx context.Context, db conversationDB, id string, a sdk.ConversationAuthority) (sdk.ConversationAgent, error) {
	var out sdk.ConversationAgent
	if err := conversationAuthority(a); err != nil {
		return out, err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("owner_key", "owner_user_id", "grantee_user_id").Where(query.And(query.Equal("link_kind", conversationPeerLinkKindUseGrant), query.Equal("peer_key", conversationOwner(a)), query.Equal("link_id", id))).Build()
	if err != nil {
		return out, err
	}
	var ownerKey, ownerUser, granteeUser string
	if err = db.QueryRowContext(ctx, q, args...).Scan(&ownerKey, &ownerUser, &granteeUser); errors.Is(err, sql.ErrNoRows) {
		return out, conversationError("not_found", "agent_not_found")
	} else if err != nil {
		return out, err
	}
	// This identity is only the owner key for a granted configuration lookup.
	// It is never returned as authority for tools, tasks, conversations or data.
	owner := sdk.ConversationAuthority{Known: true, RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: ownerUser}
	if conversationOwner(owner) != ownerKey || granteeUser != a.UserID {
		return out, conversationError("not_found", "agent_not_found")
	}
	out, err = s.ownedConversationAgentRecord(ctx, db, id, owner)
	if err != nil {
		return out, err
	}
	out.Shared = true
	out.SharedWithUserIDs = nil
	return out, nil
}

func (s *ConversationStore) sharedConversationAgents(ctx context.Context, db conversationDB, a sdk.ConversationAuthority) ([]sdk.ConversationAgent, error) {
	type grant struct{ ownerKey, ownerUser, agentID string }
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("owner_key", "owner_user_id", "grantee_user_id", "link_id").Where(query.And(query.Equal("link_kind", conversationPeerLinkKindUseGrant), query.Equal("peer_key", conversationOwner(a)))).OrderBy(query.Ascending("link_id")).Limit(64).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	grants := make([]grant, 0, 64)
	for rows.Next() {
		var item grant
		var granteeUser string
		if err = rows.Scan(&item.ownerKey, &item.ownerUser, &granteeUser, &item.agentID); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		owner := sdk.ConversationAuthority{Known: true, RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: item.ownerUser}
		if granteeUser != a.UserID || conversationOwner(owner) != item.ownerKey {
			return nil, errorsJoinClose(conversationError("conflict", "agent_grant_projection_invalid"), rows)
		}
		grants = append(grants, item)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish shared Conversation Agent grants: %w", err)
	}
	if len(grants) == 0 {
		return []sdk.ConversationAgent{}, nil
	}
	predicates := make([]query.Predicate, len(grants))
	for index, item := range grants {
		predicates[index] = query.And(query.Equal("owner_key", item.ownerKey), query.Equal("link_id", item.agentID))
	}
	columns := append([]string{"owner_key"}, conversationAgentRecordColumns...)
	q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns(columns...).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindInstance), query.Equal("peer_key", ""), query.Or(predicates...))).Build()
	if err != nil {
		return nil, err
	}
	rows, err = db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	byIdentity := make(map[string]sdk.ConversationAgent, len(grants))
	for rows.Next() {
		var ownerKey string
		agent, scanErr := scanConversationAgentRecord(rows, &ownerKey)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		byIdentity[ownerKey+"\x00"+agent.ID] = agent
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish shared Conversation Agent batch: %w", err)
	}
	out := make([]sdk.ConversationAgent, 0, len(grants))
	for _, item := range grants {
		agent, found := byIdentity[item.ownerKey+"\x00"+item.agentID]
		if !found {
			return nil, conversationError("conflict", "agent_grant_projection_invalid")
		}
		if agent.OwnerUserID != item.ownerUser {
			return nil, conversationError("conflict", "agent_projection_invalid")
		}
		agent.Shared, agent.SharedWithUserIDs = true, nil
		out = append(out, agent)
	}
	return out, nil
}
