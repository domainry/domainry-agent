package agent

import (
	"context"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

type peerParticipantGrantKey struct {
	owner        string
	delegationID string
	viewer       string
	revision     int64
}

type peerInboxConsumption struct {
	claim    persistence.ConversationClaim
	messages []agentsdk.ConversationAgentMessage
}

func (reader *peerInboxBatchReader) PrepareConsumption(ctx context.Context, db conversationDB, claim persistence.ConversationClaim, ids []string, step int) (peerInboxConsumption, error) {
	consumption := peerInboxConsumption{claim: claim}
	if len(ids) == 0 {
		return consumption, nil
	}
	if len(ids) > 8 || step < 0 || claim.Run.ID == "" || claim.Run.ConversationID == "" || conversationAuthority(claim.Authority) != nil {
		return consumption, conversationError("bad_request", "agent_inbox_invalid")
	}
	values := make([]any, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for index, id := range ids {
		if id == "" {
			return consumption, conversationError("bad_request", "agent_inbox_invalid")
		}
		if _, duplicate := seen[id]; duplicate {
			return consumption, conversationError("bad_request", "agent_inbox_invalid")
		}
		seen[id] = struct{}{}
		values[index] = id
	}

	predicate := query.And(
		query.Equal("owner_key", conversationOwner(claim.Authority)),
		query.Equal("conversation_id", claim.Run.ConversationID),
		query.Equal("delivery_status", peerMessageDeliveryPending),
		query.In("message_id", values...),
	)
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationAgentMessageTable).
		Columns(conversationPeerMessageColumns...).Where(predicate).Build()
	if err != nil {
		return consumption, fmt.Errorf("build peer inbox consumption batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return consumption, fmt.Errorf("read peer inbox consumption batch: %w", err)
	}
	byID := make(map[string]agentsdk.ConversationAgentMessage, len(ids))
	for rows.Next() {
		message, scanErr := scanConversationPeerMessage(rows)
		if scanErr != nil {
			return consumption, errorsJoinClose(fmt.Errorf("scan peer inbox consumption message: %w", scanErr), rows)
		}
		byID[message.ID] = message
	}
	if err = closeConversationRows(rows); err != nil {
		return consumption, fmt.Errorf("finish peer inbox consumption batch: %w", err)
	}
	if len(byID) != len(ids) {
		return consumption, conversationError("conflict", "agent_message_consumed")
	}
	consumption.messages = make([]agentsdk.ConversationAgentMessage, len(ids))
	for index, id := range ids {
		message, found := byID[id]
		if !found {
			return peerInboxConsumption{}, conversationError("conflict", "agent_message_consumed")
		}
		consumption.messages[index] = message
	}

	facts := newConversationAdmissionFactBatch()
	if err = reader.LoadFacts(ctx, db, consumption.messages, &facts); err != nil {
		return peerInboxConsumption{}, err
	}
	readyBatch := peerInboxFactBatch{facts: facts}
	for _, message := range consumption.messages {
		ready, readyErr := readyBatch.Ready(message, claim.Authority)
		if readyErr != nil {
			return peerInboxConsumption{}, readyErr
		}
		if !ready || message.AfterRunID == claim.Run.ID {
			return peerInboxConsumption{}, conversationError("conflict", "agent_message_not_ready")
		}
	}
	if err = reader.lockParticipantGrants(ctx, db, claim.Authority, consumption.messages, facts); err != nil {
		return peerInboxConsumption{}, err
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	for index := range consumption.messages {
		consumption.messages[index].ConsumedAtStep = step
		consumption.messages[index].ConsumedByRunID = claim.Run.ID
		consumption.messages[index].ConsumedAt = &now
	}
	return consumption, nil
}

func (reader *peerInboxBatchReader) lockParticipantGrants(ctx context.Context, db conversationDB, authority agentsdk.ConversationAuthority, messages []agentsdk.ConversationAgentMessage, facts conversationAdmissionFactBatch) error {
	expected := map[peerParticipantGrantKey]struct{}{}
	delegationIDs := map[string]struct{}{}
	viewerKeys := map[string]struct{}{}
	for _, message := range messages {
		if message.ParticipantUserID == "" {
			continue
		}
		record, found := facts.delegations[message.DelegationID]
		if !found {
			return conversationError("not_found", "delegation_not_found")
		}
		viewer := agentsdk.ConversationAuthority{Known: true, RuntimeID: authority.RuntimeID, TenantID: authority.TenantID, UserID: message.ParticipantUserID}
		key := peerParticipantGrantKey{owner: record.owner, delegationID: message.DelegationID, viewer: conversationOwner(viewer), revision: message.ParticipantRevision}
		expected[key] = struct{}{}
		delegationIDs[key.delegationID] = struct{}{}
		viewerKeys[key.viewer] = struct{}{}
	}
	if len(expected) == 0 {
		return nil
	}
	builder := query.NewSelectBuilder(reader.store.store.Renderer(), conversationPeerLinkTable).
		Columns("owner_key", "link_id", "peer_key", "revision").
		Where(query.And(
			query.Equal("link_kind", conversationPeerLinkKindParticipant),
			query.In("link_id", orderedAdmissionValues(delegationIDs)...),
			query.In("peer_key", orderedAdmissionValues(viewerKeys)...),
		))
	if profile := reader.store.store.Profile(); profile != nil && profile.Capabilities().RowLock {
		var err error
		builder, err = profile.ApplyClaimLock(builder, false)
		if err != nil {
			return fmt.Errorf("apply participant grant batch lock: %w", err)
		}
	}
	statement, args, err := builder.Build()
	if err != nil {
		return fmt.Errorf("build participant grant batch lock query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("lock participant grants batch: %w", err)
	}
	found := map[peerParticipantGrantKey]struct{}{}
	for rows.Next() {
		var key peerParticipantGrantKey
		if err = rows.Scan(&key.owner, &key.delegationID, &key.viewer, &key.revision); err != nil {
			return errorsJoinClose(fmt.Errorf("scan participant grant batch lock: %w", err), rows)
		}
		if _, required := expected[key]; required {
			found[key] = struct{}{}
		}
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish participant grant batch lock: %w", err)
	}
	if len(found) != len(expected) {
		return conversationError("conflict", "revision_conflict")
	}
	return nil
}

func (consumption peerInboxConsumption) Commit(ctx context.Context, db conversationDB, store *ConversationStore) error {
	if len(consumption.messages) == 0 {
		return nil
	}
	if db == nil || store == nil {
		return conversationError("conflict", "agent_inbox_invalid")
	}
	scope := query.And(
		query.Equal("owner_key", conversationOwner(consumption.claim.Authority)),
		query.Equal("conversation_id", consumption.claim.Run.ConversationID),
		query.Equal("delivery_status", peerMessageDeliveryPending),
	)
	if err := store.updatePeerMessageRecords(ctx, db, scope, consumption.messages, ""); err != nil {
		return fmt.Errorf("commit peer inbox consumption batch: %w", err)
	}
	return nil
}
