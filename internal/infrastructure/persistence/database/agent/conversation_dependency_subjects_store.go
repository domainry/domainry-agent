package agent

import (
	"context"
	"errors"
	"fmt"
	"sort"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

const maxDependencyBatchSize = 512

// View of the exact upstream agreement is distinct from managing its task.
// Physical owner routing never replaces the actor passed to application policy.
func (s *ConversationStore) dependencyDelegation(ctx context.Context, db conversationDB, id string, actor sdk.ConversationAuthority) (sdk.ConversationDelegation, error) {
	items, err := s.dependencyDelegations(ctx, db, []string{id}, actor)
	if err != nil {
		return sdk.ConversationDelegation{}, err
	}
	return items[id], nil
}

// dependencyDelegations resolves a set of immutable upstream agreements with
// one set read. The loop below only validates and maps already loaded rows; it
// never re-enters the single-item repository path.
func (s *ConversationStore) dependencyDelegations(ctx context.Context, db conversationDB, ids []string, actor sdk.ConversationAuthority) (map[string]sdk.ConversationDelegation, error) {
	requested := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if !personalMemoryKey(id) {
			return nil, conversationError("bad_request", "dependencies_invalid")
		}
		requested[id] = struct{}{}
	}
	if len(requested) == 0 {
		return map[string]sdk.ConversationDelegation{}, nil
	}
	if len(requested) > maxDependencyBatchSize {
		return nil, conversationError("conflict", "dependency_cycle")
	}
	values := orderedAdmissionValues(requested)
	columns := append([]string{"owner_key"}, conversationDelegationProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
		Columns(columns...).
		Where(query.And(
			query.Equal("link_kind", conversationPeerLinkKindDelegation),
			query.Equal("peer_key", ""),
			query.In("link_id", values...),
		)).Build()
	if err != nil {
		return nil, fmt.Errorf("build dependency Delegations batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read dependency Delegations batch: %w", err)
	}
	items := make(map[string]sdk.ConversationDelegation, len(requested))
	for rows.Next() {
		var owner string
		var projection conversationDelegationProjection
		destinations := append([]any{&owner}, projection.scanDestinations()...)
		if err = rows.Scan(destinations...); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan dependency Delegation: %w", err), rows)
		}
		id := projection.id
		if _, wanted := requested[id]; !wanted {
			continue
		}
		delegation, projectionErr := projection.delegation()
		if projectionErr != nil {
			err = projectionErr
			return nil, errorsJoinClose(fmt.Errorf("decode dependency Delegation %s: %w", id, err), rows)
		}
		recordAuthority := actor
		recordAuthority.UserID = delegation.OwnerUserID
		if conversationOwner(recordAuthority) != owner {
			continue // Same opaque ID in another tenant is outside this actor's realm.
		}
		if _, duplicate := items[id]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_ambiguous"), rows)
		}
		normalizeAgreement(&delegation)
		if err = validateDependencyDelegation(delegation, actor); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		items[id] = delegation
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish dependency Delegations batch: %w", err)
	}
	for id := range requested {
		if _, found := items[id]; !found {
			return nil, conversationError("not_found", "delegation_not_found")
		}
	}
	return items, nil
}

func validateDependencyDelegation(d sdk.ConversationDelegation, actor sdk.ConversationAuthority) error {
	if d.SubjectExited || d.Status == "cancelled" || d.Status == "rejected" {
		return conversationError("forbidden", "dependency_source_unavailable")
	}
	executor := d.ExecutionSubject != nil && d.ExecutionSubject.UserID == actor.UserID && d.ExecutionSubject.RuntimeID == actor.RuntimeID && d.ExecutionSubject.TenantID == actor.TenantID
	if d.OwnerUserID != actor.UserID && !executor {
		grant, found := delegationParticipant(d, actor.UserID, "view")
		if !found || !sdk.ParticipantPublisherVerified(grant, d.OwnerUserID, actor) {
			return conversationError("forbidden", "dependency_source_unavailable")
		}
	}
	return nil
}

// dependencyClosure expands each breadth level with one IN query. Query count
// therefore grows with graph depth/chunks, never with the number of siblings.
func (s *ConversationStore) dependencyClosure(ctx context.Context, db conversationDB, seeds []string, actor sdk.ConversationAuthority, limit int) (map[string]sdk.ConversationDelegation, error) {
	loaded := make(map[string]sdk.ConversationDelegation)
	queued := make(map[string]struct{}, len(seeds))
	frontier := make([]string, 0, len(seeds))
	for _, id := range seeds {
		if _, seen := queued[id]; !seen {
			queued[id] = struct{}{}
			frontier = append(frontier, id)
		}
	}
	for len(frontier) > 0 {
		if len(queued) > limit {
			return nil, conversationError("conflict", "dependency_cycle")
		}
		batch, err := s.dependencyDelegations(ctx, db, frontier, actor)
		if err != nil {
			return nil, err
		}
		nextSet := make(map[string]struct{})
		for id, delegation := range batch {
			loaded[id] = delegation
			for _, edge := range delegation.Dependencies {
				if _, seen := queued[edge.DelegationID]; seen {
					continue
				}
				queued[edge.DelegationID] = struct{}{}
				nextSet[edge.DelegationID] = struct{}{}
			}
		}
		frontier = make([]string, 0, len(nextSet))
		for id := range nextSet {
			frontier = append(frontier, id)
		}
		sort.Strings(frontier)
	}
	return loaded, nil
}

// System invalidation follows the already persisted goal graph across record
// owners. Scope is verified against each physical owner key; the graph and
// private records are never returned to the changing participant.
func (s *ConversationStore) dependencyGoalDelegations(ctx context.Context, db conversationDB, root string, realm sdk.ConversationAuthority) ([]sdk.ConversationDelegation, error) {
	columns := append([]string{"owner_key"}, conversationDelegationProjectionColumns...)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns(columns...).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindDelegation), query.Equal("root_conversation_id", root))).OrderBy(query.Ascending("link_id")).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	items := []sdk.ConversationDelegation{}
	for rows.Next() {
		var key string
		var projection conversationDelegationProjection
		destinations := append([]any{&key}, projection.scanDestinations()...)
		if err = rows.Scan(destinations...); err == nil {
			var projectionErr error
			d, projectionErr := projection.delegation()
			err = projectionErr
			if err == nil {
				if d.RootConversationID != root {
					err = conversationError("forbidden", "dependency_source_unavailable")
				} else if conversationOwner(delegationRecordAuthority(d, realm)) == key {
					items = append(items, d)
				}
			}
		}
		if err != nil {
			break
		}
	}
	if closeErr := closeConversationRows(rows); err == nil {
		err = closeErr
	} else if closeErr != nil {
		err = fmt.Errorf("read dependency goal Delegations: %w", errors.Join(err, closeErr))
	}
	if err != nil {
		return nil, fmt.Errorf("finish dependency goal Delegations: %w", err)
	}
	if len(items) > 256 {
		return nil, conversationError("conflict", "delegation_limit")
	}
	return items, nil
}
