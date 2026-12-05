package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

// These authorities route storage for an already admitted delegation. They
// never replace the caller passed to application or host policy evaluation.
type conversationDelegationSubjects struct {
	source    sdk.ConversationAuthority
	execution sdk.ConversationAuthority
	revision  int64
}

var conversationDelegationSubjectProjectionColumns = []string{
	"owner_key", "execution_owner_key", "revision", "runtime_id", "tenant_id",
	"source_user_id", "source_role_key", "execution_user_id", "execution_role_key",
}

type conversationDelegationSubjectProjection struct {
	sourceOwner, executionOwner       string
	revision                          int64
	runtimeID, tenantID               string
	sourceUserID, sourceRoleKey       string
	executionUserID, executionRoleKey string
}

func (projection *conversationDelegationSubjectProjection) scanDestinations() []any {
	return []any{
		&projection.sourceOwner, &projection.executionOwner, &projection.revision,
		&projection.runtimeID, &projection.tenantID,
		&projection.sourceUserID, &projection.sourceRoleKey,
		&projection.executionUserID, &projection.executionRoleKey,
	}
}

func (projection conversationDelegationSubjectProjection) subjects() (conversationDelegationSubjects, error) {
	out := conversationDelegationSubjects{
		source: sdk.ConversationAuthority{
			Known: true, RuntimeID: projection.runtimeID, TenantID: projection.tenantID,
			UserID: projection.sourceUserID, RoleKey: projection.sourceRoleKey,
		},
		execution: sdk.ConversationAuthority{
			Known: true, RuntimeID: projection.runtimeID, TenantID: projection.tenantID,
			UserID: projection.executionUserID, RoleKey: projection.executionRoleKey,
		},
		revision: projection.revision,
	}
	if out.revision < 1 || conversationAuthority(out.source) != nil || conversationAuthority(out.execution) != nil ||
		!sameConversationTenant(out.source, out.execution) || conversationOwner(out.source) != projection.sourceOwner ||
		conversationOwner(out.execution) != projection.executionOwner {
		return conversationDelegationSubjects{}, conversationError("forbidden", "execution_subject_mismatch")
	}
	return out, nil
}

func scanConversationDelegationSubjects(row rowScanner) (conversationDelegationSubjects, error) {
	var projection conversationDelegationSubjectProjection
	if err := row.Scan(projection.scanDestinations()...); err != nil {
		return conversationDelegationSubjects{}, err
	}
	return projection.subjects()
}

func sameConversationTenant(a, b sdk.ConversationAuthority) bool {
	return a.RuntimeID == b.RuntimeID && a.TenantID == b.TenantID
}

func delegationRecordAuthority(d sdk.ConversationDelegation, a sdk.ConversationAuthority) sdk.ConversationAuthority {
	if d.OwnerUserID != "" {
		a.UserID = d.OwnerUserID
	}
	return a
}

func (s *ConversationStore) delegationSubjects(ctx context.Context, db conversationDB, id string, a sdk.ConversationAuthority) (conversationDelegationSubjects, bool, error) {
	out := conversationDelegationSubjects{source: a, execution: a}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationDelegationSubjectTable).Columns(conversationDelegationSubjectProjectionColumns...).Where(query.And(query.Equal("delegation_id", id), query.Or(query.Equal("owner_key", conversationOwner(a)), query.Equal("execution_owner_key", conversationOwner(a))))).Build()
	if err != nil {
		return out, false, err
	}
	stored, scanErr := scanConversationDelegationSubjects(db.QueryRowContext(ctx, q, args...))
	if errors.Is(scanErr, sql.ErrNoRows) {
		return out, false, nil
	} else if scanErr != nil {
		return out, false, scanErr
	}
	out = stored
	if !sameConversationTenant(a, out.source) || !sameConversationTenant(a, out.execution) {
		return conversationDelegationSubjects{}, false, conversationError("forbidden", "execution_subject_mismatch")
	}
	return out, true, nil
}

func (s *ConversationStore) executionDelegation(ctx context.Context, db conversationDB, id string, a sdk.ConversationAuthority) (sdk.ConversationDelegation, error) {
	subjects, found, err := s.delegationSubjects(ctx, db, id, a)
	if err != nil {
		return sdk.ConversationDelegation{}, err
	}
	if !found || conversationOwner(subjects.execution) != conversationOwner(a) {
		return sdk.ConversationDelegation{}, conversationError("not_found", "delegation_not_found")
	}
	d, err := s.ownedConversationDelegation(ctx, db, id, subjects.source)
	if err != nil {
		return d, err
	}
	if d.ExecutionSubject == nil || *d.ExecutionSubject != (sdk.ConversationExecutionSubject{RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: a.UserID}) {
		return sdk.ConversationDelegation{}, conversationError("not_found", "delegation_not_found")
	}
	return d, nil
}

func (s *ConversationStore) saveDelegationSubjects(ctx context.Context, tx *sql.Tx, id string, source, execution sdk.ConversationAuthority, createdAt time.Time) error {
	if conversationAuthority(source) != nil || conversationAuthority(execution) != nil || !sameConversationTenant(source, execution) {
		return conversationError("forbidden", "execution_subject_mismatch")
	}
	if source == execution {
		return nil
	}
	q, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationDelegationSubjectTable).Columns(
		"owner_key", "delegation_id", "execution_owner_key", "revision", "runtime_id", "tenant_id",
		"source_user_id", "source_role_key", "execution_user_id", "execution_role_key", "created_at",
	).Values(
		conversationOwner(source), id, conversationOwner(execution), 1, source.RuntimeID, source.TenantID,
		source.UserID, source.RoleKey, execution.UserID, execution.RoleKey, createdAt.UnixMilli(),
	).Build()
	return conversationExec(ctx, tx, q, args, err)
}

func delegationMessageScope(d sdk.ConversationDelegation, a sdk.ConversationAuthority) query.Predicate {
	owner := delegationRecordAuthority(d, a)
	users := query.Equal("owner_key", conversationOwner(owner))
	if d.ExecutionSubject != nil {
		executor := sdk.ConversationAuthority{RuntimeID: d.ExecutionSubject.RuntimeID, TenantID: d.ExecutionSubject.TenantID, UserID: d.ExecutionSubject.UserID}
		users = query.Or(users, query.Equal("owner_key", conversationOwner(executor)))
	}
	return query.And(users, query.Equal("delegation_id", d.ID))
}

func (s *ConversationStore) delegationMessageAuthority(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, conversationID string, fallback sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	subjects, err := s.delegationAuthorities(ctx, db, d, delegationRecordAuthority(d, fallback))
	if err != nil {
		return sdk.ConversationAuthority{}, err
	}
	switch conversationID {
	case d.SourceConversationID:
		return subjects.source, nil
	case d.ConversationID:
		return subjects.execution, nil
	default:
		return sdk.ConversationAuthority{}, conversationError("forbidden", "agent_message_recipient_invalid")
	}
}

func (s *ConversationStore) executionDelegations(ctx context.Context, a sdk.ConversationAuthority) ([]sdk.ConversationDelegation, error) {
	return s.executionDelegationsFrom(ctx, s.store.Database(), a)
}

func (s *ConversationStore) executionDelegationsFrom(ctx context.Context, db conversationDB, a sdk.ConversationAuthority) ([]sdk.ConversationDelegation, error) {
	columns := append([]string{"delegation_id"}, conversationDelegationSubjectProjectionColumns...)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationDelegationSubjectTable).
		Columns(columns...).
		Where(query.Equal("execution_owner_key", conversationOwner(a))).
		OrderBy(query.Descending("created_at"), query.Descending("delegation_id")).Limit(101).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, 101)
	subjects := make(map[string]conversationDelegationSubjects)
	for rows.Next() {
		var id string
		var projection conversationDelegationSubjectProjection
		destinations := append([]any{&id}, projection.scanDestinations()...)
		if err = rows.Scan(destinations...); err != nil {
			return nil, errorsJoinClose(err, rows)
		}
		if _, duplicate := subjects[id]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_subject_ambiguous"), rows)
		}
		subject, subjectErr := projection.subjects()
		if subjectErr != nil || projection.executionOwner != conversationOwner(a) {
			return nil, errorsJoinClose(conversationError("forbidden", "execution_subject_mismatch"), rows)
		}
		subjects[id] = subject
		ids = append(ids, id)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish execution Delegation subjects: %w", err)
	}
	if len(ids) == 0 {
		return []sdk.ConversationDelegation{}, nil
	}
	values := make([]any, len(ids))
	for index := range ids {
		values[index] = ids[index]
	}
	delegationColumns := append([]string{"owner_key"}, conversationDelegationProjectionColumns...)
	q, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).
		Columns(delegationColumns...).Where(query.And(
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
		subject, requested := subjects[id]
		if !requested || owner != conversationOwner(subject.source) {
			continue
		}
		if _, duplicate := delegations[id]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_ambiguous"), rows)
		}
		delegation, projectionErr := projection.delegation()
		if projectionErr != nil {
			err = projectionErr
			return nil, errorsJoinClose(fmt.Errorf("decode execution Delegation %s: %w", id, err), rows)
		}
		if delegation.OwnerUserID != subject.source.UserID || delegation.ExecutionSubject == nil || *delegation.ExecutionSubject != (sdk.ConversationExecutionSubject{RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: a.UserID}) {
			return nil, errorsJoinClose(conversationError("not_found", "delegation_not_found"), rows)
		}
		delegations[id] = delegation
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish execution Delegations: %w", err)
	}
	out := make([]sdk.ConversationDelegation, 0, len(ids))
	for _, id := range ids {
		delegation, found := delegations[id]
		if !found {
			return nil, conversationError("not_found", "delegation_not_found")
		}
		out = append(out, delegation)
	}
	return out, nil
}

func (s *ConversationStore) delegationExecutionAuthority(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, a sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	subjects, err := s.delegationAuthorities(ctx, db, d, delegationRecordAuthority(d, a))
	return subjects.execution, err
}

func (s *ConversationStore) ConversationDelegationAuthorities(ctx context.Context, id string, a sdk.ConversationAuthority) (persistence.ConversationDelegationAuthorities, error) {
	if err := conversationAuthority(a); err != nil {
		return persistence.ConversationDelegationAuthorities{}, err
	}
	d, _, err := s.participantDelegation(ctx, s.store.Database(), id, a, "manage")
	if err != nil {
		return persistence.ConversationDelegationAuthorities{}, err
	}
	subjects, err := s.delegationAuthorities(ctx, s.store.Database(), d, delegationRecordAuthority(d, a))
	return persistence.ConversationDelegationAuthorities{Issuer: subjects.source, Executor: subjects.execution}, err
}

// Resolve immutable admission identities inside the caller's transaction as
// well as on reads. A notice's routing header is never execution authority.
func (s *ConversationStore) delegationAuthorities(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, a sdk.ConversationAuthority) (conversationDelegationSubjects, error) {
	subjects, found, err := s.delegationSubjects(ctx, db, d.ID, a)
	if err != nil {
		return conversationDelegationSubjects{}, err
	}
	if !found {
		// Same-identity/legacy assignments have no separate subject mapping.
		// Their original task authority is immutable; a new reading role must
		// not become the original executor or publisher by virtue of ownership.
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(delegationRecordAuthority(d, a)), d.TaskID)).Build()
		if err != nil {
			return conversationDelegationSubjects{}, err
		}
		row, err := scanConversationTask(db.QueryRowContext(ctx, q, args...))
		if err != nil {
			return conversationDelegationSubjects{}, err
		}
		if row.task.DelegationID != d.ID || row.task.ExecutionConversationID != d.ConversationID || conversationAuthority(row.authority) != nil || conversationOwner(row.authority) != conversationOwner(a) {
			return conversationDelegationSubjects{}, conversationError("forbidden", "execution_subject_mismatch")
		}
		subjects.source, subjects.execution = row.authority, row.authority
		if d.SourceRunID != "" {
			run, err := s.runRow(ctx, db, d.SourceConversationID, d.SourceRunID, subjects.source)
			if err != nil {
				return conversationDelegationSubjects{}, err
			}
			if conversationAuthority(run.Authority) != nil || conversationOwner(run.Authority) != conversationOwner(subjects.source) {
				return conversationDelegationSubjects{}, conversationError("forbidden", "execution_subject_mismatch")
			}
			subjects.source = run.Authority
		}
	}
	return subjects, nil
}

func (s *ConversationStore) ConversationDelegationTask(ctx context.Context, id string, a sdk.ConversationAuthority) (sdk.ConversationTask, error) {
	d, _, err := s.participantDelegation(ctx, s.store.Database(), id, a, "manage")
	if err != nil {
		return sdk.ConversationTask{}, err
	}
	executor, err := s.delegationExecutionAuthority(ctx, s.store.Database(), d, a)
	if err != nil {
		return sdk.ConversationTask{}, err
	}
	return s.ConversationTask(ctx, d.TaskID, executor)
}

var _ persistence.ConversationDelegationExecutionRepository = (*ConversationStore)(nil)
