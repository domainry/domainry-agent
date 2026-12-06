package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationSourceReleaseWriteChunk = 32

type conversationSourceRunKey struct {
	conversationID string
	runID          string
}

func (s *ConversationStore) sourceRunAuthorities(ctx context.Context, db conversationDB, producer sdk.ConversationAuthority, refs []sdk.ConversationRunReference) (map[conversationSourceRunKey]sdk.ConversationAuthority, error) {
	out, err := s.findSourceRunAuthorities(ctx, db, producer, refs)
	if err != nil {
		return nil, err
	}
	keys := make(map[conversationSourceRunKey]struct{}, len(refs))
	for _, ref := range refs {
		keys[conversationSourceRunKey{conversationID: ref.ConversationID, runID: ref.RunID}] = struct{}{}
	}
	if len(out) != len(keys) {
		return nil, conversationError("not_found", "run_not_found")
	}
	return out, nil
}

func (s *ConversationStore) findSourceRunAuthorities(ctx context.Context, db conversationDB, producer sdk.ConversationAuthority, refs []sdk.ConversationRunReference) (map[conversationSourceRunKey]sdk.ConversationAuthority, error) {
	keys := make(map[conversationSourceRunKey]struct{}, len(refs))
	runIDs := make([]any, 0, len(refs))
	seenRunIDs := make(map[string]struct{}, len(refs))
	for _, ref := range refs {
		key := conversationSourceRunKey{conversationID: ref.ConversationID, runID: ref.RunID}
		keys[key] = struct{}{}
		if _, exists := seenRunIDs[ref.RunID]; !exists {
			seenRunIDs[ref.RunID] = struct{}{}
			runIDs = append(runIDs, ref.RunID)
		}
	}
	if len(keys) == 0 {
		return map[conversationSourceRunKey]sdk.ConversationAuthority{}, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns("owner_key", "conversation_id", "run_id", "runtime_id", "authority_tenant_id", "user_id", "role_key").
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Equal("owner_key", conversationOwner(producer)), query.In("run_id", runIDs...))).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Source run authority batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Source run authorities: %w", err)
	}
	out := make(map[conversationSourceRunKey]sdk.ConversationAuthority, len(keys))
	for rows.Next() {
		var owner, conversationID, runID string
		authority := sdk.ConversationAuthority{Known: true}
		if err = rows.Scan(&owner, &conversationID, &runID, &authority.RuntimeID, &authority.TenantID, &authority.UserID, &authority.RoleKey); err != nil {
			return nil, errors.Join(fmt.Errorf("scan Conversation Source run authority: %w", err), rows.Close())
		}
		key := conversationSourceRunKey{conversationID: conversationID, runID: runID}
		if _, requested := keys[key]; !requested || owner != conversationOwner(authority) || conversationOwner(authority) != conversationOwner(producer) || conversationAuthority(authority) != nil {
			return nil, errors.Join(conversationError("forbidden", "execution_subject_mismatch"), rows.Close())
		}
		if _, duplicate := out[key]; duplicate {
			return nil, errors.Join(conversationError("conflict", "source_run_identity_ambiguous"), rows.Close())
		}
		out[key] = authority
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("finish Conversation Source run authority batch: %w", err)
	}
	return out, nil
}

type preparedConversationSourceRelease struct {
	owner     string
	releaseID string
	release   persistence.ConversationSourceRelease
}

func conversationSourceReleaseInsertStatements(renderer modulehost.Dialect, releases []preparedConversationSourceRelease) ([]harnessSQLStatement, error) {
	return conversationSourceReleaseInsertStatementsWithConflict(renderer, releases, false)
}

func conversationSourceReleaseInsertIgnoreStatements(renderer modulehost.Dialect, releases []preparedConversationSourceRelease) ([]harnessSQLStatement, error) {
	return conversationSourceReleaseInsertStatementsWithConflict(renderer, releases, true)
}

func conversationSourceReleaseInsertStatementsWithConflict(renderer modulehost.Dialect, releases []preparedConversationSourceRelease, ignoreConflict bool) ([]harnessSQLStatement, error) {
	statements := make([]harnessSQLStatement, 0, (len(releases)+conversationSourceReleaseWriteChunk-1)/conversationSourceReleaseWriteChunk)
	for start := 0; start < len(releases); start += conversationSourceReleaseWriteChunk {
		end := min(start+conversationSourceReleaseWriteChunk, len(releases))
		insert := query.NewInsertBuilder(renderer, conversationSourceReleaseTable).Columns(conversationSourceReleaseColumns...)
		for _, item := range releases[start:end] {
			insert.Values(conversationSourceReleaseValues(item.owner, item.releaseID, item.release)...)
		}
		if ignoreConflict {
			insert.OnConflictDoNothing("owner_key", "release_id")
		}
		statement, args, err := insert.Build()
		if err != nil {
			return nil, fmt.Errorf("build Conversation Source release batch insert: %w", err)
		}
		statements = append(statements, harnessSQLStatement{query: statement, args: args})
	}
	return statements, nil
}

func (s *ConversationStore) saveSourceReleases(ctx context.Context, db conversationDB, id, purpose string, producer, reader sdk.ConversationAuthority, refs []sdk.ConversationRunReference) error {
	return s.saveSourceReleasesForReaders(ctx, db, id, purpose, producer, []sdk.ConversationAuthority{reader}, refs)
}

func sourceReleaseBatchKey(owner, releaseID string) string {
	return owner + "\x00" + releaseID
}

// saveSourceReleasesForReaders plans the full readers x references set before
// I/O. It performs one Run authority read, one existing-release read, and
// chunk-bounded multi-row inserts; no reader loop re-enters a single write.
func (s *ConversationStore) saveSourceReleasesForReaders(ctx context.Context, db conversationDB, id, purpose string, producer sdk.ConversationAuthority, readers []sdk.ConversationAuthority, refs []sdk.ConversationRunReference) error {
	if len(refs) == 0 {
		return nil
	}
	if len(readers) == 0 {
		return nil
	}
	uniqueRefs := make([]sdk.ConversationRunReference, 0, len(refs))
	seenRefs := make(map[sdk.ConversationRunReference]struct{}, len(refs))
	for _, ref := range refs {
		if ref.ConversationID == "" || ref.RunID == "" || ref.BeforeStep < 0 || ref.BeforeStep > 257 {
			return conversationError("bad_request", "source_reference_invalid")
		}
		if _, duplicate := seenRefs[ref]; duplicate {
			continue
		}
		seenRefs[ref] = struct{}{}
		uniqueRefs = append(uniqueRefs, ref)
	}
	authorities, err := s.sourceRunAuthorities(ctx, db, producer, uniqueRefs)
	if err != nil {
		return err
	}
	prepared := make([]preparedConversationSourceRelease, 0, len(uniqueRefs)*len(readers))
	preparedKeys := make(map[string]struct{}, cap(prepared))
	for _, ref := range uniqueRefs {
		// Storage ownership is user-scoped. A publication's proof identity
		// comes from the immutable run, including its original selected role,
		// even when another role of that user submits the reference.
		original := authorities[conversationSourceRunKey{conversationID: ref.ConversationID, runID: ref.RunID}]
		if conversationAuthority(original) != nil || conversationOwner(original) != conversationOwner(producer) {
			return conversationError("forbidden", "execution_subject_mismatch")
		}
		// Delivery submissions record their actual publisher even when the
		// original provider and recipient have the same selected role. A later
		// role still needs this proof and current sharing/read authorization;
		// ordinary exact-role access does not depend on the publication.
		for _, reader := range readers {
			if conversationAuthority(reader) != nil || !sameConversationTenant(producer, reader) {
				return conversationError("forbidden", "execution_subject_mismatch")
			}
			if original == reader && purpose != "delivery" {
				continue
			}
			publisher := producer
			release := persistence.ConversationSourceRelease{DelegationID: id, Purpose: purpose, Reference: ref, Producer: original, Publisher: &publisher}
			releaseID, hashErr := conversationValueHash(release)
			if hashErr != nil {
				return fmt.Errorf("hash Conversation Source release: %w", hashErr)
			}
			owner := conversationOwner(reader)
			batchKey := sourceReleaseBatchKey(owner, releaseID)
			if _, duplicate := preparedKeys[batchKey]; duplicate {
				continue
			}
			preparedKeys[batchKey] = struct{}{}
			prepared = append(prepared, preparedConversationSourceRelease{owner: owner, releaseID: releaseID, release: release})
		}
	}
	if len(prepared) == 0 {
		return nil
	}
	releaseIDs, ownerKeys := make(map[string]struct{}), make(map[string]struct{})
	byID := make(map[string]preparedConversationSourceRelease, len(prepared))
	for _, item := range prepared {
		releaseIDs[item.releaseID] = struct{}{}
		ownerKeys[item.owner] = struct{}{}
		byID[sourceReleaseBatchKey(item.owner, item.releaseID)] = item
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationSourceReleaseTable).Columns(conversationSourceReleaseColumns...).
		Where(query.And(query.In("owner_key", orderedAdmissionValues(ownerKeys)...), query.In("release_id", orderedAdmissionValues(releaseIDs)...))).Build()
	if err != nil {
		return fmt.Errorf("build existing Conversation Source release batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read existing Conversation Source releases: %w", err)
	}
	existing := make(map[string]struct{}, len(prepared))
	for rows.Next() {
		owner, releaseID, stored, scanErr := scanConversationSourceRelease(rows)
		if scanErr != nil {
			return errors.Join(scanErr, rows.Close())
		}
		batchKey := sourceReleaseBatchKey(owner, releaseID)
		expected, found := byID[batchKey]
		equal, compareErr := conversationValuesEqual(stored, expected.release)
		if compareErr != nil {
			return errors.Join(fmt.Errorf("compare Conversation Source release %q: %w", releaseID, compareErr), rows.Close())
		}
		if !found || owner != expected.owner || !equal {
			return errors.Join(conversationError("conflict", "source_release_projection_drift"), rows.Close())
		}
		existing[batchKey] = struct{}{}
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("finish existing Conversation Source release batch: %w", err)
	}
	missing := make([]preparedConversationSourceRelease, 0, len(prepared)-len(existing))
	for _, item := range prepared {
		if _, found := existing[sourceReleaseBatchKey(item.owner, item.releaseID)]; !found {
			missing = append(missing, item)
		}
	}
	insertStatements, err := conversationSourceReleaseInsertStatements(s.store.Renderer(), missing)
	if err != nil {
		return err
	}
	for _, statement := range insertStatements {
		if err = conversationExec(ctx, db, statement.query, statement.args, nil); err != nil {
			return fmt.Errorf("insert Conversation Source release batch: %w", err)
		}
	}
	return nil
}

func (s *ConversationStore) saveDelegationContractReleases(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, a sdk.ConversationAuthority) error {
	subjects, _, err := s.delegationSubjects(ctx, tx, d.ID, a)
	if err != nil {
		return err
	}
	refs := append([]sdk.ConversationRunReference{}, d.Requirements.Sources...)
	if d.BriefSource != nil {
		refs = append(refs, *d.BriefSource)
	}
	if d.InputSource != nil {
		refs = append(refs, *d.InputSource)
	}
	// The publishing role is the actual submitting role, not the role frozen
	// when the relationship was first admitted.
	if conversationOwner(a) != conversationOwner(subjects.source) {
		return conversationError("forbidden", "execution_subject_mismatch")
	}
	readers := []sdk.ConversationAuthority{subjects.execution}
	for _, grant := range d.Participants {
		if grant.Revision < 1 {
			continue
		}
		reader := a
		reader.UserID, reader.RoleKey = grant.UserID, ""
		readers = append(readers, reader)
	}
	return s.saveSourceReleasesForReaders(ctx, tx, d.ID, "contract", a, readers, refs)
}

func (s *ConversationStore) saveDelegationDeliveryReleases(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, a sdk.ConversationAuthority) error {
	subjects, _, err := s.delegationSubjects(ctx, tx, d.ID, a)
	if err != nil || d.Delivery == nil {
		return err
	}
	if conversationOwner(a) != conversationOwner(subjects.execution) {
		return conversationError("forbidden", "execution_subject_mismatch")
	}
	// Same-identity delegation can use the caller-scoped subject projection.
	// saveSourceReleases resolves each immutable run's original authority.
	refs := append([]sdk.ConversationRunReference{}, d.Delivery.Evidence...)
	for _, claim := range d.Delivery.Conditions {
		for _, ref := range claim.Receipts {
			refs = append(refs, sdk.ConversationRunReference{ConversationID: ref.ConversationID, RunID: ref.RunID, BeforeStep: ref.Step + 2})
		}
	}
	if d.Verification != nil && d.Verification.Source != nil && d.Verification.ActorID == subjects.execution.UserID {
		refs = append(refs, *d.Verification.Source)
	}
	readers := deliveryReleaseReaders(d, a, subjects.source)
	return s.saveSourceReleasesForReaders(ctx, tx, d.ID, "delivery", a, readers, refs)
}

func (s *ConversationStore) ConversationSourceReleases(ctx context.Context, ref sdk.ConversationRunReference, a sdk.ConversationAuthority) ([]persistence.ConversationSourceRelease, error) {
	if err := conversationAuthority(a); err != nil {
		return nil, err
	}
	prefix := query.Equal("before_step", 0)
	if ref.BeforeStep > 0 {
		prefix = query.Or(prefix, query.GreaterThanOrEqual("before_step", ref.BeforeStep))
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationSourceReleaseTable).Columns(conversationSourceReleaseColumns...).Where(query.And(query.Equal("owner_key", conversationOwner(a)), query.Equal("conversation_id", ref.ConversationID), query.Equal("run_id", ref.RunID), prefix)).OrderBy(query.Ascending("release_id")).Limit(33).Build()
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Database().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	items := []persistence.ConversationSourceRelease{}
	for rows.Next() {
		owner, _, item, scanErr := scanConversationSourceRelease(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		if owner != conversationOwner(a) {
			return nil, errorsJoinClose(conversationError("conflict", "source_release_projection_drift"), rows)
		}
		items = append(items, item)
	}
	if len(items) > 32 {
		return nil, errorsJoinClose(conversationError("unavailable", "source_limit_exceeded"), rows)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *ConversationStore) ConversationSourceReleasesBatch(ctx context.Context, requests []dataaccess.ConversationSourceReleaseQuery) ([]dataaccess.ConversationSourceReleaseResult, error) {
	if len(requests) > conversationSourceSnapshotBatchLimit {
		return nil, conversationError("bad_request", "source_limit_exceeded")
	}
	results := make([]dataaccess.ConversationSourceReleaseResult, len(requests))
	keys := make([]conversationSourceBatchKey, len(requests))
	valid := make([]bool, len(requests))
	unique := make([]conversationSourceBatchKey, 0, len(requests))
	seen := make(map[conversationSourceBatchKey]bool, len(requests))
	for index, request := range requests {
		results[index].Query = request
		key, err := conversationSourceReferenceKey(request.Reference, request.Reader)
		if err != nil {
			results[index].Err = err
			continue
		}
		keys[index], valid[index] = key, true
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}
	if len(unique) == 0 {
		return results, nil
	}
	minimumBefore := make(map[conversationSourceBatchKey]int, len(unique))
	for index, request := range requests {
		if !valid[index] || request.Reference.BeforeStep < 1 {
			continue
		}
		current := minimumBefore[keys[index]]
		if current == 0 || request.Reference.BeforeStep < current {
			minimumBefore[keys[index]] = request.Reference.BeforeStep
		}
	}
	predicates := make([]query.Predicate, 0, len(unique))
	for _, key := range unique {
		prefix := query.Equal("before_step", 0)
		if before := minimumBefore[key]; before > 0 {
			prefix = query.Or(prefix, query.GreaterThanOrEqual("before_step", before))
		}
		predicates = append(predicates, query.And(
			query.Equal("owner_key", key.owner),
			query.Equal("conversation_id", key.conversationID),
			query.Equal("run_id", key.runID),
			prefix,
		))
	}
	maxRows := len(requests) * 33
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationSourceReleaseTable).
		Columns(conversationSourceReleaseColumns...).
		Where(query.Or(predicates...)).
		OrderBy(query.Ascending("owner_key"), query.Ascending("conversation_id"), query.Ascending("run_id"), query.Ascending("release_id")).
		Limit(maxRows + 1).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Source release batch query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Source release batch: %w", err)
	}
	byKey := make(map[conversationSourceBatchKey][]persistence.ConversationSourceRelease, len(unique))
	rowCount := 0
	for rows.Next() {
		owner, _, release, scanErr := scanConversationSourceRelease(rows)
		if scanErr != nil {
			return nil, errors.Join(fmt.Errorf("scan Conversation Source release batch: %w", scanErr), rows.Close())
		}
		rowCount++
		if rowCount > maxRows {
			return nil, errors.Join(conversationError("unavailable", "source_limit_exceeded"), rows.Close())
		}
		key := conversationSourceBatchKey{owner: owner, conversationID: release.Reference.ConversationID, runID: release.Reference.RunID}
		if !seen[key] {
			return nil, errors.Join(conversationError("conflict", "source_release_projection_drift"), rows.Close())
		}
		byKey[key] = append(byKey[key], release)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("finish Conversation Source release batch: %w", err)
	}
	for index, request := range requests {
		results[index].Releases = []persistence.ConversationSourceRelease{}
		if !valid[index] {
			continue
		}
		for _, release := range byKey[keys[index]] {
			before := release.Reference.BeforeStep
			if before != 0 && (request.Reference.BeforeStep == 0 || before < request.Reference.BeforeStep) {
				continue
			}
			results[index].Releases = append(results[index].Releases, release)
			if len(results[index].Releases) > 32 {
				results[index].Releases = nil
				results[index].Err = conversationError("unavailable", "source_limit_exceeded")
				break
			}
		}
	}
	return results, nil
}

var _ persistence.ConversationSourceReleaseRepository = (*ConversationStore)(nil)
var _ dataaccess.ConversationSourceReleaseBatchReader = (*ConversationStore)(nil)
