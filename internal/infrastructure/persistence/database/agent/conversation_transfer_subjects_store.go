package agent

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

type transferReleaseKey struct {
	owner, conversationID, runID string
	beforeStep                   int
}

func newTransferReleaseKey(owner string, ref sdk.ConversationRunReference) transferReleaseKey {
	return transferReleaseKey{owner: owner, conversationID: ref.ConversationID, runID: ref.RunID, beforeStep: ref.BeforeStep}
}

func transferReleasePredicates(requirements map[transferReleaseKey]struct{}) []query.Predicate {
	keys := make([]transferReleaseKey, 0, len(requirements))
	for key := range requirements {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].owner != keys[j].owner {
			return keys[i].owner < keys[j].owner
		}
		if keys[i].conversationID != keys[j].conversationID {
			return keys[i].conversationID < keys[j].conversationID
		}
		if keys[i].runID != keys[j].runID {
			return keys[i].runID < keys[j].runID
		}
		return keys[i].beforeStep < keys[j].beforeStep
	})
	predicates := make([]query.Predicate, 0, len(keys))
	for _, key := range keys {
		predicates = append(predicates, query.And(
			query.Equal("owner_key", key.owner), query.Equal("conversation_id", key.conversationID),
			query.Equal("run_id", key.runID), query.Equal("before_step", key.beforeStep),
		))
	}
	return predicates
}

func (s *ConversationStore) transferDelegationActor(ctx context.Context, db conversationDB, id string, actor sdk.ConversationAuthority) (sdk.ConversationDelegation, sdk.ConversationAuthority, error) {
	d, record, err := s.participantDelegation(ctx, db, id, actor, "manage")
	if err == nil && d.OwnerUserID != actor.UserID && !participantManagement(d, actor) {
		err = conversationError("forbidden", "delegation_actor_invalid")
	}
	return d, record, err
}

// A manager may use an already shared agreement, but cannot publish the
// issuer's private roots on the issuer's behalf. Keep the original release and
// verify the new reader's exact audience again inside the transfer transaction.
func (s *ConversationStore) validateTransferContractPublications(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, reader sdk.ConversationAuthority) error {
	refs := append([]sdk.ConversationRunReference{}, d.Requirements.Sources...)
	for _, ref := range []*sdk.ConversationRunReference{d.BriefSource, d.InputSource} {
		if ref != nil {
			refs = append(refs, *ref)
		}
	}
	owner := delegationRecordAuthority(d, reader)
	if len(refs) == 0 {
		return nil
	}
	authorities, err := s.sourceRunAuthorities(ctx, db, owner, refs)
	if err != nil {
		return err
	}
	requirements := make(map[transferReleaseKey]struct{})
	originals := make(map[transferReleaseKey]sdk.ConversationAuthority)
	for _, ref := range refs {
		original := authorities[conversationSourceRunKey{conversationID: ref.ConversationID, runID: ref.RunID}]
		if original == reader {
			continue
		}
		key := newTransferReleaseKey(conversationOwner(reader), ref)
		requirements[key], originals[key] = struct{}{}, original
	}
	if len(requirements) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationSourceReleaseTable).
		Columns(conversationSourceReleaseColumns...).Where(query.And(
		query.Equal("delegation_id", d.ID), query.Equal("purpose", "contract"), query.Or(transferReleasePredicates(requirements)...),
	)).Limit(len(requirements)*32 + 1).Build()
	if err != nil {
		return fmt.Errorf("build transfer Contract releases batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read transfer Contract releases batch: %w", err)
	}
	counts := make(map[transferReleaseKey]int, len(requirements))
	verified := make(map[transferReleaseKey]bool, len(requirements))
	for rows.Next() {
		ownerKey, _, release, scanErr := scanConversationSourceRelease(rows)
		if scanErr != nil {
			return errorsJoinClose(fmt.Errorf("scan transfer Contract release: %w", scanErr), rows)
		}
		key := newTransferReleaseKey(ownerKey, release.Reference)
		original, needed := originals[key]
		if !needed {
			return errorsJoinClose(conversationError("conflict", "source_release_projection_drift"), rows)
		}
		counts[key]++
		publisher := release.Publisher
		if release.DelegationID == d.ID && release.Purpose == "contract" && release.Producer == original && publisher != nil && conversationAuthority(*publisher) == nil && publisher.RoleKey != "" && conversationOwner(*publisher) == conversationOwner(owner) {
			verified[key] = true
		}
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish transfer Contract releases batch: %w", err)
	}
	for key := range requirements {
		if !verified[key] || counts[key] > 32 {
			return conversationError("forbidden", "delegation_contract_source_unavailable")
		}
	}
	return nil
}

func (s *ConversationStore) transferDelegationSubjects(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, previous conversationDelegationSubjects, executor sdk.ConversationAuthority) error {
	current, found, err := s.delegationSubjects(ctx, tx, d.ID, previous.source)
	if err != nil {
		return err
	}
	if !found {
		return s.saveDelegationSubjects(ctx, tx, d.ID, previous.source, executor, d.CreatedAt)
	}
	if current != previous || current.revision < 1 {
		return conversationError("conflict", "delegation_subject_changed")
	}
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationDelegationSubjectTable).
		Set("execution_owner_key", conversationOwner(executor)).
		Set("execution_user_id", executor.UserID).
		Set("execution_role_key", executor.RoleKey).
		Set("revision", current.revision+1).
		Where(query.And(
			query.Equal("owner_key", conversationOwner(current.source)),
			query.Equal("delegation_id", d.ID),
			query.Equal("execution_owner_key", conversationOwner(current.execution)),
			query.Equal("revision", current.revision),
		)).Build()
	return conversationCAS(ctx, tx, q, args, err)
}

// Current collaboration/Identity/data authorization happens in the service.
// Its publication lookup must still match the transaction's unchanged grants
// and exact original assignment; a withdrawal or grant change advances d.Revision.
func (s *ConversationStore) validateTransferExecutionPublications(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, refs []sdk.ConversationRunReference, actor, executor sdk.ConversationAuthority) error {
	if len(refs) == 0 {
		return nil
	}
	records, err := s.conversationAssignmentRecords(ctx, db, d, actor)
	if err != nil {
		return err
	}
	assignments, err := s.resolveAssignmentAuthorities(ctx, db, d, records, actor)
	if err != nil {
		return err
	}
	authorities := make(map[string]sdk.ConversationAuthority, len(assignments))
	for _, assignment := range assignments {
		conversationID := assignment.assignment.ConversationID
		if _, duplicate := authorities[conversationID]; duplicate {
			return conversationError("conflict", "delegation_assignment_invalid")
		}
		authorities[conversationID] = assignment.authority
	}
	requirements := make(map[transferReleaseKey]struct{})
	originals := make(map[transferReleaseKey]sdk.ConversationAuthority)
	for _, ref := range refs {
		if ref.BeforeStep != 0 {
			return conversationError("forbidden", "delegation_handoff_source_unavailable")
		}
		original, found := authorities[ref.ConversationID]
		if !found {
			return conversationError("conflict", "delegation_assignment_invalid")
		}
		for _, reader := range []sdk.ConversationAuthority{actor, executor} {
			if conversationOwner(reader) == conversationOwner(original) {
				continue // Exact selected-role policy is independently checked by the service.
			}
			if reader.UserID != d.OwnerUserID && (d.ExecutionSubject == nil || reader.UserID != d.ExecutionSubject.UserID) {
				grant, allowed := delegationParticipant(d, reader.UserID, "execution_read")
				if !allowed || !sdk.ParticipantPublisherVerified(grant, d.OwnerUserID, reader) {
					return conversationError("forbidden", "delegation_handoff_source_unavailable")
				}
			}
			key := newTransferReleaseKey(conversationOwner(reader), ref)
			if expected, duplicate := originals[key]; duplicate && expected != original {
				return conversationError("conflict", "delegation_assignment_invalid")
			}
			requirements[key], originals[key] = struct{}{}, original
		}
	}
	if len(requirements) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationSourceReleaseTable).
		Columns(conversationSourceReleaseColumns...).Where(query.And(
		query.Equal("delegation_id", d.ID), query.Equal("purpose", "execution"), query.Or(transferReleasePredicates(requirements)...),
	)).Limit(len(requirements)*32 + 1).Build()
	if err != nil {
		return fmt.Errorf("build transfer Execution releases batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read transfer Execution releases batch: %w", err)
	}
	counts := make(map[transferReleaseKey]int, len(requirements))
	verified := make(map[transferReleaseKey]bool, len(requirements))
	for rows.Next() {
		ownerKey, _, release, scanErr := scanConversationSourceRelease(rows)
		if scanErr != nil {
			return errorsJoinClose(fmt.Errorf("scan transfer Execution release: %w", scanErr), rows)
		}
		key := newTransferReleaseKey(ownerKey, release.Reference)
		original, needed := originals[key]
		if !needed {
			return errorsJoinClose(conversationError("conflict", "source_release_projection_drift"), rows)
		}
		counts[key]++
		publisher := release.Publisher
		if release.DelegationID == d.ID && release.Purpose == "execution" && release.Producer == original && publisher != nil && conversationAuthority(*publisher) == nil && publisher.RoleKey != "" && conversationOwner(*publisher) == conversationOwner(original) {
			verified[key] = true
		}
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish transfer Execution releases batch: %w", err)
	}
	for key := range requirements {
		if !verified[key] || counts[key] > 32 {
			return conversationError("forbidden", "delegation_handoff_source_unavailable")
		}
	}
	return nil
}
