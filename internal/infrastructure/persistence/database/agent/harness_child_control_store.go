package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type harnessChildControlRecord struct {
	request              harness.ChildControlRequest
	requestedChildStatus string
}

// loadHarnessChildControls derives every active descendant control from one
// set read over the physical relation columns. The rows are inserted in the
// same transaction as the terminal parent Journal entry, so process failure
// cannot lose a fail-fast, cancellation or timeout propagation request.
func (s *HarnessCommitStore) loadHarnessChildControls(ctx context.Context, tx *sql.Tx, items []harnessBatchCommitItem) (records []harnessChildControlRecord, returnErr error) {
	parents := make(map[string]harnessBatchCommitItem, len(items))
	predicates := make([]query.Predicate, 0, len(items))
	for _, item := range items {
		after := item.request.Decision.Transition.After
		if !after.Status().Terminal() {
			continue
		}
		key := harnessCommitRunKey(item.request.RunNamespace, item.request.ScopeKey, after.RunID())
		parents[key] = item
		predicates = append(predicates, query.And(
			query.Equal("harness_parent_namespace", item.request.RunNamespace),
			query.Equal("harness_parent_scope_key", item.request.ScopeKey),
			query.Equal("harness_parent_run_id", string(after.RunID())),
		))
	}
	if len(predicates) == 0 {
		return nil, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(
		"run_kind", "scope_key", "run_id", "kernel_status", "harness_parent_row_id",
		"harness_parent_namespace", "harness_parent_scope_key", "harness_parent_run_id", "harness_parent_effect_id",
	).Where(query.And(
		query.Equal("harness_relation_kind", string(harness.RunRelationSupervised)),
		query.Or(predicates...),
	)).OrderBy(
		query.Ascending("harness_parent_namespace"), query.Ascending("harness_parent_scope_key"),
		query.Ascending("harness_parent_run_id"), query.Ascending("created_at"), query.Ascending("run_id"),
	).Limit(len(parents)*1024 + 1).Build()
	if err != nil {
		return nil, fmt.Errorf("build terminal parent active-child control query: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read terminal parent active-child controls: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close terminal parent active-child controls: %w", closeErr))
		}
	}()
	seen := make(map[string]bool)
	for rows.Next() {
		var childNamespace, childScopeKey, childRunID, childStatus string
		var parentNamespace, parentScopeKey, parentRunID, parentEffectID string
		var parentRowID sql.NullInt64
		if err = rows.Scan(
			&childNamespace, &childScopeKey, &childRunID, &childStatus, &parentRowID,
			&parentNamespace, &parentScopeKey, &parentRunID, &parentEffectID,
		); err != nil {
			return nil, fmt.Errorf("scan terminal parent active-child control: %w", err)
		}
		parentKey := harnessCommitRunKey(parentNamespace, parentScopeKey, harness.RunID(parentRunID))
		item, exists := parents[parentKey]
		if !exists || !parentRowID.Valid || parentRowID.Int64 < 1 {
			return nil, harness.ErrCommitInvalid
		}
		childKey := harnessCommitRunKey(childNamespace, childScopeKey, harness.RunID(childRunID))
		if seen[childKey] {
			return nil, harness.ErrCommitInvalid
		}
		seen[childKey] = true
		if _, terminal := harness.ChildTerminalStateFromRunProjection(childStatus); terminal {
			continue
		}
		if !harness.RunStateProjectionActive(childStatus) {
			return nil, fmt.Errorf("child Run %q has invalid control status %q: %w", childRunID, childStatus, harness.ErrCommitInvalid)
		}
		after := item.request.Decision.Transition.After
		if after.Status() == harness.RunStateCompleted {
			return nil, fmt.Errorf("completed parent Run %q still has active child %q: %w", parentRunID, childRunID, harness.ErrCommitInvalid)
		}
		kind, cause, causeErr := harnessParentChildControlCause(after)
		if causeErr != nil {
			return nil, causeErr
		}
		request := harness.ChildControlRequest{
			ParentNamespace: parentNamespace, ParentScopeKey: parentScopeKey, ParentRunID: harness.RunID(parentRunID), ParentEffectID: harness.EffectID(parentEffectID),
			ParentRevision: after.Sequence(), ParentCommitDigest: item.commitDigest,
			ChildNamespace: childNamespace, ChildScopeKey: childScopeKey, ChildRunID: harness.RunID(childRunID),
			Kind: kind, Cause: cause, RequestedAt: item.request.Decision.Transition.OccurredAt,
		}
		if err = request.Validate(); err != nil {
			return nil, err
		}
		records = append(records, harnessChildControlRecord{request: request, requestedChildStatus: childStatus})
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("finish terminal parent active-child control read: %w", err)
	}
	if len(seen) > len(parents)*1024 {
		return nil, harness.ErrCommitInvalid
	}
	return records, nil
}

func harnessParentChildControlCause(state harness.State) (harness.ChildControlKind, harness.EffectFailure, error) {
	switch state.Status() {
	case harness.RunStateCancelled:
		cause, err := harness.NewEffectFailure(harness.FailureClassCanceled, "parent_cancelled")
		return harness.ChildControlCancel, cause, err
	case harness.RunStateFailed:
		if failure := state.Failure(); failure != nil && failure.Class() == harness.FailureClassDeadline {
			cause, err := harness.NewEffectFailure(harness.FailureClassDeadline, "parent_timed_out")
			return harness.ChildControlTimeout, cause, err
		}
		cause, err := harness.NewEffectFailure(harness.FailureClassCanceled, "parent_failed")
		return harness.ChildControlCancel, cause, err
	default:
		return "", harness.EffectFailure{}, harness.ErrCommitInvalid
	}
}

func newHarnessChildControlStatement(renderer modulehost.Dialect, records []harnessChildControlRecord) (harnessSQLStatement, bool, error) {
	if len(records) == 0 {
		return harnessSQLStatement{}, false, nil
	}
	builder := query.NewInsertBuilder(renderer, harnessChildControlTable).Columns(
		"parent_namespace", "parent_scope_key", "parent_run_id", "parent_effect_id", "parent_revision", "parent_commit_digest",
		"child_namespace", "child_scope_key", "child_run_id", "control_kind", "cause_class", "cause_code", "requested_child_status", "requested_at",
		"delivery_status", "delivery_attempts", "next_attempt_at", "claim_token", "claim_expires_at", "delivered_child_revision", "delivered_at",
	)
	for _, record := range records {
		request := record.request
		builder.Values(
			request.ParentNamespace, request.ParentScopeKey, string(request.ParentRunID), string(request.ParentEffectID), int64(request.ParentRevision), string(request.ParentCommitDigest),
			request.ChildNamespace, request.ChildScopeKey, string(request.ChildRunID), string(request.Kind), string(request.Cause.Class()), request.Cause.Code(), record.requestedChildStatus, request.RequestedAt,
			"pending", int64(0), request.RequestedAt, nil, int64(0), int64(0), int64(0),
		)
	}
	statement, args, err := builder.Build()
	if err != nil {
		return harnessSQLStatement{}, false, fmt.Errorf("build child control insert: %w", err)
	}
	return harnessSQLStatement{query: statement, args: args}, true, nil
}

func (s *HarnessCommitStore) insertHarnessChildControls(ctx context.Context, tx *sql.Tx, records []harnessChildControlRecord) error {
	statement, exists, err := newHarnessChildControlStatement(s.store.Renderer(), records)
	if err != nil || !exists {
		return err
	}
	result, err := tx.ExecContext(ctx, statement.query, statement.args...)
	if err != nil {
		return fmt.Errorf("insert child controls: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read child control insert count: %w", err)
	}
	if rows != int64(len(records)) {
		return harness.ErrRevisionConflict
	}
	return nil
}

type harnessChildControlSettlement struct {
	id            int64
	childRevision uint64
	deliveredAt   int64
}

// settleHarnessChildControls acknowledges every pending control whose child
// became terminal in this CommitDecision batch. The set update shares the
// child's Journal and Enterprise projection transaction, so a crash cannot
// report the control delivered before the child state is durable.
func (s *HarnessCommitStore) settleHarnessChildControls(ctx context.Context, tx *sql.Tx, items []harnessBatchCommitItem) (returnErr error) {
	terminal := make(map[string]harnessBatchCommitItem, len(items))
	predicates := make([]query.Predicate, 0, len(items))
	for _, item := range items {
		after := item.request.Decision.Transition.After
		if !after.Status().Terminal() {
			continue
		}
		key := harnessCommitRunKey(item.request.RunNamespace, item.request.ScopeKey, after.RunID())
		terminal[key] = item
		predicates = append(predicates, query.And(
			query.Equal("child_namespace", item.request.RunNamespace),
			query.Equal("child_scope_key", item.request.ScopeKey),
			query.Equal("child_run_id", string(after.RunID())),
		))
	}
	if len(predicates) == 0 {
		return nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessChildControlTable).Columns(
		"id", "child_namespace", "child_scope_key", "child_run_id", "control_kind", "cause_class", "cause_code",
	).Where(query.And(
		query.Or(query.Equal("delivery_status", "pending"), query.Equal("delivery_status", "processing")),
		query.Or(predicates...),
	)).Build()
	if err != nil {
		return fmt.Errorf("build terminal child control settlement query: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read terminal child control settlements: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close terminal child control settlements: %w", closeErr))
		}
	}()
	settlements := make([]harnessChildControlSettlement, 0, len(items))
	seen := make(map[int64]bool)
	for rows.Next() {
		var id int64
		var namespace, scopeKey, runID, kind, failureClass, failureCode string
		if err = rows.Scan(&id, &namespace, &scopeKey, &runID, &kind, &failureClass, &failureCode); err != nil {
			return fmt.Errorf("scan terminal child control settlement: %w", err)
		}
		item, exists := terminal[harnessCommitRunKey(namespace, scopeKey, harness.RunID(runID))]
		cause, causeErr := harness.NewEffectFailure(harness.FailureClass(failureClass), failureCode)
		controlKind := harness.ChildControlKind(kind)
		if !exists || seen[id] || !controlKind.Valid() || causeErr != nil ||
			(controlKind == harness.ChildControlCancel && cause.Class() != harness.FailureClassCanceled) ||
			(controlKind == harness.ChildControlTimeout && cause.Class() != harness.FailureClassDeadline) {
			return harness.ErrCommitInvalid
		}
		seen[id] = true
		after := item.request.Decision.Transition.After
		settlements = append(settlements, harnessChildControlSettlement{id: id, childRevision: after.Sequence(), deliveredAt: after.UpdatedAtUnixMilli()})
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("finish terminal child control settlement read: %w", err)
	}
	if len(settlements) == 0 {
		return nil
	}
	matches := make([]query.Predicate, len(settlements))
	for index, settlement := range settlements {
		matches[index] = query.And(
			query.Equal("id", settlement.id),
			query.Or(query.Equal("delivery_status", "pending"), query.Equal("delivery_status", "processing")),
		)
	}
	builder := query.NewUpdateBuilder(s.store.Renderer(), harnessChildControlTable).
		Set("delivery_status", "delivered").
		Set("claim_token", nil).
		Set("claim_expires_at", int64(0)).
		Set("last_delivery_error_code", nil).
		SetExpression("delivered_child_revision", harnessBatchCase(matches, func(index int) any { return int64(settlements[index].childRevision) }, "delivered_child_revision")).
		SetExpression("delivered_at", harnessBatchCase(matches, func(index int) any { return settlements[index].deliveredAt }, "delivered_at"))
	statement, args, err = builder.Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build terminal child control settlement update: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("settle terminal child controls: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read terminal child control settlement count: %w", err)
	}
	if count != int64(len(settlements)) {
		return harness.ErrRevisionConflict
	}
	return nil
}
