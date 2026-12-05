package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-foundation/entityid"
	"github.com/domainry/domainry-orm/query"
)

type taskChildControlRow struct {
	id      int64
	request harness.ChildControlRequest
}

func (s *AgentTaskRunStore) ClaimPendingTaskChildControls(ctx context.Context, now time.Time, lease time.Duration, limit int) (candidates []enterprisetask.ChildControlCandidate, worked bool, returnErr error) {
	if s == nil || s.store == nil || s.harnessCommits == nil || now.IsZero() || lease < time.Second || lease > 5*time.Minute || limit < 1 || limit > 100 {
		return nil, false, fmt.Errorf("Task child control claim is invalid")
	}
	now = now.UTC()
	token, err := entityid.New("cclaim")
	if err != nil {
		return nil, false, fmt.Errorf("generate Task child control claim token: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return nil, false, fmt.Errorf("begin Task child control claim: %w", err)
	}
	defer rollbackSQLTransaction(tx, "Task child control claim", &returnErr)
	eligible := query.Or(
		query.And(query.Equal("delivery_status", "pending"), query.LessThanOrEqual("next_attempt_at", now.UnixMilli())),
		query.And(query.Equal("delivery_status", "processing"), query.LessThanOrEqual("claim_expires_at", now.UnixMilli())),
	)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessChildControlTable).Columns(
		"id", "parent_namespace", "parent_scope_key", "parent_run_id", "parent_effect_id", "parent_revision", "parent_commit_digest",
		"child_namespace", "child_scope_key", "child_run_id", "control_kind", "cause_class", "cause_code", "requested_at",
	).Where(query.And(query.Equal("child_namespace", enterprisetask.RunNamespace), eligible)).
		OrderBy(query.Ascending("next_attempt_at"), query.Ascending("requested_at"), query.Ascending("id")).Limit(limit).Build()
	if err != nil {
		return nil, false, fmt.Errorf("build pending Task child control claim: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, false, fmt.Errorf("read pending Task child controls: %w", err)
	}
	claimed := make([]taskChildControlRow, 0, limit)
	for rows.Next() {
		var row taskChildControlRow
		var parentRunID, parentEffectID, parentDigest, childRunID, kind, failureClass, failureCode string
		var parentRevision int64
		if err = rows.Scan(
			&row.id,
			&row.request.ParentNamespace, &row.request.ParentScopeKey, &parentRunID, &parentEffectID, &parentRevision, &parentDigest,
			&row.request.ChildNamespace, &row.request.ChildScopeKey, &childRunID, &kind, &failureClass, &failureCode, &row.request.RequestedAt,
		); err != nil {
			return nil, false, errorsJoinClose(fmt.Errorf("scan pending Task child control: %w", err), rows)
		}
		if parentRevision < 1 {
			return nil, false, errorsJoinClose(harness.ErrCommitInvalid, rows)
		}
		cause, causeErr := harness.NewEffectFailure(harness.FailureClass(failureClass), failureCode)
		if causeErr != nil {
			return nil, false, errorsJoinClose(fmt.Errorf("rebuild Task child control cause: %w", causeErr), rows)
		}
		row.request.ParentRunID, row.request.ParentEffectID = harness.RunID(parentRunID), harness.EffectID(parentEffectID)
		row.request.ParentRevision, row.request.ParentCommitDigest = uint64(parentRevision), harness.Digest(parentDigest)
		row.request.ChildRunID, row.request.Kind, row.request.Cause = harness.RunID(childRunID), harness.ChildControlKind(kind), cause
		if err = row.request.Validate(); err != nil {
			return nil, false, errorsJoinClose(err, rows)
		}
		claimed = append(claimed, row)
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()
	if rowsErr != nil || closeErr != nil {
		return nil, false, errors.Join(rowsErr, closeErr)
	}
	if len(claimed) == 0 {
		if err = tx.Commit(); err != nil {
			return nil, false, fmt.Errorf("commit empty Task child control claim: %w", err)
		}
		return nil, false, nil
	}
	ids := make([]any, len(claimed))
	identities := make([]harnessRunIdentity, len(claimed))
	for index, row := range claimed {
		ids[index] = row.id
		identities[index] = harnessRunIdentity{namespace: row.request.ChildNamespace, scopeKey: row.request.ChildScopeKey, runID: row.request.ChildRunID}
	}
	statement, args, err = query.NewUpdateBuilder(s.store.Renderer(), harnessChildControlTable).
		Set("delivery_status", "processing").
		SetExpression("delivery_attempts", query.Add(query.Column("delivery_attempts"), query.Value(1))).
		Set("claim_token", token).
		Set("claim_expires_at", now.Add(lease).UnixMilli()).
		Set("last_delivery_error_code", nil).
		Where(query.And(query.In("id", ids...), eligible)).Build()
	if err != nil {
		return nil, false, fmt.Errorf("build Task child control claim CAS: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return nil, false, fmt.Errorf("claim Task child controls: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return nil, false, fmt.Errorf("read Task child control claim count: %w", err)
	}
	if count != int64(len(claimed)) {
		return nil, false, harness.ErrRevisionConflict
	}
	committed, err := s.harnessCommits.loadCommittedStates(ctx, tx, identities)
	if err != nil {
		return nil, false, fmt.Errorf("load claimed Task child Kernel states: %w", err)
	}
	runs, err := s.loadTaskChildControlRuns(ctx, tx, claimed)
	if err != nil {
		return nil, false, err
	}
	terminal := make([]taskChildControlTerminal, 0, len(claimed))
	for _, row := range claimed {
		key := harnessCommitRunKey(row.request.ChildNamespace, row.request.ChildScopeKey, row.request.ChildRunID)
		state, stateFound := committed[key]
		run, runFound := runs[taskProjectionKey(row.request.ChildScopeKey, string(row.request.ChildRunID))]
		if !stateFound || !runFound {
			return nil, false, harness.ErrRevisionConflict
		}
		if state.State.Status().Terminal() || run.Status.Terminal() {
			if !state.State.Status().Terminal() || !run.Status.Terminal() {
				return nil, false, fmt.Errorf("Task child control terminal projection drift for Run %q: %w", row.request.ChildRunID, harness.ErrCommitInvalid)
			}
			terminal = append(terminal, taskChildControlTerminal{id: row.id, revision: state.Revision, deliveredAt: state.State.UpdatedAtUnixMilli()})
			continue
		}
		candidate := enterprisetask.ChildControlCandidate{ClaimToken: token, Control: row.request, Run: run, Committed: state.CommittedState}
		if !candidate.Valid() {
			return nil, false, harness.ErrCommitInvalid
		}
		candidates = append(candidates, candidate)
	}
	if err = s.settleClaimedTerminalTaskChildControls(ctx, tx, token, terminal); err != nil {
		return nil, false, err
	}
	if err = tx.Commit(); err != nil {
		return nil, false, fmt.Errorf("commit Task child control claim: %w", err)
	}
	return candidates, true, nil
}

func (s *AgentTaskRunStore) loadTaskChildControlRuns(ctx context.Context, tx *sql.Tx, controls []taskChildControlRow) (map[string]agentmodel.AgentTaskRun, error) {
	predicates := make([]query.Predicate, len(controls))
	for index, row := range controls {
		predicates[index] = query.And(
			agentRunKindPredicate(agentRunKindTask), query.Equal("scope_key", row.request.ChildScopeKey), query.Equal("run_id", string(row.request.ChildRunID)),
		)
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns(agentTaskProjectionColumns()...).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build claimed Task child control Run read: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read claimed Task child control Runs: %w", err)
	}
	runs := make([]agentmodel.AgentTaskRun, 0, len(controls))
	for rows.Next() {
		run, _, scanErr := scanAgentTaskProjection(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan claimed Task child control Run: %w", scanErr), rows)
		}
		runs = append(runs, run)
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()
	if rowsErr != nil || closeErr != nil {
		return nil, errors.Join(rowsErr, closeErr)
	}
	if len(runs) != len(controls) {
		return nil, harness.ErrRevisionConflict
	}
	if err = s.hydrateAgentTaskReadModel(ctx, tx, runs); err != nil {
		return nil, fmt.Errorf("hydrate claimed Task child control Runs: %w", err)
	}
	result := make(map[string]agentmodel.AgentTaskRun, len(runs))
	for _, run := range runs {
		key := taskProjectionKey(run.TenantID, run.ID)
		if _, duplicate := result[key]; duplicate {
			return nil, harness.ErrCommitInvalid
		}
		result[key] = run
	}
	return result, nil
}

type taskChildControlTerminal struct {
	id          int64
	revision    uint64
	deliveredAt int64
}

func (s *AgentTaskRunStore) settleClaimedTerminalTaskChildControls(ctx context.Context, tx *sql.Tx, token string, controls []taskChildControlTerminal) error {
	if len(controls) == 0 {
		return nil
	}
	matches := make([]query.Predicate, len(controls))
	for index, control := range controls {
		matches[index] = query.And(query.Equal("id", control.id), query.Equal("delivery_status", "processing"), query.Equal("claim_token", token))
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), harnessChildControlTable).
		Set("delivery_status", "delivered").Set("claim_token", nil).Set("claim_expires_at", int64(0)).Set("last_delivery_error_code", nil).
		SetExpression("delivered_child_revision", harnessBatchCase(matches, func(index int) any { return int64(controls[index].revision) }, "delivered_child_revision")).
		SetExpression("delivered_at", harnessBatchCase(matches, func(index int) any { return controls[index].deliveredAt }, "delivered_at")).
		Where(query.Or(matches...)).Build()
	if err != nil {
		return fmt.Errorf("build terminal Task child control reconciliation: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("reconcile terminal Task child controls: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read terminal Task child control reconciliation count: %w", err)
	}
	if count != int64(len(controls)) {
		return harness.ErrRevisionConflict
	}
	return nil
}

func (s *AgentTaskRunStore) ReleaseTaskChildControls(ctx context.Context, claimToken string, nextAttempt time.Time, errorCode string) error {
	claimToken, errorCode = strings.TrimSpace(claimToken), strings.TrimSpace(errorCode)
	if s == nil || s.store == nil || claimToken == "" || nextAttempt.IsZero() || len(errorCode) > 128 {
		return fmt.Errorf("Task child control release is invalid")
	}
	var persistedError any
	if errorCode != "" {
		persistedError = errorCode
	}
	statement, args, err := query.NewUpdateBuilder(s.store.Renderer(), harnessChildControlTable).
		Set("delivery_status", "pending").Set("next_attempt_at", nextAttempt.UTC().UnixMilli()).Set("claim_token", nil).Set("claim_expires_at", int64(0)).Set("last_delivery_error_code", persistedError).
		Where(query.And(query.Equal("delivery_status", "processing"), query.Equal("claim_token", claimToken), query.Equal("child_namespace", enterprisetask.RunNamespace))).Build()
	if err != nil {
		return fmt.Errorf("build Task child control release: %w", err)
	}
	if _, err = s.db.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("release Task child controls: %w", err)
	}
	return nil
}

var _ enterprisetask.ChildControlRepository = (*AgentTaskRunStore)(nil)
