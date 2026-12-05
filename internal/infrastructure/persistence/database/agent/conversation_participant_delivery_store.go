package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func participantDeliveryReading(d sdk.ConversationDelegation, a sdk.ConversationAuthority) bool {
	grant, found := delegationParticipant(d, a.UserID, "delivery_read")
	return found && sdk.ParticipantPublisherVerified(grant, d.OwnerUserID, a)
}

func deliveryReleaseReaders(d sdk.ConversationDelegation, publisher sdk.ConversationAuthority, initial ...sdk.ConversationAuthority) []sdk.ConversationAuthority {
	readers := append([]sdk.ConversationAuthority(nil), initial...)
	for _, grant := range d.Participants {
		if !sdk.ParticipantPublisherVerified(grant, d.OwnerUserID, publisher) || !slices.Contains(grant.Operations, "delivery_read") {
			continue
		}
		reader := publisher
		reader.UserID, reader.RoleKey = grant.UserID, ""
		readers = append(readers, reader)
	}
	return readers
}

// The issuer may relay only sources already explicitly published to it in
// this delivery. Keep the original publisher and provider; an issuer grant
// never manufactures another user's publication or execution identity.
func (s *ConversationStore) shareParticipantDeliveryRoots(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, publisher, reader sdk.ConversationAuthority, refs []sdk.ConversationRunReference) error {
	return s.shareParticipantPublishedRoots(ctx, tx, d, "delivery", publisher, reader, refs)
}

func (s *ConversationStore) shareParticipantPublishedRoots(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, purpose string, publisher, reader sdk.ConversationAuthority, refs []sdk.ConversationRunReference) error {
	return s.shareParticipantPublishedRootsForReaders(ctx, tx, d, purpose, publisher, []sdk.ConversationAuthority{reader}, refs)
}

func (s *ConversationStore) shareParticipantPublishedRootsForReaders(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, purpose string, publisher sdk.ConversationAuthority, readers []sdk.ConversationAuthority, refs []sdk.ConversationRunReference) error {
	if len(readers) == 0 || len(refs) == 0 {
		return nil
	}
	for _, reader := range readers {
		if conversationAuthority(reader) != nil || !sameConversationTenant(publisher, reader) {
			return conversationError("forbidden", "execution_subject_mismatch")
		}
	}
	seen := map[sdk.ConversationRunReference]struct{}{}
	uniqueRefs := make([]sdk.ConversationRunReference, 0, len(refs))
	for _, ref := range refs {
		if _, duplicate := seen[ref]; duplicate {
			continue
		}
		if ref.ConversationID == "" || ref.RunID == "" || ref.BeforeStep < 0 || ref.BeforeStep > 257 {
			return conversationError("bad_request", "source_reference_invalid")
		}
		seen[ref] = struct{}{}
		uniqueRefs = append(uniqueRefs, ref)
	}
	if len(uniqueRefs) == 0 {
		return nil
	}
	local, err := s.findSourceRunAuthorities(ctx, tx, publisher, uniqueRefs)
	if err != nil {
		return err
	}
	direct, relayed := make([]sdk.ConversationRunReference, 0, len(uniqueRefs)), make([]sdk.ConversationRunReference, 0, len(uniqueRefs))
	for _, ref := range uniqueRefs {
		_, owned := local[conversationSourceRunKey{conversationID: ref.ConversationID, runID: ref.RunID}]
		if owned && purpose != "execution" {
			direct = append(direct, ref)
		} else {
			relayed = append(relayed, ref)
		}
	}
	if err = s.saveSourceReleasesForReaders(ctx, tx, d.ID, purpose, publisher, readers, direct); err != nil {
		return err
	}
	if len(relayed) == 0 {
		return nil
	}
	type relayRunKey struct{ conversationID, runID string }
	requested := make(map[relayRunKey][]sdk.ConversationRunReference)
	predicates := make([]query.Predicate, 0, len(relayed))
	seenRuns := make(map[relayRunKey]struct{})
	for _, ref := range relayed {
		key := relayRunKey{conversationID: ref.ConversationID, runID: ref.RunID}
		requested[key] = append(requested[key], ref)
		if _, duplicate := seenRuns[key]; !duplicate {
			seenRuns[key] = struct{}{}
			predicates = append(predicates, query.And(query.Equal("conversation_id", ref.ConversationID), query.Equal("run_id", ref.RunID)))
		}
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationSourceReleaseTable).
		Columns(conversationSourceReleaseColumns...).Where(query.And(
		query.Equal("owner_key", conversationOwner(publisher)), query.Equal("delegation_id", d.ID),
		query.Equal("purpose", purpose), query.Or(predicates...),
	)).OrderBy(query.Ascending("release_id")).Limit(len(relayed)*32 + 1).Build()
	if err != nil {
		return fmt.Errorf("build participant Source relay batch query: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read participant Source relay batch: %w", err)
	}
	counts := make(map[sdk.ConversationRunReference]int, len(relayed))
	prepared := make([]preparedConversationSourceRelease, 0, len(relayed)*len(readers))
	preparedKeys := make(map[string]struct{})
	for rows.Next() {
		owner, _, release, scanErr := scanConversationSourceRelease(rows)
		if scanErr != nil {
			return errorsJoinClose(fmt.Errorf("scan participant Source relay: %w", scanErr), rows)
		}
		if owner != conversationOwner(publisher) || release.Purpose != purpose || release.DelegationID != d.ID || release.Publisher == nil ||
			release.Producer.RuntimeID != publisher.RuntimeID || release.Producer.TenantID != publisher.TenantID ||
			release.Publisher.UserID != release.Producer.UserID || conversationAuthority(release.Producer) != nil || conversationAuthority(*release.Publisher) != nil {
			return errorsJoinClose(conversationError("conflict", "source_release_projection_drift"), rows)
		}
		for _, ref := range requested[relayRunKey{conversationID: release.Reference.ConversationID, runID: release.Reference.RunID}] {
			if release.Reference.BeforeStep != 0 && release.Reference.BeforeStep < ref.BeforeStep {
				continue
			}
			counts[ref]++
			relay := release
			relay.Reference = ref
			releaseID, hashErr := conversationValueHash(relay)
			if hashErr != nil {
				return errorsJoinClose(fmt.Errorf("hash participant Conversation Source release: %w", hashErr), rows)
			}
			for _, reader := range readers {
				owner := conversationOwner(reader)
				batchKey := sourceReleaseBatchKey(owner, releaseID)
				if _, duplicate := preparedKeys[batchKey]; !duplicate {
					preparedKeys[batchKey] = struct{}{}
					prepared = append(prepared, preparedConversationSourceRelease{owner: owner, releaseID: releaseID, release: relay})
				}
			}
		}
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish participant Source relay batch: %w", err)
	}
	for _, ref := range relayed {
		if counts[ref] == 0 {
			return conversationError("forbidden", "source_publisher_unverified")
		}
		if counts[ref] > 32 {
			return conversationError("unavailable", "source_limit_exceeded")
		}
	}
	statements, err := conversationSourceReleaseInsertIgnoreStatements(s.store.Renderer(), prepared)
	if err != nil {
		return err
	}
	for _, item := range statements {
		if err = conversationExec(ctx, tx, item.query, item.args, nil); err != nil {
			return fmt.Errorf("insert participant Source relay batch: %w", err)
		}
	}
	return nil
}

func (s *ConversationStore) shareParticipantDeliveryHistory(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, publisher, reader sdk.ConversationAuthority) error {
	return s.shareParticipantDeliveryHistoryForReaders(ctx, tx, d, publisher, []sdk.ConversationAuthority{reader})
}

func (s *ConversationStore) shareParticipantDeliveryHistoryForReaders(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, publisher sdk.ConversationAuthority, readers []sdk.ConversationAuthority) error {
	if len(readers) == 0 {
		return nil
	}
	refs := []sdk.ConversationRunReference{}
	if d.Delivery != nil {
		record := sdk.ConversationDeliveryRecord{Delivery: *d.Delivery}
		if d.Verification != nil {
			record.Verification = *d.Verification
		}
		refs = append(refs, record.SourceReferences()...)
	}
	// A grant covers submitted history; collect it in the same transaction as
	// the current grant/revision. Arbitrary private execution is never queried.
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns("payload_json").Where(delegationHistoryPredicate(conversationOwner(publisher), conversationItemDelegationDelivery, d.ID, "")).Build()
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		var raw []byte
		var record sdk.ConversationDeliveryRecord
		if err = rows.Scan(&raw); err == nil {
			err = unmarshalDurableJSON(raw, &record)
		}
		if err != nil {
			break
		}
		refs = append(refs, record.SourceReferences()...)
	}
	if closeErr := closeConversationRows(rows); err == nil {
		err = closeErr
	} else if closeErr != nil {
		err = fmt.Errorf("read participant Delivery history: %w", errors.Join(err, closeErr))
	}
	if err != nil {
		return fmt.Errorf("finish participant Delivery history: %w", err)
	}
	return s.shareParticipantPublishedRootsForReaders(ctx, tx, d, "delivery", publisher, readers, refs)
}

func (s *ConversationStore) publishDeliveryToParticipants(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, publisher sdk.ConversationAuthority, refs []sdk.ConversationRunReference) error {
	readers := deliveryReleaseReaders(d, publisher)
	return s.saveSourceReleasesForReaders(ctx, tx, d.ID, "delivery", publisher, readers, refs)
}
