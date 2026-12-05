package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

const backgroundLaunchBatchSize = 64

type backgroundLaunchCursor struct {
	createdAt int64
	id        int64
	set       bool
}

type backgroundLaunchCandidate struct {
	row       conversationTaskRow
	createdAt int64
}

type backgroundLaunchResolvedCandidate struct {
	task         agentsdk.ConversationTask
	authority    agentsdk.ConversationAuthority
	conversation agentsdk.Conversation
	delegation   *agentsdk.ConversationDelegation
}

type conversationAdmissionConversation struct {
	owner        string
	conversation agentsdk.Conversation
}

type conversationAdmissionDelegation struct {
	owner      string
	delegation agentsdk.ConversationDelegation
}

type conversationAdmissionRunKey struct {
	owner          string
	conversationID string
	runID          string
}

type conversationAdmissionFactBatch struct {
	subjects      map[string]conversationDelegationSubjects
	delegations   map[string]conversationAdmissionDelegation
	conversations map[string]conversationAdmissionConversation
	runs          map[conversationAdmissionRunKey]conversationRunRow
}

type backgroundLaunchBatch struct {
	candidates []backgroundLaunchCandidate
	facts      conversationAdmissionFactBatch
}

type backgroundLaunchBatchReader struct {
	store *ConversationStore
}

type conversationAdmissionFactReader struct {
	store *ConversationStore
}

func newBackgroundLaunchBatchReader(store *ConversationStore) *backgroundLaunchBatchReader {
	return &backgroundLaunchBatchReader{store: store}
}

func newConversationAdmissionFactBatch() conversationAdmissionFactBatch {
	return conversationAdmissionFactBatch{
		subjects:      map[string]conversationDelegationSubjects{},
		delegations:   map[string]conversationAdmissionDelegation{},
		conversations: map[string]conversationAdmissionConversation{},
		runs:          map[conversationAdmissionRunKey]conversationRunRow{},
	}
}

func newConversationAdmissionFactReader(store *ConversationStore) *conversationAdmissionFactReader {
	return &conversationAdmissionFactReader{store: store}
}

// Read loads one keyset page and all of its related facts in fixed query
// stages. Candidate count changes row volume, never the number of SQL calls.
func (reader *backgroundLaunchBatchReader) Read(ctx context.Context, db conversationDB, runtimeID string, cursor backgroundLaunchCursor) (backgroundLaunchBatch, backgroundLaunchCursor, bool, error) {
	batch := backgroundLaunchBatch{
		facts: newConversationAdmissionFactBatch(),
	}
	if reader == nil || reader.store == nil || db == nil {
		return batch, cursor, true, conversationError("unavailable", "background_batch_reader_required")
	}

	rowsRead, next, exhausted, err := reader.readCandidates(ctx, db, runtimeID, cursor)
	if err != nil {
		return batch, cursor, true, err
	}
	for _, candidate := range rowsRead {
		if backgroundLaunchCandidateEligible(candidate.row, runtimeID) {
			batch.candidates = append(batch.candidates, candidate)
		}
	}
	if len(batch.candidates) == 0 {
		return batch, next, exhausted, nil
	}
	if err := reader.loadFacts(ctx, db, &batch); err != nil {
		return backgroundLaunchBatch{}, cursor, true, err
	}
	return batch, next, exhausted, nil
}

func (reader *backgroundLaunchBatchReader) readCandidates(ctx context.Context, db conversationDB, runtimeID string, cursor backgroundLaunchCursor) ([]backgroundLaunchCandidate, backgroundLaunchCursor, bool, error) {
	predicate := query.And(
		conversationTaskKindPredicate(conversationTaskKindTask),
		query.Equal("runtime_id", runtimeID),
		query.Equal("status", agentsdk.ConversationTaskStatusQueued),
	)
	if cursor.set {
		predicate = query.And(predicate, query.Or(
			query.GreaterThan("created_at", cursor.createdAt),
			query.And(query.Equal("created_at", cursor.createdAt), query.GreaterThan("id", cursor.id)),
		))
	}
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationTaskTable).
		Columns(conversationTaskColumns...).Where(predicate).
		OrderBy(query.Ascending("created_at"), query.Ascending("id")).
		Limit(backgroundLaunchBatchSize).Build()
	if err != nil {
		return nil, cursor, true, fmt.Errorf("build background candidate keyset query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, cursor, true, fmt.Errorf("read background candidate keyset page: %w", err)
	}
	candidates := make([]backgroundLaunchCandidate, 0, backgroundLaunchBatchSize)
	for rows.Next() {
		candidate, scanErr := scanBackgroundLaunchCandidate(rows)
		if scanErr != nil {
			return nil, cursor, true, errorsJoinClose(scanErr, rows)
		}
		candidates = append(candidates, candidate)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, cursor, true, fmt.Errorf("finish background candidate keyset page: %w", err)
	}
	if len(candidates) == 0 {
		return candidates, cursor, true, nil
	}
	last := candidates[len(candidates)-1]
	next := backgroundLaunchCursor{createdAt: last.createdAt, id: last.row.id, set: true}
	return candidates, next, len(candidates) < backgroundLaunchBatchSize, nil
}

func scanBackgroundLaunchCandidate(row interface{ Scan(...any) error }) (backgroundLaunchCandidate, error) {
	rowValue, err := scanConversationTask(row)
	if err != nil {
		return backgroundLaunchCandidate{}, fmt.Errorf("scan background candidate: %w", err)
	}
	candidate := backgroundLaunchCandidate{row: rowValue, createdAt: rowValue.createdAt}
	if candidate.row.id <= 0 {
		return candidate, fmt.Errorf("scan background candidate: invalid physical row id %d", candidate.row.id)
	}
	return candidate, nil
}

func backgroundLaunchCandidateEligible(candidate conversationTaskRow, runtimeID string) bool {
	task, authority := candidate.task, candidate.authority
	if task.ExternalExecution != nil {
		return false
	}
	if conversationAuthority(authority) != nil || authority.RuntimeID != runtimeID || task.Status != agentsdk.ConversationTaskStatusQueued || task.SourceConversationID == "" || !validStoredConversationBusinessEvent(task) || task.BusinessEvent != nil && (task.BusinessEvent.Execution.TenantID != authority.TenantID || task.BusinessEvent.Execution.UserID != authority.UserID || task.BusinessEvent.Execution.RoleKey != authority.RoleKey) || candidate.schedule == nil && task.BusinessEvent == nil && task.DelegationID == "" && task.SourceRunID == "" {
		return false
	}
	return candidate.schedule == nil || scheduledConversationStoreKey(candidate.schedule.PlanID) && scheduledConversationStoreKey(candidate.schedule.SchedulerRunID) && !candidate.schedule.ScheduledFor.IsZero()
}

func (reader *backgroundLaunchBatchReader) loadFacts(ctx context.Context, db conversationDB, batch *backgroundLaunchBatch) error {
	factReader := newConversationAdmissionFactReader(reader.store)
	delegationIDs := map[string]struct{}{}
	for _, candidate := range batch.candidates {
		if candidate.row.task.DelegationID != "" {
			delegationIDs[candidate.row.task.DelegationID] = struct{}{}
		}
	}
	if err := factReader.loadDelegationSubjects(ctx, db, orderedAdmissionValues(delegationIDs), &batch.facts); err != nil {
		return err
	}
	if err := factReader.loadDelegations(ctx, db, orderedAdmissionValues(delegationIDs), &batch.facts); err != nil {
		return err
	}

	conversationIDs := map[string]struct{}{}
	runIDs := map[string]struct{}{}
	for _, candidate := range batch.candidates {
		task := candidate.row.task
		conversationIDs[task.SourceConversationID] = struct{}{}
		if task.ExecutionConversationID != "" {
			conversationIDs[task.ExecutionConversationID] = struct{}{}
		}
		if task.SourceRunID != "" {
			runIDs[task.SourceRunID] = struct{}{}
		}
	}
	if err := factReader.loadConversations(ctx, db, orderedAdmissionValues(conversationIDs), &batch.facts); err != nil {
		return err
	}
	return factReader.loadRuns(ctx, db, orderedAdmissionValues(runIDs), &batch.facts)
}

func (reader *conversationAdmissionFactReader) loadDelegationSubjects(ctx context.Context, db conversationDB, ids []any, facts *conversationAdmissionFactBatch) error {
	if len(ids) == 0 {
		return nil
	}
	columns := append([]string{"delegation_id"}, conversationDelegationSubjectProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationDelegationSubjectTable).
		Columns(columns...).
		Where(query.In("delegation_id", ids...)).Build()
	if err != nil {
		return fmt.Errorf("build background delegation subjects batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read background delegation subjects batch: %w", err)
	}
	for rows.Next() {
		var id string
		var projection conversationDelegationSubjectProjection
		destinations := append([]any{&id}, projection.scanDestinations()...)
		if err = rows.Scan(destinations...); err != nil {
			return errorsJoinClose(fmt.Errorf("scan background delegation subject: %w", err), rows)
		}
		if _, exists := facts.subjects[id]; exists {
			return errorsJoinClose(conversationError("conflict", "delegation_subject_ambiguous"), rows)
		}
		subjects, subjectErr := projection.subjects()
		if subjectErr != nil {
			return errorsJoinClose(fmt.Errorf("decode physical authorities for delegation %s: %w", id, subjectErr), rows)
		}
		facts.subjects[id] = subjects
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish background delegation subjects batch: %w", err)
	}
	return nil
}

func (reader *conversationAdmissionFactReader) loadDelegations(ctx context.Context, db conversationDB, ids []any, facts *conversationAdmissionFactBatch) error {
	if len(ids) == 0 {
		return nil
	}
	columns := append([]string{"owner_key"}, conversationDelegationProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), conversationPeerLinkTable).
		Columns(columns...).
		Where(query.And(query.Equal("link_kind", conversationPeerLinkKindDelegation), query.Equal("peer_key", ""), query.In("link_id", ids...))).Build()
	if err != nil {
		return fmt.Errorf("build background delegations batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read background delegations batch: %w", err)
	}
	for rows.Next() {
		var owner string
		var projection conversationDelegationProjection
		destinations := append([]any{&owner}, projection.scanDestinations()...)
		if err = rows.Scan(destinations...); err != nil {
			return errorsJoinClose(fmt.Errorf("scan background delegation: %w", err), rows)
		}
		id := projection.id
		if _, exists := facts.delegations[id]; exists {
			return errorsJoinClose(conversationError("conflict", "delegation_ambiguous"), rows)
		}
		delegation, projectionErr := projection.delegation()
		if projectionErr != nil {
			err = projectionErr
			return errorsJoinClose(fmt.Errorf("decode background delegation %s: %w", id, err), rows)
		}
		facts.delegations[id] = conversationAdmissionDelegation{owner: owner, delegation: delegation}
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish background delegations batch: %w", err)
	}
	return nil
}

func (reader *conversationAdmissionFactReader) loadConversations(ctx context.Context, db conversationDB, ids []any, facts *conversationAdmissionFactBatch) error {
	if len(ids) == 0 {
		return nil
	}
	columns := append([]string{"owner_key"}, conversationProjectionColumns...)
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), "_agent_conversations").
		Columns(columns...).Where(query.In("conversation_id", ids...)).Build()
	if err != nil {
		return fmt.Errorf("build background conversations batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read background conversations batch: %w", err)
	}
	for rows.Next() {
		var owner string
		conversation, _, scanErr := scanConversationProjection(rows, &owner)
		if scanErr != nil {
			err = scanErr
			return errorsJoinClose(fmt.Errorf("scan background conversation: %w", err), rows)
		}
		id := conversation.ID
		if _, exists := facts.conversations[id]; exists {
			return errorsJoinClose(conversationError("conflict", "conversation_identity_ambiguous"), rows)
		}
		facts.conversations[id] = conversationAdmissionConversation{owner: owner, conversation: conversation}
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish background conversations batch: %w", err)
	}
	return nil
}

func (reader *conversationAdmissionFactReader) loadRuns(ctx context.Context, db conversationDB, ids []any, facts *conversationAdmissionFactBatch) error {
	if len(ids) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(reader.store.store.Renderer(), agentRunTable).
		Columns(conversationRunColumns...).Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.In("run_id", ids...))).Build()
	if err != nil {
		return fmt.Errorf("build background source runs batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read background source runs batch: %w", err)
	}
	for rows.Next() {
		run, scanErr := scanConversationRun(rows)
		if scanErr != nil {
			return errorsJoinClose(fmt.Errorf("scan background source Run: %w", scanErr), rows)
		}
		key := conversationAdmissionRunKey{owner: conversationOwner(run.Authority), conversationID: run.Run.ConversationID, runID: run.Run.ID}
		if _, exists := facts.runs[key]; exists {
			return errorsJoinClose(conversationError("conflict", "source_run_identity_ambiguous"), rows)
		}
		facts.runs[key] = run
	}
	if err = closeConversationRows(rows); err != nil {
		return fmt.Errorf("finish background source runs batch: %w", err)
	}
	return nil
}

func (batch backgroundLaunchBatch) Resolve(candidate backgroundLaunchCandidate) (backgroundLaunchResolvedCandidate, bool, error) {
	task, authority := candidate.row.task, candidate.row.authority
	sourceAuthority := authority
	if task.DelegationID != "" {
		if subjects, found := batch.facts.subjects[task.DelegationID]; found {
			if conversationOwner(authority) != conversationOwner(subjects.execution) {
				return backgroundLaunchResolvedCandidate{}, false, conversationError("forbidden", "execution_subject_mismatch")
			}
			sourceAuthority = subjects.source
		}
	}
	sourceRecord, found := batch.facts.conversations[task.SourceConversationID]
	if !found || sourceRecord.owner != conversationOwner(sourceAuthority) {
		return backgroundLaunchResolvedCandidate{}, false, nil
	}
	resolved := backgroundLaunchResolvedCandidate{task: task, authority: authority, conversation: sourceRecord.conversation}
	if task.DelegationID != "" {
		record, found := batch.facts.delegations[task.DelegationID]
		if !found || record.owner != conversationOwner(sourceAuthority) {
			return backgroundLaunchResolvedCandidate{}, false, conversationError("not_found", "delegation_not_found")
		}
		delegation := record.delegation
		delegation.OwnerUserID = sourceAuthority.UserID
		if delegation.Status != "accepted" || delegation.TaskID != task.ID {
			return backgroundLaunchResolvedCandidate{}, false, nil
		}
		if task.Agent == nil || task.Agent.ID != delegation.ToAgentID || task.Brief == nil || task.Brief.Version != delegation.Brief.Version || task.ExecutionConversationID != delegation.ConversationID {
			return backgroundLaunchResolvedCandidate{}, false, conversationError("conflict", "delegation_task_invalid")
		}
		executionRecord, found := batch.facts.conversations[task.ExecutionConversationID]
		if !found || executionRecord.owner != conversationOwner(authority) {
			return backgroundLaunchResolvedCandidate{}, false, conversationError("not_found", "not_found")
		}
		resolved.conversation = executionRecord.conversation
		resolved.delegation = &delegation
	}
	if resolved.conversation.ActiveRunID != "" {
		return backgroundLaunchResolvedCandidate{}, false, nil
	}
	if task.SourceRunID != "" {
		key := conversationAdmissionRunKey{owner: conversationOwner(sourceAuthority), conversationID: task.SourceConversationID, runID: task.SourceRunID}
		if _, found := batch.facts.runs[key]; !found {
			return backgroundLaunchResolvedCandidate{}, false, conversationError("not_found", "run_not_found")
		}
	}
	return resolved, true, nil
}

func orderedAdmissionValues(values map[string]struct{}) []any {
	ordered := make([]string, 0, len(values))
	for value := range values {
		ordered = append(ordered, value)
	}
	sort.Strings(ordered)
	out := make([]any, len(ordered))
	for index := range ordered {
		out[index] = ordered[index]
	}
	return out
}

func errorsJoinClose(err error, rows *sql.Rows) error {
	closeErr := rows.Close()
	if closeErr == nil {
		return err
	}
	return errors.Join(err, fmt.Errorf("close rows: %w", closeErr))
}

func closeConversationRows(rows *sql.Rows) error {
	iterationErr := rows.Err()
	closeErr := rows.Close()
	if iterationErr != nil && closeErr != nil {
		return errors.Join(fmt.Errorf("iterate rows: %w", iterationErr), fmt.Errorf("close rows: %w", closeErr))
	}
	if iterationErr != nil {
		return iterationErr
	}
	return closeErr
}
