package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func delegationParticipant(d sdk.ConversationDelegation, user, operation string) (sdk.ConversationDelegationParticipant, bool) {
	for _, grant := range d.Participants {
		if grant.UserID == user && grant.Revision > 0 && slices.Contains(grant.Operations, operation) {
			return grant, true
		}
	}
	return sdk.ConversationDelegationParticipant{}, false
}

func participantManagement(d sdk.ConversationDelegation, a sdk.ConversationAuthority) bool {
	grant, found := delegationParticipant(d, a.UserID, "manage")
	return found && sdk.ParticipantPublisherVerified(grant, d.OwnerUserID, a)
}

// Resolve the physical record owner only after an explicit indexed grant.
// The resulting authority is confined to repository reads/message storage;
// it must never replace the actor passed to application/Identity/tool policy.
func (s *ConversationStore) participantDelegation(ctx context.Context, db conversationDB, id string, a sdk.ConversationAuthority, operation string) (sdk.ConversationDelegation, sdk.ConversationAuthority, error) {
	d, err := s.conversationDelegation(ctx, db, id, a)
	var coded *sdk.Error
	if err == nil || !errors.As(err, &coded) || coded.Code != "agent.conversation.delegation_not_found" {
		return d, delegationRecordAuthority(d, a), err
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("owner_key", "owner_user_id").Where(query.And(query.Equal("link_kind", conversationPeerLinkKindParticipant), query.Equal("peer_key", conversationOwner(a)), query.Equal("link_id", id))).Build()
	if err != nil {
		return d, a, err
	}
	var ownerKey, user string
	if err = db.QueryRowContext(ctx, q, args...).Scan(&ownerKey, &user); errors.Is(err, sql.ErrNoRows) {
		return d, a, conversationError("not_found", "delegation_not_found")
	} else if err != nil {
		return d, a, err
	}
	record := sdk.ConversationAuthority{Known: true, RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: user}
	if conversationOwner(record) != ownerKey {
		return d, a, conversationError("not_found", "delegation_not_found")
	}
	d, err = s.conversationDelegation(ctx, db, id, record)
	if err != nil {
		return d, a, err
	}
	if _, allowed := delegationParticipant(d, a.UserID, operation); !allowed {
		return sdk.ConversationDelegation{}, a, conversationError("not_found", "delegation_not_found")
	}
	return d, record, nil
}

func (s *ConversationStore) participantDelegations(ctx context.Context, a sdk.ConversationAuthority) ([]sdk.ConversationDelegation, error) {
	return s.participantDelegationsFrom(ctx, s.store.Database(), a)
}

func (s *ConversationStore) participantDelegationsFrom(ctx context.Context, db conversationDB, a sdk.ConversationAuthority) ([]sdk.ConversationDelegation, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
		Columns("link_id", "owner_key", "owner_user_id").
		Where(query.And(query.Equal("link_kind", conversationPeerLinkKindParticipant), query.Equal("peer_key", conversationOwner(a)))).
		OrderBy(query.Descending("created_at"), query.Descending("link_id")).Limit(101).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, 101)
	owners := make(map[string]string)
	ownerUsers := make(map[string]string)
	for rows.Next() {
		var id, owner, ownerUser string
		if err = rows.Scan(&id, &owner, &ownerUser); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if _, duplicate := owners[id]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_participant_ambiguous"), rows)
		}
		recordAuthority := sdk.ConversationAuthority{Known: true, RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: ownerUser}
		if conversationAuthority(recordAuthority) != nil || conversationOwner(recordAuthority) != owner {
			return nil, errorsJoinClose(conversationError("not_found", "delegation_not_found"), rows)
		}
		owners[id], ownerUsers[id] = owner, ownerUser
		ids = append(ids, id)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Participant Delegation grants: %w", err)
	}
	if len(ids) == 0 {
		return []sdk.ConversationDelegation{}, nil
	}
	values := make([]any, len(ids))
	for index := range ids {
		values[index] = ids[index]
	}
	columns := append([]string{"owner_key"}, conversationDelegationProjectionColumns...)
	q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
		Columns(columns...).Where(query.And(
		query.Equal("link_kind", conversationPeerLinkKindDelegation), query.Equal("peer_key", ""), query.In("link_id", values...),
	)).Build()
	if err != nil {
		return nil, err
	}
	rows, err = db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	delegations := make(map[string]sdk.ConversationDelegation, len(ids))
	for rows.Next() {
		var owner string
		var projection conversationDelegationProjection
		destinations := append([]any{&owner}, projection.scanDestinations()...)
		if err = rows.Scan(destinations...); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		id := projection.id
		expectedOwner, requested := owners[id]
		if !requested || owner != expectedOwner {
			continue
		}
		if _, duplicate := delegations[id]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_ambiguous"), rows)
		}
		delegation, projectionErr := projection.delegation()
		if projectionErr != nil {
			err = projectionErr
			return nil, errorsJoinClose(fmt.Errorf("decode Participant Delegation %s: %w", id, err), rows)
		}
		if delegation.OwnerUserID != ownerUsers[id] {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_projection_drift"), rows)
		}
		if _, allowed := delegationParticipant(delegation, a.UserID, "view"); allowed {
			delegations[id] = delegation
		}
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish Participant Delegations: %w", err)
	}
	out := make([]sdk.ConversationDelegation, 0, len(ids))
	for _, id := range ids {
		if delegation, found := delegations[id]; found {
			out = append(out, delegation)
		}
	}
	return out, nil
}

func validParticipantInputs(in []sdk.ConversationDelegationParticipantInput, owner string) bool {
	users := []string{}
	for _, input := range in {
		users = append(users, input.UserID)
		if len(input.Operations) == 0 || len(input.Operations) > len(sdk.ConversationParticipantOperations()) || !slices.Contains(input.Operations, "view") {
			return false
		}
		seen := map[string]bool{}
		for _, op := range input.Operations {
			if !slices.Contains(sdk.ConversationParticipantOperations(), op) || seen[op] {
				return false
			}
			seen[op] = true
		}
	}
	return validateAgentSharingUsers(users, owner) == nil
}

func (s *ConversationStore) SetConversationDelegationParticipants(ctx context.Context, id string, in sdk.ConversationDelegationUpdate, a sdk.ConversationAuthority) (sdk.ConversationDelegation, error) {
	var out sdk.ConversationDelegation
	if in.Action != "set_participants" || in.Participants == nil || !validParticipantInputs(*in.Participants, a.UserID) || !personalMemoryKey(in.ClientID) || in.ExpectedRevision < 1 {
		return out, conversationError("bad_request", "delegation_participants_invalid")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(a); err != nil {
			return err
		}
		if len(*in.Participants) > 0 && (a.RoleKey == "" || len(a.RoleKey) > 255 || strings.TrimSpace(a.RoleKey) != a.RoleKey || strings.ContainsAny(a.RoleKey, "\x00\r\n\t")) {
			return conversationError("bad_request", "participant_publisher_required")
		}
		if err := s.validatePeerMutation(ctx, tx, in.ToolRequest, a); err != nil {
			return err
		}
		key := conversationStringsHash("delegation-update", id, in.ClientID)
		if replay, err := s.collaborationReplay(ctx, tx, a, key, in, &out); err != nil || replay {
			return err
		}
		if err := s.lockConversationTenantCapacity(ctx, tx, a); err != nil {
			return err
		}
		var err error
		out, err = s.ownedConversationDelegation(ctx, tx, id, a)
		if err != nil {
			return err
		}
		if out.Revision != in.ExpectedRevision {
			return conversationError("conflict", "revision_conflict")
		}
		out.ParticipantsRevision++
		grants := []sdk.ConversationDelegationParticipant{}
		publicationReaders := []sdk.ConversationAuthority{}
		deliveryReaders := []sdk.ConversationAuthority{}
		executionReaders := []sdk.ConversationAuthority{}
		for _, input := range *in.Participants {
			publicationNeeded := sdk.ParticipantGrantNeedsPublication(out, input, a)
			if publicationNeeded {
				reader := a
				reader.UserID, reader.RoleKey = input.UserID, ""
				publicationReaders = append(publicationReaders, reader)
				if slices.Contains(input.Operations, "delivery_read") {
					deliveryReaders = append(deliveryReaders, reader)
				}
				if slices.Contains(input.Operations, "execution_read") {
					executionReaders = append(executionReaders, reader)
				}
			}
			operations := append([]string{}, input.Operations...)
			sort.Strings(operations)
			publisher := a
			grant := sdk.ConversationDelegationParticipant{UserID: input.UserID, Operations: operations, Revision: out.ParticipantsRevision, Publisher: &publisher}
			if old, ok := delegationParticipant(out, input.UserID, "view"); ok && !publicationNeeded {
				// Reducing scope revokes access without republishing the retained
				// agreement under a different role or guessing a legacy publisher.
				grant.Publisher = old.Publisher
				if slices.Equal(old.Operations, operations) {
					grant.Revision = old.Revision
				}
			}
			grants = append(grants, grant)
		}
		if len(publicationReaders) > 0 {
			contract, contractErr := s.contractPublicationRecord(ctx, tx, out, max(1, out.AgreementRevision), a)
			if contractErr != nil {
				return contractErr
			}
			if err := s.saveSourceReleasesForReaders(ctx, tx, out.ID, "contract", a, publicationReaders, contract.SourceReferences()); err != nil {
				return err
			}
		}
		if err := s.shareParticipantDeliveryHistoryForReaders(ctx, tx, out, a, deliveryReaders); err != nil {
			return err
		}
		if len(executionReaders) > 0 {
			releases, publicationErr := s.executionPublications(ctx, tx, out, a)
			if publicationErr != nil {
				return publicationErr
			}
			refs := make([]sdk.ConversationRunReference, 0, len(releases))
			for _, release := range releases {
				refs = append(refs, release.Reference)
			}
			if err := s.shareParticipantPublishedRootsForReaders(ctx, tx, out, "execution", a, executionReaders, refs); err != nil {
				return err
			}
		}
		sort.Slice(grants, func(i, j int) bool { return grants[i].UserID < grants[j].UserID })
		out.Participants = grants
		out.Revision++
		out.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
		q, args, err := query.NewDeleteBuilder(s.store.Renderer(), conversationPeerLinkTable).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindParticipant), query.Equal("owner_key", conversationOwner(a)), query.Equal("link_id", id))).Build()
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return err
		}
		if len(grants) > 0 {
			insert := query.NewInsertBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("link_kind", "owner_key", "link_id", "peer_key", "scope_key", "owner_user_id", "revision", "created_at", "updated_at", "payload_json")
			for _, grant := range grants {
				viewer := sdk.ConversationAuthority{RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: grant.UserID}
				insert.Values(conversationPeerLinkKindParticipant, conversationOwner(a), id, conversationOwner(viewer), id, a.UserID, grant.Revision, out.CreatedAt.UnixMilli(), out.UpdatedAt.UnixMilli(), conversationJSONParam(grant))
			}
			q, args, err = insert.Build()
			if err = conversationExec(ctx, tx, q, args, err); err != nil {
				return err
			}
		}
		if err := s.saveConversationDelegation(ctx, tx, out, in.ExpectedRevision, a); err != nil {
			return err
		}
		if err := s.supersedePeerMessages(ctx, tx, out, a); err != nil {
			return err
		}
		return s.saveCollaborationMutation(ctx, tx, a, key, in, out)
	})
	return out, err
}

var _ persistence.ConversationDelegationParticipantRepository = (*ConversationStore)(nil)

func (s *ConversationStore) lockConversationParticipantGrant(ctx context.Context, tx *sql.Tx, m sdk.ConversationAgentMessage, a sdk.ConversationAuthority) error {
	viewer := sdk.ConversationAuthority{RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: m.ParticipantUserID}
	d, err := s.conversationDelegation(ctx, tx, m.DelegationID, a)
	if err != nil {
		return err
	}
	builder := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Columns("revision").Where(query.And(query.Equal("link_kind", conversationPeerLinkKindParticipant), query.Equal("owner_key", conversationOwner(delegationRecordAuthority(d, a))), query.Equal("link_id", m.DelegationID), query.Equal("peer_key", conversationOwner(viewer)), query.Equal("revision", m.ParticipantRevision)))
	if profile := s.store.Profile(); profile != nil && profile.Capabilities().RowLock {
		var err error
		builder, err = profile.ApplyClaimLock(builder, false)
		if err != nil {
			return err
		}
	}
	q, args, err := builder.Build()
	if err != nil {
		return err
	}
	var revision int64
	err = tx.QueryRowContext(ctx, q, args...).Scan(&revision)
	if errors.Is(err, sql.ErrNoRows) {
		return conversationError("conflict", "revision_conflict")
	}
	return err
}

// The receiving owner can discard a still-pending participant message after
// the host has rejected its current sender policy. Already consumed input and
// original text remain immutable audit evidence.
func (s *ConversationStore) SupersedeConversationParticipantMessage(ctx context.Context, id string, a sdk.ConversationAuthority) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := conversationAuthority(a); err != nil {
			return err
		}
		p := query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("message_id", id), query.Equal("delivery_status", peerMessageDeliveryPending))
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationAgentMessageTable).Columns("participant_user_id", "sender_user_id").Where(p).Build()
		if err != nil {
			return err
		}
		var participantUserID, senderUserID string
		if err = tx.QueryRowContext(ctx, q, args...).Scan(&participantUserID, &senderUserID); errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}
		if participantUserID == "" && senderUserID == "" {
			return conversationError("bad_request", "delegation_participants_invalid")
		}
		reason := "participant_access_revoked"
		if participantUserID == "" {
			reason = "sender_access_revoked"
		}
		q, args, err = query.NewUpdateBuilder(s.store.Renderer(), conversationAgentMessageTable).
			Set("superseded", true).Set("delivery_status", peerMessageDeliverySuperseded).Set("terminal_code", reason).Where(p).Build()
		return conversationCAS(ctx, tx, q, args, err)
	})
}
