package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-orm/query"
)

type harnessChildResultRecord struct {
	parentNamespace   string
	parentScopeKey    string
	parentRunID       string
	parentEffectID    string
	childNamespace    string
	childScopeKey     string
	childRunID        string
	policy            harness.SupervisionPolicy
	terminalState     harness.ChildTerminalState
	failureClass      any
	failureCode       any
	childRevision     int64
	childCommitDigest string
	settledAt         int64
	delegatedCost     int64
	deliveryStatus    string
	deliveredRevision int64
	deliveredAt       int64
}

func harnessTerminalChildState(state harness.State) (harness.ChildTerminalState, bool) {
	switch state.Status() {
	case harness.RunStateCompleted:
		return harness.ChildTerminalSucceeded, true
	case harness.RunStateFailed:
		return harness.ChildTerminalFailed, true
	case harness.RunStateCancelled:
		return harness.ChildTerminalCancelled, true
	default:
		return "", false
	}
}

// loadHarnessChildResults reads every terminal child relation in one set query.
// The returned rows contain only physical control facts; parent delivery never
// requires JSON extraction or one query per child.
func (s *HarnessCommitStore) loadHarnessChildResults(ctx context.Context, tx *sql.Tx, items []harnessBatchCommitItem) (records []harnessChildResultRecord, returnErr error) {
	terminal := make(map[string]harnessBatchCommitItem, len(items))
	predicates := make([]query.Predicate, 0, len(items))
	for _, item := range items {
		state := item.request.Decision.Transition.After
		if _, ok := harnessTerminalChildState(state); !ok {
			continue
		}
		key := harnessCommitRunKey(item.request.RunNamespace, item.request.ScopeKey, state.RunID())
		terminal[key] = item
		predicates = append(predicates, query.And(
			query.Equal("run_kind", item.request.RunNamespace),
			query.Equal("scope_key", item.request.ScopeKey),
			query.Equal("run_id", string(state.RunID())),
		))
	}
	if len(predicates) == 0 {
		return nil, nil
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(
		"run_kind", "scope_key", "run_id", "harness_parent_row_id",
		"harness_relation_kind",
		"harness_parent_namespace", "harness_parent_scope_key", "harness_parent_run_id", "harness_parent_effect_id",
		"harness_join_policy", "harness_max_depth", "harness_max_fan_out", "harness_max_parallel_children", "harness_max_delegated_cost_units", "harness_delegated_cost_units",
	).Where(query.Or(predicates...)).Build()
	if err != nil {
		return nil, fmt.Errorf("build terminal child relation query: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read terminal child relations: %w", err)
	}
	seen := make(map[string]bool, len(terminal))
	for rows.Next() {
		var childNamespace, childScopeKey, childRunID string
		var relationKind, parentNamespace, parentScopeKey, parentRunID, parentEffectID, joinPolicy sql.NullString
		var parentRowID sql.NullInt64
		var maxDepth, maxFanOut, maxParallelChildren, maxDelegatedCost, delegatedCost int64
		if err = rows.Scan(
			&childNamespace, &childScopeKey, &childRunID, &parentRowID,
			&relationKind,
			&parentNamespace, &parentScopeKey, &parentRunID, &parentEffectID,
			&joinPolicy, &maxDepth, &maxFanOut, &maxParallelChildren, &maxDelegatedCost, &delegatedCost,
		); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan terminal child relation: %w", err), rows)
		}
		key := harnessCommitRunKey(childNamespace, childScopeKey, harness.RunID(childRunID))
		item, exists := terminal[key]
		if !exists || seen[key] {
			return nil, harness.ErrCommitInvalid
		}
		seen[key] = true
		parentAbsent := !relationKind.Valid && !parentNamespace.Valid && !parentScopeKey.Valid && !parentRunID.Valid && !parentEffectID.Valid && !parentRowID.Valid && !joinPolicy.Valid && maxDepth == 0 && maxFanOut == 0 && maxParallelChildren == 0 && maxDelegatedCost == 0 && delegatedCost == 0
		if parentAbsent {
			continue
		}
		if relationKind.Valid && relationKind.String == string(harness.RunRelationSource) {
			if !parentNamespace.Valid || !parentScopeKey.Valid || !parentRunID.Valid || !parentEffectID.Valid || parentRowID.Valid || joinPolicy.Valid || maxDepth != 0 || maxFanOut != 0 || maxParallelChildren != 0 || maxDelegatedCost != 0 || delegatedCost != 0 {
				return nil, fmt.Errorf("terminal source Run %q has invalid physical relation: %w", childRunID, harness.ErrCommitInvalid)
			}
			continue
		}
		if !relationKind.Valid || relationKind.String != string(harness.RunRelationSupervised) || !parentNamespace.Valid || !parentScopeKey.Valid || !parentRunID.Valid || !parentEffectID.Valid || !parentRowID.Valid || parentRowID.Int64 < 1 || !joinPolicy.Valid {
			return nil, fmt.Errorf("terminal child %q has incomplete physical parent identity: %w", childRunID, harness.ErrCommitInvalid)
		}
		policy, policyErr := harness.NewSupervisionPolicy(harness.JoinPolicy(joinPolicy.String), int(maxDepth), int(maxFanOut), int(maxParallelChildren), maxDelegatedCost)
		if policyErr != nil {
			return nil, fmt.Errorf("rebuild terminal child %q supervision policy: %w", childRunID, policyErr)
		}
		if delegatedCost < 1 || delegatedCost > policy.MaxDelegatedCostUnits() {
			return nil, fmt.Errorf("rebuild terminal child %q delegated budget: %w", childRunID, harness.ErrCommitInvalid)
		}
		state := item.request.Decision.Transition.After
		terminalState, ok := harnessTerminalChildState(state)
		if !ok {
			return nil, harness.ErrCommitInvalid
		}
		var failureClass, failureCode any
		if failure := state.Failure(); failure != nil {
			failureClass, failureCode = string(failure.Class()), failure.Code()
		}
		records = append(records, harnessChildResultRecord{
			parentNamespace: parentNamespace.String, parentScopeKey: parentScopeKey.String, parentRunID: parentRunID.String, parentEffectID: parentEffectID.String,
			childNamespace: childNamespace, childScopeKey: childScopeKey, childRunID: childRunID, policy: policy,
			terminalState: terminalState, failureClass: failureClass, failureCode: failureCode,
			childRevision: int64(state.Sequence()), childCommitDigest: string(item.commitDigest), settledAt: item.request.Decision.Transition.OccurredAt, delegatedCost: delegatedCost,
		})
	}
	if err = rows.Err(); err != nil {
		return nil, errorsJoinClose(fmt.Errorf("finish terminal child relation read: %w", err), rows)
	}
	if err = rows.Close(); err != nil {
		return nil, fmt.Errorf("close terminal child relations: %w", err)
	}
	if len(seen) != len(terminal) {
		return nil, harness.ErrRevisionConflict
	}
	if err = s.classifyHarnessChildResultDeliveries(ctx, tx, records); err != nil {
		return nil, err
	}
	return records, nil
}

// classifyHarnessChildResultDeliveries prevents fail-fast/cancel propagation
// from leaving a pending result for a parent that is already terminal. Parent
// states are loaded as one set; no child performs a singular parent lookup.
func (s *HarnessCommitStore) classifyHarnessChildResultDeliveries(ctx context.Context, tx *sql.Tx, records []harnessChildResultRecord) error {
	if len(records) == 0 {
		return nil
	}
	identities := make([]harnessRunIdentity, 0, len(records))
	seen := make(map[string]bool, len(records))
	for _, record := range records {
		key := harnessCommitRunKey(record.parentNamespace, record.parentScopeKey, harness.RunID(record.parentRunID))
		if seen[key] {
			continue
		}
		seen[key] = true
		identities = append(identities, harnessRunIdentity{namespace: record.parentNamespace, scopeKey: record.parentScopeKey, runID: harness.RunID(record.parentRunID)})
	}
	parents, err := s.loadCommittedStates(ctx, tx, identities)
	if err != nil {
		return fmt.Errorf("load terminal child parents: %w", err)
	}
	for index := range records {
		record := &records[index]
		key := harnessCommitRunKey(record.parentNamespace, record.parentScopeKey, harness.RunID(record.parentRunID))
		parent, found := parents[key]
		if !found {
			return harness.ErrRevisionConflict
		}
		record.deliveryStatus = "pending"
		if parent.State.Status().Terminal() {
			record.deliveryStatus = "delivered"
			record.deliveredRevision = int64(parent.Revision)
			record.deliveredAt = record.settledAt
		}
	}
	return nil
}

func newHarnessChildResultStatement(renderer modulehost.Dialect, records []harnessChildResultRecord) (harnessSQLStatement, bool, error) {
	if len(records) == 0 {
		return harnessSQLStatement{}, false, nil
	}
	builder := query.NewInsertBuilder(renderer, harnessChildResultTable).Columns(
		"parent_namespace", "parent_scope_key", "parent_run_id", "parent_effect_id",
		"child_namespace", "child_scope_key", "child_run_id",
		"join_policy", "max_depth", "max_fan_out", "max_parallel_children", "max_delegated_cost_units", "delegated_cost_units",
		"child_terminal_state", "child_failure_class", "child_failure_code", "child_revision", "child_commit_digest", "settled_at",
		"delivery_status", "delivery_attempts", "delivered_parent_revision", "delivered_at",
	)
	for _, record := range records {
		deliveryStatus := record.deliveryStatus
		if deliveryStatus == "" {
			deliveryStatus = "pending"
		}
		builder.Values(
			record.parentNamespace, record.parentScopeKey, record.parentRunID, record.parentEffectID,
			record.childNamespace, record.childScopeKey, record.childRunID,
			string(record.policy.JoinPolicy()), int64(record.policy.MaxDepth()), int64(record.policy.MaxFanOut()), int64(record.policy.MaxParallelChildren()), record.policy.MaxDelegatedCostUnits(), record.delegatedCost,
			string(record.terminalState), record.failureClass, record.failureCode, record.childRevision, record.childCommitDigest, record.settledAt,
			deliveryStatus, int64(0), record.deliveredRevision, record.deliveredAt,
		)
	}
	statement, args, err := builder.Build()
	if err != nil {
		return harnessSQLStatement{}, false, fmt.Errorf("build child result delivery insert: %w", err)
	}
	return harnessSQLStatement{query: statement, args: args}, true, nil
}

func (s *HarnessCommitStore) insertHarnessChildResults(ctx context.Context, tx *sql.Tx, records []harnessChildResultRecord) error {
	statement, exists, err := newHarnessChildResultStatement(s.store.Renderer(), records)
	if err != nil || !exists {
		return err
	}
	result, err := tx.ExecContext(ctx, statement.query, statement.args...)
	if err != nil {
		return fmt.Errorf("insert child result deliveries: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read child result delivery insert count: %w", err)
	}
	if rows != int64(len(records)) {
		return harness.ErrRevisionConflict
	}
	return nil
}

type harnessParentJoinIdentity struct {
	rowID                 int64
	namespace             string
	scopeKey              string
	runID                 harness.RunID
	policy                harness.SupervisionPolicy
	admissionRevision     int64
	admittedChildCount    int64
	delegatedCostReserved int64
}

// LoadPendingChildJoin durably closes one parent's child-admission gate before
// counting its children. The close and both bounded set reads share one
// serializable transaction, so Expected cannot race a late child admission.
func (s *HarnessCommitStore) LoadPendingChildJoin(ctx context.Context) (batch harness.ChildJoinBatch, found bool, returnErr error) {
	if s == nil || s.store == nil {
		return harness.ChildJoinBatch{}, false, harness.ErrCommitInvalid
	}
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return harness.ChildJoinBatch{}, false, fmt.Errorf("begin child join load: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback child join load: %w", rollbackErr))
		}
	}()

	seedQuery, seedArgs, err := query.NewSelectBuilder(s.store.Renderer(), harnessChildResultTable).Columns(
		"parent_namespace", "parent_scope_key", "parent_run_id", "join_policy", "max_depth", "max_fan_out", "max_parallel_children", "max_delegated_cost_units",
	).Where(query.Equal("delivery_status", "pending")).OrderBy(query.Ascending("settled_at"), query.Ascending("id")).Limit(1).Build()
	if err != nil {
		return harness.ChildJoinBatch{}, false, fmt.Errorf("build pending child join query: %w", err)
	}
	var parentNamespace, parentScopeKey, parentRunID, joinPolicy string
	var maxDepth, maxFanOut, maxParallel, maxDelegatedCost int64
	if err = tx.QueryRowContext(ctx, seedQuery, seedArgs...).Scan(
		&parentNamespace, &parentScopeKey, &parentRunID, &joinPolicy, &maxDepth, &maxFanOut, &maxParallel, &maxDelegatedCost,
	); errors.Is(err, sql.ErrNoRows) {
		if commitErr := tx.Commit(); commitErr != nil {
			return harness.ChildJoinBatch{}, false, fmt.Errorf("commit empty child join load: %w", commitErr)
		}
		return harness.ChildJoinBatch{}, false, nil
	} else if err != nil {
		return harness.ChildJoinBatch{}, false, fmt.Errorf("read pending child join: %w", err)
	}
	policy, err := harness.NewSupervisionPolicy(harness.JoinPolicy(joinPolicy), int(maxDepth), int(maxFanOut), int(maxParallel), maxDelegatedCost)
	if err != nil {
		return harness.ChildJoinBatch{}, false, fmt.Errorf("rebuild pending child join policy: %w", err)
	}
	parent := harnessParentJoinIdentity{namespace: parentNamespace, scopeKey: parentScopeKey, runID: harness.RunID(parentRunID), policy: policy}
	if err = s.closeHarnessChildAdmission(ctx, tx, &parent); err != nil {
		return harness.ChildJoinBatch{}, false, err
	}
	progress, children, err := s.loadHarnessChildJoinProgress(ctx, tx, parent)
	if err != nil {
		return harness.ChildJoinBatch{}, false, err
	}
	deliveries, settledCount, err := s.loadHarnessChildDeliveries(ctx, tx, parent, children)
	if err != nil {
		return harness.ChildJoinBatch{}, false, err
	}
	if settledCount != progress.Settled {
		return harness.ChildJoinBatch{}, false, fmt.Errorf("child terminal ledger count %d does not match settled child count %d: %w", settledCount, progress.Settled, harness.ErrCommitInvalid)
	}
	batch = harness.ChildJoinBatch{
		ParentNamespace: parent.namespace, ParentScopeKey: parent.scopeKey, ParentRunID: parent.runID,
		Policy: parent.policy, Progress: progress, Deliveries: deliveries,
	}
	if !batch.Valid() {
		return harness.ChildJoinBatch{}, false, harness.ErrCommitInvalid
	}
	if err = tx.Commit(); err != nil {
		return harness.ChildJoinBatch{}, false, fmt.Errorf("commit child join load: %w", err)
	}
	return batch.Clone(), true, nil
}

func (s *HarnessCommitStore) closeHarnessChildAdmission(ctx context.Context, tx *sql.Tx, parent *harnessParentJoinIdentity) error {
	if parent == nil {
		return harness.ErrCommitInvalid
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns("id", "harness_child_admission_closed", "harness_child_admission_revision", "harness_admitted_child_count", "harness_delegated_cost_reserved").Where(query.And(
		query.Equal("run_kind", parent.namespace), query.Equal("scope_key", parent.scopeKey), query.Equal("run_id", string(parent.runID)),
	)).Limit(1).Build()
	if err != nil {
		return fmt.Errorf("build parent child-admission gate query: %w", err)
	}
	var closed bool
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&parent.rowID, &closed, &parent.admissionRevision, &parent.admittedChildCount, &parent.delegatedCostReserved); errors.Is(err, sql.ErrNoRows) {
		return harness.ErrRevisionConflict
	} else if err != nil {
		return fmt.Errorf("read parent child-admission gate: %w", err)
	}
	if parent.rowID < 1 {
		return harness.ErrCommitInvalid
	}
	if closed {
		return nil
	}
	update, updateArgs, err := query.NewUpdateBuilder(s.store.Renderer(), agentRunTable).
		Set("harness_child_admission_closed", true).
		Where(query.And(
			query.Equal("run_kind", parent.namespace), query.Equal("scope_key", parent.scopeKey), query.Equal("run_id", string(parent.runID)),
			query.Equal("id", parent.rowID),
			query.Equal("harness_child_admission_closed", false), query.Equal("harness_child_admission_revision", parent.admissionRevision),
			query.Equal("harness_admitted_child_count", parent.admittedChildCount), query.Equal("harness_delegated_cost_reserved", parent.delegatedCostReserved),
		)).Build()
	if err != nil {
		return fmt.Errorf("build parent child-admission gate close: %w", err)
	}
	result, err := tx.ExecContext(ctx, update, updateArgs...)
	if err != nil {
		return fmt.Errorf("close parent child-admission gate: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read parent child-admission gate close count: %w", err)
	}
	if rows != 1 {
		return harness.ErrRevisionConflict
	}
	return nil
}

func (s *HarnessCommitStore) loadHarnessChildJoinProgress(ctx context.Context, tx *sql.Tx, parent harnessParentJoinIdentity) (progress harness.ChildJoinProgress, children map[string]bool, returnErr error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).Columns(
		"id", "harness_parent_row_id", "run_kind", "scope_key", "run_id", "kernel_status", "harness_join_policy", "harness_max_depth", "harness_max_fan_out", "harness_max_parallel_children", "harness_max_delegated_cost_units", "harness_delegated_cost_units",
	).Where(query.And(
		query.Equal("harness_relation_kind", string(harness.RunRelationSupervised)),
		query.Equal("harness_parent_namespace", parent.namespace), query.Equal("harness_parent_scope_key", parent.scopeKey), query.Equal("harness_parent_run_id", string(parent.runID)),
	)).OrderBy(query.Ascending("created_at"), query.Ascending("run_id")).Limit(parent.policy.MaxFanOut() + 1).Build()
	if err != nil {
		return harness.ChildJoinProgress{}, nil, fmt.Errorf("build child join progress query: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return harness.ChildJoinProgress{}, nil, fmt.Errorf("read child join progress: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close child join progress rows: %w", closeErr))
		}
	}()
	children = make(map[string]bool, parent.policy.MaxFanOut())
	var totalDelegatedCost int64
	for rows.Next() {
		var childNamespace, childScopeKey, childRunID, status, joinPolicy string
		var childRowID, childParentRowID, maxDepth, maxFanOut, maxParallel, maxDelegatedCost, childDelegatedCost int64
		if err = rows.Scan(&childRowID, &childParentRowID, &childNamespace, &childScopeKey, &childRunID, &status, &joinPolicy, &maxDepth, &maxFanOut, &maxParallel, &maxDelegatedCost, &childDelegatedCost); err != nil {
			return harness.ChildJoinProgress{}, nil, fmt.Errorf("scan child join progress: %w", err)
		}
		if childParentRowID != parent.rowID || childRowID <= parent.rowID || joinPolicy != string(parent.policy.JoinPolicy()) || maxDepth != int64(parent.policy.MaxDepth()) || maxFanOut != int64(parent.policy.MaxFanOut()) || maxParallel != int64(parent.policy.MaxParallelChildren()) || maxDelegatedCost != parent.policy.MaxDelegatedCostUnits() || childDelegatedCost < 1 || childDelegatedCost > maxDelegatedCost {
			return harness.ChildJoinProgress{}, nil, fmt.Errorf("child %q supervision policy drift: %w", childRunID, harness.ErrCommitInvalid)
		}
		if totalDelegatedCost > parent.policy.MaxDelegatedCostUnits()-childDelegatedCost {
			return harness.ChildJoinProgress{}, nil, harness.ErrCommitInvalid
		}
		totalDelegatedCost += childDelegatedCost
		key := harnessCommitRunKey(childNamespace, childScopeKey, harness.RunID(childRunID))
		if children[key] {
			return harness.ChildJoinProgress{}, nil, harness.ErrCommitInvalid
		}
		children[key] = true
		progress.Expected++
		terminalState, terminal := harness.ChildTerminalStateFromRunProjection(status)
		if terminal {
			switch terminalState {
			case harness.ChildTerminalSucceeded:
				progress.Settled++
				progress.Succeeded++
			case harness.ChildTerminalFailed, harness.ChildTerminalCancelled:
				progress.Settled++
				progress.Failed++
			default:
				return harness.ChildJoinProgress{}, nil, harness.ErrCommitInvalid
			}
		} else if !harness.RunStateProjectionActive(status) {
			return harness.ChildJoinProgress{}, nil, harness.ErrCommitInvalid
		}
	}
	if err = rows.Err(); err != nil {
		return harness.ChildJoinProgress{}, nil, fmt.Errorf("finish child join progress read: %w", err)
	}
	if !progress.Valid(parent.policy.MaxFanOut()) || len(children) != progress.Expected || int64(progress.Expected) != parent.admittedChildCount || totalDelegatedCost != parent.delegatedCostReserved {
		return harness.ChildJoinProgress{}, nil, harness.ErrCommitInvalid
	}
	return progress, children, nil
}

func (s *HarnessCommitStore) loadHarnessChildDeliveries(ctx context.Context, tx *sql.Tx, parent harnessParentJoinIdentity, children map[string]bool) (deliveries []harness.ChildDelivery, settled int, returnErr error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessChildResultTable).Columns(
		"child_namespace", "child_scope_key", "child_run_id", "child_terminal_state", "child_failure_class", "child_failure_code",
		"child_revision", "child_commit_digest", "settled_at", "delivery_status", "join_policy", "max_depth", "max_fan_out", "max_parallel_children", "max_delegated_cost_units", "delegated_cost_units",
	).Where(query.And(
		query.Equal("parent_namespace", parent.namespace), query.Equal("parent_scope_key", parent.scopeKey), query.Equal("parent_run_id", string(parent.runID)),
	)).OrderBy(query.Ascending("settled_at"), query.Ascending("id")).Limit(parent.policy.MaxFanOut() + 1).Build()
	if err != nil {
		return nil, 0, fmt.Errorf("build child delivery query: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("read child deliveries: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close child delivery rows: %w", closeErr))
		}
	}()
	seen := make(map[string]bool, len(children))
	for rows.Next() {
		var childNamespace, childScopeKey, childRunID, terminalState, commitDigest, deliveryStatus, joinPolicy string
		var failureClass, failureCode sql.NullString
		var revision, settledAt, maxDepth, maxFanOut, maxParallel, maxDelegatedCost, delegatedCost int64
		if err = rows.Scan(
			&childNamespace, &childScopeKey, &childRunID, &terminalState, &failureClass, &failureCode,
			&revision, &commitDigest, &settledAt, &deliveryStatus, &joinPolicy, &maxDepth, &maxFanOut, &maxParallel, &maxDelegatedCost, &delegatedCost,
		); err != nil {
			return nil, 0, fmt.Errorf("scan child delivery: %w", err)
		}
		key := harnessCommitRunKey(childNamespace, childScopeKey, harness.RunID(childRunID))
		if !children[key] || seen[key] || joinPolicy != string(parent.policy.JoinPolicy()) || maxDepth != int64(parent.policy.MaxDepth()) || maxFanOut != int64(parent.policy.MaxFanOut()) || maxParallel != int64(parent.policy.MaxParallelChildren()) || maxDelegatedCost != parent.policy.MaxDelegatedCostUnits() || delegatedCost < 1 || delegatedCost > maxDelegatedCost {
			return nil, 0, harness.ErrCommitInvalid
		}
		seen[key] = true
		var failure *harness.EffectFailure
		if failureClass.Valid || failureCode.Valid {
			if !failureClass.Valid || !failureCode.Valid {
				return nil, 0, harness.ErrCommitInvalid
			}
			value, failureErr := harness.NewEffectFailure(harness.FailureClass(failureClass.String), failureCode.String)
			if failureErr != nil {
				return nil, 0, fmt.Errorf("rebuild child %q failure: %w", childRunID, failureErr)
			}
			failure = &value
		}
		delivery := harness.ChildDelivery{
			Namespace: childNamespace, ScopeKey: childScopeKey, RunID: harness.RunID(childRunID), State: harness.ChildTerminalState(terminalState),
			Failure: failure, Revision: uint64(revision), CommitDigest: harness.Digest(commitDigest), SettledAt: settledAt,
		}
		if !delivery.Valid() || deliveryStatus != "pending" && deliveryStatus != "delivered" {
			return nil, 0, harness.ErrCommitInvalid
		}
		settled++
		if deliveryStatus == "pending" {
			deliveries = append(deliveries, delivery)
		}
	}
	if err = rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("finish child delivery read: %w", err)
	}
	if settled > parent.policy.MaxFanOut() || len(deliveries) == 0 {
		return nil, 0, harness.ErrCommitInvalid
	}
	return deliveries, settled, nil
}

var _ harnessports.ChildJoinStore = (*HarnessCommitStore)(nil)
