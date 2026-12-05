package agent

import (
	"context"
	"fmt"
	"math"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

type contractPublicationBatchKey struct {
	owner      string
	delegation string
	revision   int64
}

type contractParticipantKey struct {
	delegation string
	reader     string
}

const conversationContractPublicationBatchLimit = 256

// ConversationContractPublications loads the current audience aggregates and
// their exact immutable agreement revisions in fixed SQL stages. Query count is
// independent of batch width; malformed or unavailable items fail separately.
func (s *ConversationStore) ConversationContractPublications(ctx context.Context, queries []dataaccess.ConversationContractPublicationQuery) ([]dataaccess.ConversationContractPublicationResult, error) {
	return s.conversationContractPublications(ctx, s.store.Database(), queries)
}

func (s *ConversationStore) conversationContractPublications(ctx context.Context, db conversationDB, queries []dataaccess.ConversationContractPublicationQuery) ([]dataaccess.ConversationContractPublicationResult, error) {
	if len(queries) > conversationContractPublicationBatchLimit {
		return nil, conversationError("bad_request", "contract_publication_batch_limit_exceeded")
	}
	results := make([]dataaccess.ConversationContractPublicationResult, len(queries))
	if len(queries) == 0 {
		return results, nil
	}
	delegationIDs := make(map[string]struct{}, len(queries))
	revisions := make(map[int64]struct{}, len(queries))
	readerOwners := make(map[string]struct{}, len(queries))
	for index, item := range queries {
		results[index].Query = item
		if item.DelegationID == "" || item.Revision < 1 || item.Revision == math.MaxInt64 {
			results[index].Err = conversationError("bad_request", "agreement_revision_invalid")
			continue
		}
		if err := conversationAuthority(item.Reader); err != nil {
			results[index].Err = err
			continue
		}
		delegationIDs[item.DelegationID] = struct{}{}
		revisions[item.Revision] = struct{}{}
		readerOwners[conversationOwner(item.Reader)] = struct{}{}
	}
	if len(delegationIDs) == 0 {
		return results, nil
	}

	facts := newConversationAdmissionFactBatch()
	factReader := newConversationAdmissionFactReader(s)
	ids := orderedAdmissionValues(delegationIDs)
	if err := factReader.loadDelegationSubjects(ctx, db, ids, &facts); err != nil {
		return nil, fmt.Errorf("load dependency contract subjects batch: %w", err)
	}
	if err := factReader.loadDelegations(ctx, db, ids, &facts); err != nil {
		return nil, fmt.Errorf("load dependency contract delegations batch: %w", err)
	}
	participants, err := s.loadContractParticipants(ctx, db, delegationIDs, readerOwners)
	if err != nil {
		return nil, err
	}
	records, err := s.loadContractPublicationRecords(ctx, db, delegationIDs, revisions)
	if err != nil {
		return nil, err
	}

	for index := range results {
		if results[index].Err != nil {
			continue
		}
		item := results[index].Query
		loaded, ok := facts.delegations[item.DelegationID]
		if !ok || !contractReaderCanView(loaded, facts.subjects[item.DelegationID], participants, item.Reader) {
			results[index].Err = conversationError("not_found", "delegation_not_found")
			continue
		}
		delegation := loaded.delegation
		results[index].Delegation = delegation
		record, ok := records[contractPublicationBatchKey{owner: loaded.owner, delegation: item.DelegationID, revision: item.Revision}]
		if !ok || record.Agreement.Revision != item.Revision || record.Agreement.Requirements == nil {
			results[index].Err = conversationError("forbidden", "contract_sources_unverified")
			continue
		}
		record.Requirements = *record.Agreement.Requirements
		results[index].Record = record
	}
	return results, nil
}

func contractReaderCanView(loaded conversationAdmissionDelegation, subjects conversationDelegationSubjects, participants map[contractParticipantKey]string, reader agentsdk.ConversationAuthority) bool {
	readerOwner := conversationOwner(reader)
	if loaded.owner == readerOwner {
		return true
	}
	if subjects.execution.Known && conversationOwner(subjects.execution) == readerOwner && loaded.delegation.ExecutionSubject != nil {
		execution := loaded.delegation.ExecutionSubject
		return execution.RuntimeID == reader.RuntimeID && execution.TenantID == reader.TenantID && execution.UserID == reader.UserID
	}
	owner, ok := participants[contractParticipantKey{delegation: loaded.delegation.ID, reader: readerOwner}]
	if !ok || owner != loaded.owner {
		return false
	}
	_, allowed := delegationParticipant(loaded.delegation, reader.UserID, "view")
	return allowed
}

func (s *ConversationStore) loadContractParticipants(ctx context.Context, db conversationDB, delegationIDs, readerOwners map[string]struct{}) (map[contractParticipantKey]string, error) {
	out := make(map[contractParticipantKey]string)
	if len(delegationIDs) == 0 || len(readerOwners) == 0 {
		return out, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
		Columns("link_id", "peer_key", "owner_key").
		Where(query.And(
			query.Equal("link_kind", conversationPeerLinkKindParticipant),
			query.In("link_id", orderedAdmissionValues(delegationIDs)...),
			query.In("peer_key", orderedAdmissionValues(readerOwners)...),
		)).Build()
	if err != nil {
		return nil, fmt.Errorf("build dependency contract participant batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read dependency contract participants batch: %w", err)
	}
	for rows.Next() {
		var delegationID, reader, owner string
		if err = rows.Scan(&delegationID, &reader, &owner); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan dependency contract participant: %w", err), rows)
		}
		key := contractParticipantKey{delegation: delegationID, reader: reader}
		if prior, exists := out[key]; exists && prior != owner {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_ambiguous"), rows)
		}
		out[key] = owner
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish dependency contract participant batch: %w", err)
	}
	return out, nil
}

func (s *ConversationStore) loadContractPublicationRecords(ctx context.Context, db conversationDB, delegationIDs map[string]struct{}, revisions map[int64]struct{}) (map[contractPublicationBatchKey]persistence.ConversationContractPublicationRecord, error) {
	out := make(map[contractPublicationBatchKey]persistence.ConversationContractPublicationRecord)
	subjects := make(map[string]struct{}, len(delegationIDs))
	for id := range delegationIDs {
		subjects[delegationHistorySubject(id, "")] = struct{}{}
	}
	revisionValues := make([]any, 0, len(revisions))
	for revision := range revisions {
		revisionValues = append(revisionValues, revision)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).
		Columns("owner_key", "subject_id", "seq", "payload_json").
		Where(query.And(
			query.Equal("item_kind", conversationItemDelegationAgreement),
			query.In("subject_id", orderedAdmissionValues(subjects)...),
			query.In("seq", revisionValues...),
		)).Build()
	if err != nil {
		return nil, fmt.Errorf("build dependency contract publication batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read dependency contract publications batch: %w", err)
	}
	for rows.Next() {
		var owner, delegationID string
		var revision int64
		var raw []byte
		if err = rows.Scan(&owner, &delegationID, &revision, &raw); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan dependency contract publication: %w", err), rows)
		}
		var agreement agentsdk.ConversationAgreementRevision
		if err = unmarshalDurableJSON(raw, &agreement); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("decode dependency contract publication: %w", err), rows)
		}
		key := contractPublicationBatchKey{owner: owner, delegation: delegationID, revision: revision}
		if _, exists := out[key]; exists {
			return nil, errorsJoinClose(conversationError("conflict", "contract_sources_unverified"), rows)
		}
		out[key] = persistence.ConversationContractPublicationRecord{Agreement: agreement}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish dependency contract publication batch: %w", err)
	}
	return out, nil
}

var _ dataaccess.ConversationContractPublicationBatchReader = (*ConversationStore)(nil)
