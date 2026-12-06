package agent

import (
	"context"
	"fmt"

	"github.com/domainry/domainry-agent/internal/dataaccess"
)

const conversationDelegationBatchLimit = 256

// ConversationDelegationBatch loads the whole authorization fact frontier in
// three fixed SQL stages: immutable subjects, Delegation aggregates and
// participant audience rows. Per-item projection never calls the point reader.
func (s *ConversationStore) ConversationDelegationBatch(ctx context.Context, queries []dataaccess.ConversationDelegationQuery) ([]dataaccess.ConversationDelegationResult, error) {
	return s.conversationDelegationBatch(ctx, s.store.Database(), queries)
}

func (s *ConversationStore) conversationDelegationBatch(ctx context.Context, db conversationDB, queries []dataaccess.ConversationDelegationQuery) ([]dataaccess.ConversationDelegationResult, error) {
	results := make([]dataaccess.ConversationDelegationResult, len(queries))
	if len(queries) == 0 {
		return results, nil
	}
	if len(queries) > conversationDelegationBatchLimit {
		return nil, conversationError("bad_request", "delegation_batch_limit_exceeded")
	}
	delegationIDs := make(map[string]struct{}, len(queries))
	readerOwners := make(map[string]struct{}, len(queries))
	for index, item := range queries {
		results[index].Query = item
		if item.DelegationID == "" {
			results[index].Err = conversationError("bad_request", "delegation_id_invalid")
			continue
		}
		if err := conversationAuthority(item.Authority); err != nil {
			results[index].Err = err
			continue
		}
		delegationIDs[item.DelegationID] = struct{}{}
		readerOwners[conversationOwner(item.Authority)] = struct{}{}
	}
	if len(delegationIDs) == 0 {
		return results, nil
	}
	facts := newConversationAdmissionFactBatch()
	reader := newConversationAdmissionFactReader(s)
	ids := orderedAdmissionValues(delegationIDs)
	if err := reader.loadDelegationSubjects(ctx, db, ids, &facts); err != nil {
		return nil, fmt.Errorf("load Conversation Delegation subjects batch: %w", err)
	}
	if err := reader.loadDelegations(ctx, db, ids, &facts); err != nil {
		return nil, fmt.Errorf("load Conversation Delegation batch: %w", err)
	}
	participants, err := s.loadContractParticipants(ctx, db, delegationIDs, readerOwners)
	if err != nil {
		return nil, fmt.Errorf("load Conversation Delegation participant audience batch: %w", err)
	}
	for index := range results {
		if results[index].Err != nil {
			continue
		}
		item := results[index].Query
		loaded, ok := facts.delegations[item.DelegationID]
		if !ok || !contractReaderCanView(loaded, facts.subjects[item.DelegationID], participants, item.Authority) {
			results[index].Err = conversationError("not_found", "delegation_not_found")
			continue
		}
		if loaded.delegation.ID != item.DelegationID {
			return nil, conversationError("conflict", "delegation_projection_drift")
		}
		results[index].Delegation = loaded.delegation
	}
	return results, nil
}

var _ dataaccess.ConversationDelegationBatchReader = (*ConversationStore)(nil)
