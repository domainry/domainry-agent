package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

func (s *ConversationStore) conversationAssignments(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, a sdk.ConversationAuthority) ([]sdk.ConversationDelegationAssignment, error) {
	records, err := s.conversationAssignmentRecords(ctx, db, d, a)
	if err != nil {
		return nil, err
	}
	out := make([]sdk.ConversationDelegationAssignment, len(records))
	for index := range records {
		out[index] = records[index].ConversationDelegationAssignment
	}
	return out, nil
}

func (s *ConversationStore) conversationAssignmentRecords(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, a sdk.ConversationAuthority) ([]conversationAssignmentRecord, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns("seq", "payload_json").Where(delegationHistoryPredicate(conversationOwner(delegationRecordAuthority(d, a)), conversationItemDelegationAssignment, d.ID, "")).OrderBy(query.Ascending("seq")).Limit(17).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	out := []conversationAssignmentRecord{}
	for rows.Next() {
		var sequence int64
		var raw []byte
		var v conversationAssignmentRecord
		if err = rows.Scan(&sequence, &raw); err == nil {
			err = unmarshalDurableJSON(raw, &v)
		}
		if err == nil && v.Number != sequence {
			err = conversationError("conflict", "delegation_assignment_invalid")
		}
		if err != nil {
			break
		}
		out = append(out, v)
	}
	if closeErr := closeConversationRows(rows); err == nil {
		err = closeErr
	} else if closeErr != nil {
		err = errors.Join(err, closeErr)
	}
	if err != nil {
		return nil, err
	}
	if len(out) > 16 {
		return nil, conversationError("conflict", "delegation_assignment_invalid")
	}
	return out, nil
}
func (s *ConversationStore) ConversationDelegationAssignments(ctx context.Context, id string, a sdk.ConversationAuthority) ([]sdk.ConversationDelegationAssignment, error) {
	d, _, err := s.participantDelegation(ctx, s.store.Database(), id, a, "view")
	if err != nil {
		return nil, err
	}
	executor, err := s.delegationExecutionAuthority(ctx, s.store.Database(), d, a)
	if err != nil {
		return nil, err
	}
	records, err := s.conversationAssignmentRecords(ctx, s.store.Database(), d, executor)
	if err != nil {
		return nil, err
	}
	resolved, err := s.resolveAssignmentAuthorities(ctx, s.store.Database(), d, records, executor)
	if err != nil {
		return nil, err
	}
	items := make([]sdk.ConversationDelegationAssignment, len(resolved))
	for index := range resolved {
		items[index] = resolved[index].assignment
		original := resolved[index].authority
		items[index].ExecutionSubject = &sdk.ConversationExecutionSubject{RuntimeID: original.RuntimeID, TenantID: original.TenantID, UserID: original.UserID}
	}
	return items, nil
}
func (s *ConversationStore) insertConversationAssignment(ctx context.Context, tx *sql.Tx, id string, in sdk.ConversationDelegationAssignment, a sdk.ConversationAuthority) error {
	return s.insertConversationAssignmentForExecutor(ctx, tx, id, in, a, a)
}

func (s *ConversationStore) insertConversationAssignmentForExecutor(ctx context.Context, tx *sql.Tx, id string, in sdk.ConversationDelegationAssignment, owner, executor sdk.ConversationAuthority) error {
	if !sameConversationTenant(owner, executor) {
		return conversationError("forbidden", "execution_subject_mismatch")
	}
	original, err := s.assignmentTaskAuthority(ctx, tx, id, in, executor)
	if err != nil {
		return err
	}
	record := conversationAssignmentRecord{ConversationDelegationAssignment: in, ExecutionAuthority: &original}
	d, err := s.ownedConversationDelegation(ctx, tx, id, owner)
	if err != nil {
		return err
	}
	return s.insertDelegationHistory(ctx, tx, conversationItemDelegationAssignment, d, "", in.Number, in.Source, record, owner)
}

type conversationAssignmentRun struct {
	row        conversationRunRow
	assignment resolvedConversationAssignment
}

func assignmentConversationKey(authority sdk.ConversationAuthority, conversationID string) string {
	return conversationOwner(authority) + "\x00" + conversationID
}

func assignmentRunKey(authority sdk.ConversationAuthority, conversationID, runID string) string {
	return assignmentConversationKey(authority, conversationID) + "\x00" + runID
}

func (s *ConversationStore) loadAssignmentRuns(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, assignments []resolvedConversationAssignment) ([]conversationAssignmentRun, error) {
	if len(assignments) == 0 {
		return []conversationAssignmentRun{}, nil
	}
	predicates := make([]query.Predicate, 0, len(assignments))
	requested := make(map[string]resolvedConversationAssignment, len(assignments))
	for _, assignment := range assignments {
		key := assignmentConversationKey(assignment.authority, assignment.assignment.ConversationID)
		if _, duplicate := requested[key]; duplicate {
			return nil, conversationError("conflict", "delegation_assignment_invalid")
		}
		requested[key] = assignment
		predicates = append(predicates, conversationRunScope(assignment.authority, assignment.assignment.ConversationID))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns(conversationRunColumns...).Where(query.Or(predicates...)).
		OrderBy(query.Ascending("created_at"), query.Ascending("run_id")).Limit(129).Build()
	if err != nil {
		return nil, fmt.Errorf("build assignment Runs batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read assignment Runs batch: %w", err)
	}
	grouped := make(map[string][]conversationRunRow, len(assignments))
	total := 0
	for rows.Next() {
		row, scanErr := scanConversationRun(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan assignment Run: %w", scanErr), rows)
		}
		key := assignmentConversationKey(row.Authority, row.Run.ConversationID)
		if _, found := requested[key]; !found {
			return nil, errorsJoinClose(conversationError("forbidden", "execution_subject_mismatch"), rows)
		}
		grouped[key] = append(grouped[key], row)
		total++
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish assignment Runs batch: %w", err)
	}
	if total > 128 {
		return nil, conversationError("bad_request", "delegation_handoff_exceeded")
	}
	out := make([]conversationAssignmentRun, 0, total)
	for _, assignment := range assignments {
		key := assignmentConversationKey(assignment.authority, assignment.assignment.ConversationID)
		for _, row := range grouped[key] {
			if !row.Run.Terminal() {
				return nil, conversationError("conflict", "delegation_still_running")
			}
			if row.Run.BackgroundTask == nil || row.Run.BackgroundTask.DelegationID != d.ID || row.Run.BackgroundTask.TaskID != assignment.assignment.TaskID {
				return nil, conversationError("conflict", "delegation_assignment_invalid")
			}
			out = append(out, conversationAssignmentRun{row: row, assignment: assignment})
		}
	}
	return out, nil
}

func (s *ConversationStore) loadAssignmentTools(ctx context.Context, db conversationDB, runs []conversationAssignmentRun) (map[string][]persistence.ConversationToolExecution, error) {
	out := make(map[string][]persistence.ConversationToolExecution, len(runs))
	if len(runs) == 0 {
		return out, nil
	}
	predicates := make([]query.Predicate, 0, len(runs))
	requested := make(map[string]struct{}, len(runs))
	for _, run := range runs {
		key := assignmentRunKey(run.row.Authority, run.row.Run.ConversationID, run.row.Run.ID)
		requested[key] = struct{}{}
		predicates = append(predicates, query.And(conversationScope(run.row.Authority, run.row.Run.ConversationID), query.Equal("run_id", run.row.Run.ID)))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).
		Columns(conversationToolRecordColumns...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build assignment Tools batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read assignment Tools batch: %w", err)
	}
	for rows.Next() {
		physical, call, scanErr := scanConversationToolRecordWithPhysical(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan assignment Tool: %w", scanErr), rows)
		}
		key := physical.ownerKey + "\x00" + physical.conversationID + "\x00" + physical.runID
		if _, found := requested[key]; !found {
			return nil, errorsJoinClose(conversationError("forbidden", "execution_subject_mismatch"), rows)
		}
		out[key] = append(out[key], call)
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish assignment Tools batch: %w", err)
	}
	for key := range out {
		sort.Slice(out[key], func(i, j int) bool {
			if out[key][i].Step != out[key][j].Step {
				return out[key][i].Step < out[key][j].Step
			}
			return out[key][i].Call.ID < out[key][j].Call.ID
		})
	}
	return out, nil
}

func (s *ConversationStore) prepareDelegationHandoff(ctx context.Context, tx *sql.Tx, d sdk.ConversationDelegation, remainingWork string, a sdk.ConversationAuthority) (sdk.ConversationDelegationHandoff, error) {
	out := sdk.ConversationDelegationHandoff{RemainingWork: remainingWork, Runs: []sdk.ConversationRunReference{}, Effects: []sdk.ConversationDelegationEffect{}}
	var err error
	a, err = s.delegationExecutionAuthority(ctx, tx, d, a)
	if err != nil {
		return out, err
	}
	records, err := s.conversationAssignmentRecords(ctx, tx, d, a)
	if err != nil {
		return out, err
	}
	assignments, err := s.resolveAssignmentAuthorities(ctx, tx, d, records, a)
	if err != nil {
		return out, err
	}
	runs, err := s.loadAssignmentRuns(ctx, tx, d, assignments)
	if err != nil {
		return out, err
	}
	tools, err := s.loadAssignmentTools(ctx, tx, runs)
	if err != nil {
		return out, err
	}
	for _, resolved := range runs {
		run := resolved.row.Run
		out.Runs = append(out.Runs, sdk.ConversationRunReference{ConversationID: run.ConversationID, RunID: run.ID})
		key := assignmentRunKey(resolved.row.Authority, run.ConversationID, run.ID)
		for _, call := range tools[key] {
			if call.Definition.Effect != "write" || call.ReusedFrom != nil {
				continue
			}
			if call.State != "completed" || call.Result == nil || call.Result.Status == "uncertain" {
				return out, conversationError("conflict", "delegation_reconciliation_required")
			}
			resultHash, hashErr := conversationValueHash(call.Result)
			if hashErr != nil {
				return out, fmt.Errorf("hash Conversation Delegation Effect result: %w", hashErr)
			}
			out.Effects = append(out.Effects, sdk.ConversationDelegationEffect{Tool: call.Call.Name, Arguments: call.Call.Arguments, Status: call.Result.Status, Completion: call.Result.Completion, ResourceID: call.Result.ResourceID, Reference: sdk.ConversationResultReference{ConversationID: run.ConversationID, RunID: run.ID, Step: call.Step, CallID: call.Call.ID, SHA256: resultHash}})
		}
	}
	return out, nil
}
func (s *ConversationStore) PrepareConversationDelegationHandoff(ctx context.Context, id string, revision int64, remainingWork string, a sdk.ConversationAuthority) (sdk.ConversationDelegationHandoff, error) {
	var out sdk.ConversationDelegationHandoff
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		d, _, err := s.transferDelegationActor(ctx, tx, id, a)
		if err != nil {
			return err
		}
		if d.Revision != revision {
			return conversationError("conflict", "revision_conflict")
		}
		out, err = s.prepareDelegationHandoff(ctx, tx, d, remainingWork, a)
		return err
	})
	return out, err
}
