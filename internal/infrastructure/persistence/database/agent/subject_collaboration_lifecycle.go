package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func subjectIndexRecords(rows *sql.Rows, columns []string) ([]json.RawMessage, error) {
	items := []json.RawMessage{}
	for rows.Next() {
		values, destinations := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			destinations[i] = &values[i]
		}
		if err := rows.Scan(destinations...); err != nil {
			return nil, err
		}
		item := map[string]any{}
		for i, column := range columns {
			value := values[i]
			if bytes, ok := value.([]byte); ok {
				value = string(bytes)
			}
			if text, ok := value.(string); ok && strings.HasSuffix(column, "_json") {
				if !json.Valid([]byte(text)) {
					return nil, conversationError("unavailable", "execution_subject_mismatch")
				}
				value = json.RawMessage(text)
			}
			item[column] = value
		}
		raw, err := marshalDurableJSON(item)
		if err != nil {
			return nil, err
		}
		items = append(items, raw)
	}
	return items, rows.Err()
}

// Erasure is a system operation scoped to the exact subject owner key. Stored
// admission authorities route counterpart records; they never authorize a user
// tool invocation. Stop effects before deleting the routing/lease records.
func (s *ConversationStore) eraseSubjectCollaboration(ctx context.Context, tx *sql.Tx, a sdk.ConversationAuthority, changed map[string]int64) error {
	type affected struct {
		delegation sdk.ConversationDelegation
		source     sdk.ConversationAuthority
		owned      bool
	}
	items := map[string]affected{}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns(conversationDelegationProjectionColumns...).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindDelegation), query.Equal("owner_key", conversationOwner(a)))).Build()
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var projection conversationDelegationProjection
		var d sdk.ConversationDelegation
		if err = rows.Scan(projection.scanDestinations()...); err == nil {
			d, err = projection.delegation()
		}
		if err != nil {
			break
		}
		if d.OwnerUserID != a.UserID {
			err = conversationError("unavailable", "execution_subject_mismatch")
			break
		}
		items[d.ID] = affected{d, a, true}
	}
	if err == nil {
		err = rows.Err()
	}
	err = errorsJoinClose(err, rows)
	if err != nil {
		return err
	}
	columns := append([]string{"delegation_id"}, conversationDelegationSubjectProjectionColumns...)
	q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationDelegationSubjectTable).Columns(columns...).Where(query.Equal("execution_owner_key", conversationOwner(a))).Build()
	if err != nil {
		return err
	}
	rows, err = tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	type binding struct {
		id     string
		source sdk.ConversationAuthority
	}
	bindings := []binding{}
	for rows.Next() {
		var id string
		var projection conversationDelegationSubjectProjection
		destinations := append([]any{&id}, projection.scanDestinations()...)
		if err = rows.Scan(destinations...); err != nil {
			break
		}
		subjects, subjectErr := projection.subjects()
		if subjectErr != nil || !sameConversationTenant(a, subjects.source) || !sameConversationTenant(a, subjects.execution) || projection.executionOwner != conversationOwner(a) {
			err = conversationError("unavailable", "execution_subject_mismatch")
			break
		}
		bindings = append(bindings, binding{id, subjects.source})
	}
	if err == nil {
		err = rows.Err()
	}
	err = errorsJoinClose(err, rows)
	if err != nil {
		return err
	}
	for _, binding := range bindings {
		if _, found := items[binding.id]; found {
			continue
		}
		d, err := s.ownedConversationDelegation(ctx, tx, binding.id, binding.source)
		if err != nil {
			return err
		}
		items[d.ID] = affected{d, binding.source, false}
	}
	for _, item := range items {
		d, err := s.ownedConversationDelegation(ctx, tx, item.delegation.ID, item.source)
		if err != nil {
			return err
		}
		executor, err := s.delegationExecutionAuthority(ctx, tx, d, item.source)
		if err != nil {
			return err
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(executor), d.TaskID)).Build()
		if err != nil {
			return err
		}
		task, err := scanConversationTask(tx.QueryRowContext(ctx, q, args...))
		if err != nil {
			return err
		}
		if !task.task.Terminal() {
			if err := s.controlDelegationTask(ctx, tx, d, "cancel", item.source); err != nil {
				return err
			}
			changed["stopped_collaboration_tasks"]++
		}
		if !item.owned {
			d, err = s.ownedConversationDelegation(ctx, tx, d.ID, item.source)
			if err != nil {
				return err
			}
			previous := d.Revision
			d.SubjectExited = true
			if d.Status != "accepted_delivery" && d.Status != "rejected" && d.Status != "cancelled" {
				d.Status = "cancelled"
			}
			d.Decision = "execution_subject_exited"
			d.Revision++
			d.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
			if err := s.saveConversationDelegation(ctx, tx, d, previous, item.source); err != nil {
				return err
			}
			if err := s.propagateRequirementChange(ctx, tx, d, []string{"assignment"}, item.source); err != nil {
				return err
			}
			changed["counterpart_delegations"]++
		}
	}
	// Propagation can create notices for another affected delegation. Finish
	// every invalidation before superseding notices, independent of map order.
	for _, item := range items {
		d := item.delegation
		if err := s.eraseSubjectDelegationReleases(ctx, tx, d.ID, a, item.owned, changed); err != nil {
			return err
		}
		if err := s.supersedeSubjectExitMessages(ctx, tx, d, item.source, changed); err != nil {
			return err
		}
	}
	if err := s.removeSubjectParticipation(ctx, tx, a, changed); err != nil {
		return err
	}
	return s.removeSubjectAgentGrants(ctx, tx, a, changed)
}

func (s *ConversationStore) supersedeSubjectExitMessages(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, a sdk.ConversationAuthority, changed map[string]int64) error {
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationAgentMessageTable).
		Set("superseded", true).Set("delivery_status", peerMessageDeliverySuperseded).Set("terminal_code", "subject_exited").
		Where(query.And(delegationMessageScope(d, a), query.Equal("delivery_status", peerMessageDeliveryPending))).Build()
	if err != nil {
		return fmt.Errorf("build subject-exit peer message supersession: %w", err)
	}
	result, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("supersede subject-exit peer messages: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read subject-exit peer message supersession result: %w", err)
	}
	changed["superseded_subject_exit_messages"] += affected
	return nil
}

func (s *ConversationStore) eraseSubjectDelegationReleases(ctx context.Context, tx *sql.Tx, id string, a sdk.ConversationAuthority, all bool, changed map[string]int64) error {
	predicate := query.Equal("delegation_id", id)
	if !all {
		predicate = query.And(
			predicate,
			query.Equal("publisher_present", true),
			query.Equal("publisher_runtime_id", a.RuntimeID),
			query.Equal("publisher_tenant_id", a.TenantID),
			query.Equal("publisher_user_id", a.UserID),
		)
	}
	q, args, err := query.NewDeleteBuilder(s.store.Renderer(), conversationSourceReleaseTable).Where(predicate).Build()
	if err != nil {
		return fmt.Errorf("build subject Conversation Source release erase: %w", err)
	}
	result, err := tx.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("erase subject Conversation Source releases: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read erased Conversation Source release count: %w", err)
	}
	changed["collaboration_source_releases"] += count
	return nil
}

func (s *ConversationStore) subjectForeignGrants(ctx context.Context, tx *sql.Tx, kind string, a sdk.ConversationAuthority) (map[string]sdk.ConversationAuthority, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("link_id", "owner_key", "owner_user_id").Where(query.And(query.Equal("link_kind", kind), query.Equal("peer_key", conversationOwner(a)), query.Not(query.Equal("owner_key", conversationOwner(a))))).Build()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	items := map[string]sdk.ConversationAuthority{}
	for rows.Next() {
		var id, owner, user string
		if err := rows.Scan(&id, &owner, &user); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		authority := a
		authority.UserID = user
		if conversationAuthority(authority) != nil || conversationOwner(authority) != owner {
			return nil, errorsJoinClose(conversationError("unavailable", "execution_subject_mismatch"), rows)
		}
		items[id] = authority
	}
	return items, errorsJoinClose(rows.Err(), rows)
}

func (s *ConversationStore) removeSubjectParticipation(ctx context.Context, tx *sql.Tx, a sdk.ConversationAuthority, changed map[string]int64) error {
	items, err := s.subjectForeignGrants(ctx, tx, conversationPeerLinkKindParticipant, a)
	if err != nil {
		return err
	}
	for id, owner := range items {
		d, err := s.ownedConversationDelegation(ctx, tx, id, owner)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		previous := d.Revision
		d.Participants = slices.DeleteFunc(d.Participants, func(p sdk.ConversationDelegationParticipant) bool { return p.UserID == a.UserID })
		d.ParticipantsRevision++
		d.Revision++
		d.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
		if err := s.saveConversationDelegation(ctx, tx, d, previous, owner); err != nil {
			return err
		}
		if err := s.supersedePeerMessages(ctx, tx, d, owner); err != nil {
			return err
		}
		changed["removed_collaboration_participations"]++
	}
	return nil
}

func (s *ConversationStore) removeSubjectAgentGrants(ctx context.Context, tx *sql.Tx, a sdk.ConversationAuthority, changed map[string]int64) error {
	items, err := s.subjectForeignGrants(ctx, tx, conversationPeerLinkKindUseGrant, a)
	if err != nil {
		return err
	}
	for id, owner := range items {
		agent, err := s.ownedConversationAgent(ctx, tx, id, owner)
		if err != nil {
			return err
		}
		previous := agent.Revision
		agent.SharedWithUserIDs = slices.DeleteFunc(agent.SharedWithUserIDs, func(user string) bool { return user == a.UserID })
		agent.Revision++
		agent.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
		q, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationPeerLinkTable).Set("revision", agent.Revision).Set("updated_at", agent.UpdatedAt.UnixMilli()).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindInstance), query.Equal("owner_key", conversationOwner(owner)), query.Equal("link_id", id), query.Equal("peer_key", ""), query.Equal("revision", previous))).Build()
		if err := conversationCAS(ctx, tx, q, args, err); err != nil {
			return err
		}
		changed["removed_agent_memberships"]++
	}
	return nil
}
