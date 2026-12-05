package agent

import (
	"context"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

const peerInboxBatchSize = 64

type peerInboxCursor struct {
	createdAt int64
	id        int64
	set       bool
}

type peerInboxCandidate struct {
	id        int64
	createdAt int64
	message   agentsdk.ConversationAgentMessage
}

type peerInboxFactBatch struct {
	candidates []peerInboxCandidate
	facts      conversationAdmissionFactBatch
}

type peerInboxBatchReader struct {
	store *ConversationStore
}

func newPeerInboxBatchReader(store *ConversationStore) *peerInboxBatchReader {
	return &peerInboxBatchReader{store: store}
}

func (reader *peerInboxBatchReader) Read(ctx context.Context, db conversationDB, conversationID string, authority agentsdk.ConversationAuthority, cursor peerInboxCursor) (peerInboxFactBatch, peerInboxCursor, bool, error) {
	batch := peerInboxFactBatch{facts: newConversationAdmissionFactBatch()}
	if reader == nil || reader.store == nil || db == nil {
		return batch, cursor, true, conversationError("unavailable", "peer_inbox_batch_reader_required")
	}
	predicate := query.And(
		query.Equal("owner_key", conversationOwner(authority)),
		query.Equal("conversation_id", conversationID),
		query.Equal("delivery_status", peerMessageDeliveryPending),
	)
	if cursor.set {
		predicate = query.And(predicate, query.Or(
			query.GreaterThan("created_at", cursor.createdAt),
			query.And(query.Equal("created_at", cursor.createdAt), query.GreaterThan("id", cursor.id)),
		))
	}
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationAgentMessageTable).
		Columns(append([]string{"id"}, conversationPeerMessageColumns...)...).Where(predicate).
		OrderBy(query.Ascending("created_at"), query.Ascending("id")).Limit(peerInboxBatchSize).Build()
	if err != nil {
		return batch, cursor, true, fmt.Errorf("build peer inbox keyset query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return batch, cursor, true, fmt.Errorf("read peer inbox keyset page: %w", err)
	}
	for rows.Next() {
		var candidate peerInboxCandidate
		candidate.message, err = scanConversationPeerMessage(rows, &candidate.id)
		if err != nil {
			return peerInboxFactBatch{}, cursor, true, errorsJoinClose(fmt.Errorf("scan peer inbox candidate: %w", err), rows)
		}
		candidate.createdAt = candidate.message.CreatedAt.UnixMilli()
		if candidate.message.ID == "" || candidate.message.DelegationID == "" || candidate.message.ConversationID != conversationID {
			return peerInboxFactBatch{}, cursor, true, errorsJoinClose(conversationError("conflict", "peer_candidate_identity_invalid"), rows)
		}
		batch.candidates = append(batch.candidates, candidate)
	}
	if err = closeConversationRows(rows); err != nil {
		return peerInboxFactBatch{}, cursor, true, fmt.Errorf("finish peer inbox keyset page: %w", err)
	}
	if len(batch.candidates) == 0 {
		return batch, cursor, true, nil
	}
	last := batch.candidates[len(batch.candidates)-1]
	next := peerInboxCursor{createdAt: last.createdAt, id: last.id, set: true}
	if err = reader.LoadFacts(ctx, db, peerInboxMessages(batch.candidates), &batch.facts); err != nil {
		return peerInboxFactBatch{}, cursor, true, err
	}
	return batch, next, len(batch.candidates) < peerInboxBatchSize, nil
}

func (reader *peerInboxBatchReader) LoadFacts(ctx context.Context, db conversationDB, messages []agentsdk.ConversationAgentMessage, facts *conversationAdmissionFactBatch) error {
	if reader == nil || reader.store == nil || db == nil || facts == nil {
		return conversationError("unavailable", "peer_inbox_batch_reader_required")
	}
	delegationIDs := map[string]struct{}{}
	runIDs := map[string]struct{}{}
	for _, message := range messages {
		delegationIDs[message.DelegationID] = struct{}{}
		if message.AfterRunID != "" {
			runIDs[message.AfterRunID] = struct{}{}
		}
	}
	common := newConversationAdmissionFactReader(reader.store)
	values := orderedAdmissionValues(delegationIDs)
	if err := common.loadDelegationSubjects(ctx, db, values, facts); err != nil {
		return err
	}
	if err := common.loadDelegations(ctx, db, values, facts); err != nil {
		return err
	}
	return common.loadRuns(ctx, db, orderedAdmissionValues(runIDs), facts)
}

func (batch peerInboxFactBatch) Ready(message agentsdk.ConversationAgentMessage, authority agentsdk.ConversationAuthority) (bool, error) {
	record, found := batch.facts.delegations[message.DelegationID]
	if !found {
		return false, conversationError("not_found", "delegation_not_found")
	}
	source := authority
	if subjects, mapped := batch.facts.subjects[message.DelegationID]; mapped {
		owner := conversationOwner(authority)
		if owner != conversationOwner(subjects.source) && owner != conversationOwner(subjects.execution) {
			return false, conversationError("forbidden", "execution_subject_mismatch")
		}
		source = subjects.source
	}
	if record.owner != conversationOwner(source) {
		return false, conversationError("not_found", "delegation_not_found")
	}
	delegation := record.delegation
	delegation.OwnerUserID = source.UserID
	launchBatch := peerLaunchBatch{facts: batch.facts}
	return launchBatch.messageReady(message, delegation, authority)
}

func peerInboxMessages(candidates []peerInboxCandidate) []agentsdk.ConversationAgentMessage {
	messages := make([]agentsdk.ConversationAgentMessage, len(candidates))
	for index := range candidates {
		messages[index] = candidates[index].message
	}
	return messages
}
