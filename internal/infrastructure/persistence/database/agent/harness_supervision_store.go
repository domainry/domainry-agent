package agent

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
)

type harnessSupervisionQueryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// prepareHarnessChildAdmission enforces the frozen parent relation before the
// child row becomes runnable. It performs one parent lookup, one sibling set
// read and one parent CAS regardless of the existing fan-out.
func (s *Store) prepareHarnessChildAdmission(
	ctx context.Context,
	db harnessSupervisionQueryer,
	childNamespace string,
	childScopeKey string,
	childTenantID string,
	childRunID string,
	record *harnessAdmissionRecord,
) error {
	if record == nil || record.relationKind == nil {
		return nil
	}
	relationKind, kindOK := record.relationKind.(string)
	if !kindOK {
		return fmt.Errorf("Harness Run relation kind is invalid")
	}
	if relationKind == string(harness.RunRelationSource) {
		return nil
	}
	if relationKind != string(harness.RunRelationSupervised) || record.parentRunID == nil {
		return fmt.Errorf("Harness supervised relation is invalid")
	}
	parentNamespace, namespaceOK := record.parentNamespace.(string)
	parentScopeKey, scopeOK := record.parentScopeKey.(string)
	parentRunID, runOK := record.parentRunID.(string)
	parentEffectID, effectOK := record.parentEffectID.(string)
	joinPolicy, joinOK := record.joinPolicy.(string)
	if !namespaceOK || !scopeOK || !runOK || !effectOK || !joinOK || childNamespace == "" || childScopeKey == "" || childTenantID == "" || childRunID == "" {
		return fmt.Errorf("Harness child admission identity is invalid")
	}
	policy, policyErr := harness.NewSupervisionPolicy(harness.JoinPolicy(joinPolicy), int(record.maxDepth), int(record.maxFanOut), int(record.maxParallelChildren), record.maxDelegatedCost)
	if policyErr != nil || record.delegatedCost < 1 || record.delegatedCost > policy.MaxDelegatedCostUnits() {
		return fmt.Errorf("Harness child admission policy is invalid: %w", harness.ErrSupervisionPolicyInvalid)
	}
	if childNamespace == parentNamespace && childScopeKey == parentScopeKey && childRunID == parentRunID {
		return agentError("conflict", "agent.run.parent_cycle")
	}
	parentQuery, parentArgs, err := query.NewTenantSelectBuilder(s.Renderer(), agentRunTable, childTenantID).
		Columns("id", "tenant_id", "kernel_status", "harness_lineage_depth", "harness_child_admission_closed", "harness_child_admission_revision", "harness_admitted_child_count", "harness_delegated_cost_reserved").
		Where(query.And(query.Equal("run_kind", parentNamespace), query.Equal("scope_key", parentScopeKey), query.Equal("run_id", parentRunID))).
		Limit(1).Build()
	if err != nil {
		return fmt.Errorf("build Harness parent admission query: %w", err)
	}
	var parentTenantID string
	var parentKernelStatus string
	var parentRowID, parentDepth, parentAdmissionRevision, admittedChildCount, delegatedCostReserved int64
	var parentAdmissionClosed bool
	if err = db.QueryRowContext(ctx, parentQuery, parentArgs...).Scan(&parentRowID, &parentTenantID, &parentKernelStatus, &parentDepth, &parentAdmissionClosed, &parentAdmissionRevision, &admittedChildCount, &delegatedCostReserved); err == sql.ErrNoRows {
		return agentError("conflict", "agent.run.parent_not_found")
	} else if err != nil {
		return fmt.Errorf("read Harness parent admission: %w", err)
	}
	const maxAdmissionRevision = int64(^uint64(0) >> 1)
	if parentAdmissionRevision < 0 || parentAdmissionRevision == maxAdmissionRevision {
		return agentError("conflict", "agent.run.delegated_budget_projection_drift")
	}
	if parentRowID < 1 || parentTenantID != childTenantID || parentDepth < 0 || parentDepth+1 > record.maxDepth {
		return agentError("rate_limited", "agent.run.delegation_depth_limit")
	}
	if !harness.RunStateProjectionActive(parentKernelStatus) {
		return agentError("conflict", "agent.run.parent_terminal")
	}
	if parentAdmissionClosed {
		return agentError("conflict", "agent.run.child_admission_closed")
	}
	siblingQuery, siblingArgs, err := query.NewTenantSelectBuilder(s.Renderer(), agentRunTable, childTenantID).
		Columns("id", "harness_parent_row_id", "kernel_status", "harness_parent_effect_id", "harness_join_policy", "harness_max_depth", "harness_max_fan_out", "harness_max_parallel_children", "harness_max_delegated_cost_units", "harness_delegated_cost_units").
		Where(query.And(
			query.Equal("harness_relation_kind", string(harness.RunRelationSupervised)),
			query.Equal("harness_parent_namespace", parentNamespace), query.Equal("harness_parent_scope_key", parentScopeKey), query.Equal("harness_parent_run_id", parentRunID),
		)).OrderBy(query.Ascending("created_at"), query.Ascending("run_id")).Limit(int(record.maxFanOut + 1)).Build()
	if err != nil {
		return fmt.Errorf("build Harness sibling admission query: %w", err)
	}
	rows, err := db.QueryContext(ctx, siblingQuery, siblingArgs...)
	if err != nil {
		return fmt.Errorf("read Harness sibling admissions: %w", err)
	}
	total, active, delegatedCost := int64(0), int64(0), int64(0)
	for rows.Next() {
		var status, siblingEffectID, siblingJoinPolicy string
		var siblingRowID, siblingParentRowID, maxDepth, maxFanOut, maxParallel, maxDelegatedCost, siblingDelegatedCost int64
		if err = rows.Scan(&siblingRowID, &siblingParentRowID, &status, &siblingEffectID, &siblingJoinPolicy, &maxDepth, &maxFanOut, &maxParallel, &maxDelegatedCost, &siblingDelegatedCost); err != nil {
			return errorsJoinClose(fmt.Errorf("scan Harness sibling admission: %w", err), rows)
		}
		if siblingEffectID == parentEffectID {
			return errorsJoinClose(agentError("conflict", "agent.run.parent_effect_replayed"), rows)
		}
		if siblingParentRowID != parentRowID || siblingRowID <= parentRowID || siblingJoinPolicy != joinPolicy || maxDepth != record.maxDepth || maxFanOut != record.maxFanOut || maxParallel != record.maxParallelChildren || maxDelegatedCost != record.maxDelegatedCost || siblingDelegatedCost < 1 || siblingDelegatedCost > maxDelegatedCost {
			return errorsJoinClose(agentError("conflict", "agent.run.supervision_policy_changed"), rows)
		}
		if delegatedCost > record.maxDelegatedCost-siblingDelegatedCost {
			return errorsJoinClose(agentError("conflict", "agent.run.delegated_budget_projection_drift"), rows)
		}
		delegatedCost += siblingDelegatedCost
		total++
		if harness.RunStateProjectionActive(status) {
			active++
		}
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(fmt.Errorf("finish Harness sibling admissions: %w", err), rows)
	}
	if err = rows.Close(); err != nil {
		return fmt.Errorf("close Harness sibling admissions: %w", err)
	}
	if total != admittedChildCount || delegatedCost != delegatedCostReserved {
		return agentError("conflict", "agent.run.delegated_budget_projection_drift")
	}
	if total >= record.maxFanOut {
		return agentError("rate_limited", "agent.run.delegation_fan_out_limit")
	}
	if active >= record.maxParallelChildren {
		return agentError("rate_limited", "agent.run.delegation_parallel_limit")
	}
	if record.delegatedCost < 1 || record.maxDelegatedCost < 1 || record.delegatedCost > record.maxDelegatedCost-delegatedCost {
		return agentError("conflict", "agent.run.delegation_budget_exhausted")
	}
	reserve, reserveArgs, err := query.NewUpdateBuilder(s.Renderer(), agentRunTable).
		Set("harness_child_admission_revision", parentAdmissionRevision+1).
		Set("harness_admitted_child_count", admittedChildCount+1).
		Set("harness_delegated_cost_reserved", delegatedCost+record.delegatedCost).
		Where(query.And(
			query.Equal("run_kind", parentNamespace), query.Equal("scope_key", parentScopeKey), query.Equal("run_id", parentRunID),
			query.Equal("id", parentRowID),
			query.In("kernel_status", string(harness.RunStateQueued), string(harness.RunStateRunning), string(harness.RunStateWaiting), string(harness.RunStateRetryScheduled)),
			query.Equal("harness_child_admission_closed", false), query.Equal("harness_child_admission_revision", parentAdmissionRevision),
			query.Equal("harness_admitted_child_count", admittedChildCount), query.Equal("harness_delegated_cost_reserved", delegatedCostReserved),
		)).Build()
	if err != nil {
		return fmt.Errorf("build Harness delegated budget reservation: %w", err)
	}
	result, err := db.ExecContext(ctx, reserve, reserveArgs...)
	if err != nil {
		return fmt.Errorf("reserve Harness delegated budget: %w", err)
	}
	reserved, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("read Harness delegated budget reservation count: %w", err)
	}
	if reserved != 1 {
		return agentError("conflict", "agent.run.child_admission_conflict")
	}
	record.lineageDepth = parentDepth + 1
	record.parentRowID = parentRowID
	return nil
}
