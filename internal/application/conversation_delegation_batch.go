package application

import (
	"context"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type conversationDelegationBatch struct {
	reader dataaccess.ConversationDelegationBatchReader
}

func newConversationDelegationBatch(reader dataaccess.ConversationDelegationBatchReader) *conversationDelegationBatch {
	return &conversationDelegationBatch{reader: reader}
}

func (batch *conversationDelegationBatch) Load(ctx context.Context, ids []string, authority sdk.ConversationAuthority) ([]sdk.ConversationDelegation, []error, error) {
	delegations := make([]sdk.ConversationDelegation, len(ids))
	itemErrors := make([]error, len(ids))
	if len(ids) == 0 {
		return delegations, itemErrors, nil
	}
	if batch == nil || batch.reader == nil {
		return nil, nil, conversationFailure("unavailable", "delegation_batch_unavailable")
	}
	if len(ids) > conversationCollaborationAuthorizationCollectionLimit {
		return nil, nil, conversationFailure("bad_request", "delegation_batch_too_large")
	}
	queries := make([]dataaccess.ConversationDelegationQuery, len(ids))
	for index, id := range ids {
		queries[index] = dataaccess.ConversationDelegationQuery{DelegationID: id, Authority: authority}
	}
	results, err := batch.reader.ConversationDelegationBatch(ctx, queries)
	if err != nil {
		return nil, nil, fmt.Errorf("read Conversation Delegation collection: %w", err)
	}
	if len(results) != len(queries) {
		return nil, nil, conversationFailure("unavailable", "delegation_batch_invalid")
	}
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, nil, conversationFailure("unavailable", "delegation_batch_invalid")
		}
		if result.Err != nil {
			itemErrors[index] = fmt.Errorf("read Conversation Delegation collection item %d: %w", index, result.Err)
			continue
		}
		if result.Delegation.ID != queries[index].DelegationID {
			return nil, nil, conversationFailure("unavailable", "delegation_batch_invalid")
		}
		delegations[index] = result.Delegation
	}
	return delegations, itemErrors, nil
}

type conversationDelegationAuthorizationBatch struct {
	service   conversationDelegationAuthorizationDependencies
	reader    dataaccess.ConversationDelegationBatchReader
	authority sdk.ConversationAuthority
}

type conversationDelegationAuthorizationDependencies interface {
	collaborationAuthorizationCollection(context.Context, []conversationCollaborationAuthorizationItem, sdk.ConversationAuthority) ([]sdk.ConversationCollaborationAuthorization, []error, error)
}

func newConversationDelegationAuthorizationBatch(service conversationDelegationAuthorizationDependencies, reader dataaccess.ConversationDelegationBatchReader, authority sdk.ConversationAuthority) *conversationDelegationAuthorizationBatch {
	return &conversationDelegationAuthorizationBatch{service: service, reader: reader, authority: authority}
}

// Authorize resolves each distinct Delegation once, submits the valid resource
// set through one collaboration authorization collection and projects results
// back to caller order. No point repository or singular policy call occurs for
// a multi-resource input.
func (batch *conversationDelegationAuthorizationBatch) Authorize(ctx context.Context, ids []string, operation string) ([]error, error) {
	_, itemErrors, err := batch.LoadAndAuthorize(ctx, ids, operation)
	return itemErrors, err
}

func (batch *conversationDelegationAuthorizationBatch) LoadAndAuthorize(ctx context.Context, ids []string, operation string) ([]sdk.ConversationDelegation, []error, error) {
	resolved := make([]sdk.ConversationDelegation, len(ids))
	itemErrors := make([]error, len(ids))
	if len(ids) == 0 {
		return resolved, itemErrors, nil
	}
	if batch == nil || batch.service == nil {
		return nil, nil, conversationFailure("unavailable", "collaboration_authorization_unavailable")
	}
	unique := make([]string, 0, len(ids))
	positions := make(map[string][]int, len(ids))
	for index, id := range ids {
		if id == "" {
			continue
		}
		if len(positions[id]) == 0 {
			unique = append(unique, id)
		}
		positions[id] = append(positions[id], index)
	}
	if len(unique) == 0 {
		return resolved, itemErrors, nil
	}
	delegations, loadErrors, err := newConversationDelegationBatch(batch.reader).Load(ctx, unique, batch.authority)
	if err != nil {
		return nil, nil, err
	}
	activeDelegations := make([]sdk.ConversationDelegation, 0, len(unique))
	activeIDs := make([]string, 0, len(unique))
	for index, id := range unique {
		if loadErrors[index] != nil {
			for _, position := range positions[id] {
				itemErrors[position] = loadErrors[index]
			}
			continue
		}
		activeDelegations = append(activeDelegations, delegations[index])
		activeIDs = append(activeIDs, id)
	}
	items := make([]conversationCollaborationAuthorizationItem, len(activeDelegations))
	for index := range activeDelegations {
		items[index] = conversationCollaborationAuthorizationItem{operations: []string{operation}, delegation: &activeDelegations[index]}
	}
	decisions, authorizationErrors, err := batch.service.collaborationAuthorizationCollection(ctx, items, batch.authority)
	if err != nil {
		return nil, nil, fmt.Errorf("authorize Conversation Delegation collection: %w", err)
	}
	for index, id := range activeIDs {
		itemErr := authorizationErrors[index]
		if itemErr == nil && !conversationAuthorizationContains(decisions[index], operation) {
			itemErr = conversationFailure("forbidden", "collaboration_access_denied")
		}
		for _, position := range positions[id] {
			itemErrors[position] = itemErr
			if itemErr == nil {
				resolved[position] = activeDelegations[index]
			}
		}
	}
	return resolved, itemErrors, nil
}

func conversationAuthorizationContains(decision sdk.ConversationCollaborationAuthorization, operation string) bool {
	for _, allowed := range decision.Allowed {
		if allowed == operation {
			return true
		}
	}
	return false
}
