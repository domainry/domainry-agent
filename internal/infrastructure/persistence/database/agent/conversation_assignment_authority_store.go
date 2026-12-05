package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

// Routing proof belongs to the persisted assignment, not the public history
// DTO. A later assignee or reading role must not replace the original executor.
type conversationAssignmentRecord struct {
	sdk.ConversationDelegationAssignment
	ExecutionAuthority *sdk.ConversationAuthority `json:"execution_authority,omitempty"`
}

type resolvedConversationAssignment struct {
	assignment sdk.ConversationDelegationAssignment
	authority  sdk.ConversationAuthority
}

func assignmentTaskKey(owner, taskID string) string {
	return owner + "\x00" + taskID
}

// resolveAssignmentAuthorities validates all immutable assignment proofs with
// one Task set read. Per-record loops below are in-memory validation only.
func (s *ConversationStore) resolveAssignmentAuthorities(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, records []conversationAssignmentRecord, a sdk.ConversationAuthority) ([]resolvedConversationAssignment, error) {
	if len(records) == 0 {
		return []resolvedConversationAssignment{}, nil
	}
	taskIDs := make(map[string]struct{}, len(records))
	for _, record := range records {
		if record.ExecutionAuthority == nil || !sameConversationTenant(delegationRecordAuthority(d, a), *record.ExecutionAuthority) {
			return nil, conversationError("forbidden", "execution_subject_mismatch")
		}
		taskIDs[record.TaskID] = struct{}{}
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).
		Columns(conversationTaskColumns...).
		Where(query.And(conversationTaskKindPredicate(conversationTaskKindTask), query.In("task_id", orderedAdmissionValues(taskIDs)...))).Build()
	if err != nil {
		return nil, fmt.Errorf("build assignment Tasks batch query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read assignment Tasks batch: %w", err)
	}
	tasks := make(map[string]conversationTaskRow, len(records))
	for rows.Next() {
		owner, row, scanErr := scanConversationTaskWithOwner(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan assignment Task: %w", scanErr), rows)
		}
		key := assignmentTaskKey(owner, row.task.ID)
		if _, duplicate := tasks[key]; duplicate {
			return nil, errorsJoinClose(conversationError("conflict", "delegation_assignment_invalid"), rows)
		}
		tasks[key] = row
	}
	if err = closeConversationRows(rows); err != nil {
		return nil, fmt.Errorf("finish assignment Tasks batch: %w", err)
	}

	resolved := make([]resolvedConversationAssignment, len(records))
	for index, record := range records {
		assignment, routing := record.ConversationDelegationAssignment, *record.ExecutionAuthority
		row, found := tasks[assignmentTaskKey(conversationOwner(routing), assignment.TaskID)]
		if !found || conversationAuthority(row.authority) != nil || conversationOwner(row.authority) != conversationOwner(routing) ||
			row.task.DelegationID != d.ID || row.task.ExecutionConversationID != assignment.ConversationID ||
			row.task.Agent == nil || row.task.Agent.ID != assignment.AgentID || row.task.Agent.Revision != assignment.AgentRevision {
			return nil, conversationError("conflict", "delegation_assignment_invalid")
		}
		if row.authority != routing {
			return nil, conversationError("forbidden", "execution_subject_mismatch")
		}
		if assignment.ExecutionSubject != nil && *assignment.ExecutionSubject != (sdk.ConversationExecutionSubject{RuntimeID: row.authority.RuntimeID, TenantID: row.authority.TenantID, UserID: row.authority.UserID}) {
			return nil, conversationError("forbidden", "execution_subject_mismatch")
		}
		resolved[index] = resolvedConversationAssignment{assignment: assignment, authority: row.authority}
	}
	return resolved, nil
}

func (s *ConversationStore) assignmentTaskAuthority(ctx context.Context, db conversationDB, id string, assignment sdk.ConversationDelegationAssignment, routing sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	if conversationAuthority(routing) != nil {
		return sdk.ConversationAuthority{}, conversationError("forbidden", "execution_subject_mismatch")
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationTaskTable).Columns(conversationTaskColumns...).Where(conversationTaskPredicate(conversationOwner(routing), assignment.TaskID)).Build()
	if err != nil {
		return sdk.ConversationAuthority{}, err
	}
	row, err := scanConversationTask(db.QueryRowContext(ctx, q, args...))
	if err != nil {
		return sdk.ConversationAuthority{}, err
	}
	if conversationAuthority(row.authority) != nil || conversationOwner(row.authority) != conversationOwner(routing) || row.task.DelegationID != id || row.task.ExecutionConversationID != assignment.ConversationID || row.task.Agent == nil || row.task.Agent.ID != assignment.AgentID || row.task.Agent.Revision != assignment.AgentRevision {
		return sdk.ConversationAuthority{}, conversationError("conflict", "delegation_assignment_invalid")
	}
	return row.authority, nil
}

func (s *ConversationStore) assignmentExecutionAuthority(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, assignment sdk.ConversationDelegationAssignment, a sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	owner := delegationRecordAuthority(d, a)
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationItemTable).Columns("payload_json").Where(query.And(
		delegationHistoryPredicate(conversationOwner(owner), conversationItemDelegationAssignment, d.ID, ""),
		query.Equal("seq", assignment.Number),
	)).Build()
	if err != nil {
		return sdk.ConversationAuthority{}, err
	}
	var raw []byte
	var record conversationAssignmentRecord
	err = db.QueryRowContext(ctx, q, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return sdk.ConversationAuthority{}, conversationError("conflict", "delegation_assignment_invalid")
	} else if err != nil {
		return sdk.ConversationAuthority{}, err
	} else {
		if err := unmarshalDurableJSON(raw, &record); err != nil {
			return sdk.ConversationAuthority{}, err
		}
		storedAssignment, expectedAssignment := record.ConversationDelegationAssignment, assignment
		storedAssignment.ExecutionSubject = nil // This public field is projected from the private task proof.
		expectedAssignment.ExecutionSubject = nil
		equal, compareErr := conversationValuesEqual(storedAssignment, expectedAssignment)
		if compareErr != nil {
			return sdk.ConversationAuthority{}, fmt.Errorf("compare Conversation Delegation assignment fact: %w", compareErr)
		}
		if !equal {
			return sdk.ConversationAuthority{}, conversationError("conflict", "delegation_assignment_invalid")
		}
	}
	if record.ExecutionAuthority == nil {
		return sdk.ConversationAuthority{}, conversationError("conflict", "delegation_assignment_invalid")
	}
	routing := *record.ExecutionAuthority
	if !sameConversationTenant(owner, routing) {
		return sdk.ConversationAuthority{}, conversationError("forbidden", "execution_subject_mismatch")
	}
	original, err := s.assignmentTaskAuthority(ctx, db, d.ID, assignment, routing)
	if err != nil {
		return sdk.ConversationAuthority{}, err
	}
	if original != *record.ExecutionAuthority {
		return sdk.ConversationAuthority{}, conversationError("forbidden", "execution_subject_mismatch")
	}
	if assignment.ExecutionSubject != nil && *assignment.ExecutionSubject != (sdk.ConversationExecutionSubject{RuntimeID: original.RuntimeID, TenantID: original.TenantID, UserID: original.UserID}) {
		return sdk.ConversationAuthority{}, conversationError("forbidden", "execution_subject_mismatch")
	}
	return original, nil
}

func (s *ConversationStore) assignmentRunAuthority(ctx context.Context, db conversationDB, d sdk.ConversationDelegation, conversationID string, a sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	assignments, err := s.conversationAssignments(ctx, db, d, a)
	if err != nil {
		return sdk.ConversationAuthority{}, err
	}
	for _, assignment := range assignments {
		if assignment.ConversationID == conversationID {
			return s.assignmentExecutionAuthority(ctx, db, d, assignment, a)
		}
	}
	return sdk.ConversationAuthority{}, conversationError("conflict", "delegation_assignment_invalid")
}
