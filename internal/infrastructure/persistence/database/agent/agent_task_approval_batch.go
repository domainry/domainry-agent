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
	"github.com/domainry/domainry-orm/query"
)

func (s *AgentTaskRunStore) LoadExpiredTaskApprovals(ctx context.Context, tenantID string, before time.Time, limit int) (candidates []enterprisetask.ApprovalExpiryCandidate, returnErr error) {
	if s == nil || s.store == nil || s.harnessCommits == nil || !validAgentTaskTenant(tenantID) || before.IsZero() || limit <= 0 || limit > 500 {
		return nil, fmt.Errorf("expired Task approval batch query is invalid")
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback expired Task approval read: %w", rollbackErr))
		}
	}()
	statement, args, err := query.NewTenantSelectBuilder(s.store.Renderer(), agentRunTable, tenantID).
		Columns(agentTaskProjectionColumns()...).Where(query.And(
		agentRunKindPredicate(agentRunKindTask), query.Equal("status", string(agentmodel.AgentTaskRunWaitingApproval)),
		query.Equal("task_approval_status", "pending"), query.GreaterThan("task_approval_expires_at", int64(0)),
		query.LessThanOrEqual("task_approval_expires_at", before.UTC().UnixMilli()),
	)).OrderBy(query.Ascending("task_approval_expires_at"), query.Ascending("run_id")).Limit(limit).Build()
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	runs := make([]agentmodel.AgentTaskRun, 0, limit)
	for rows.Next() {
		run, _, scanErr := scanAgentTaskProjection(rows)
		if scanErr != nil {
			return nil, errors.Join(scanErr, rows.Close())
		}
		runs = append(runs, run)
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()
	if rowsErr != nil || closeErr != nil {
		return nil, errors.Join(rowsErr, closeErr)
	}
	if len(runs) == 0 {
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return []enterprisetask.ApprovalExpiryCandidate{}, nil
	}
	if err = s.hydrateAgentTaskReadModel(ctx, tx, runs); err != nil {
		return nil, err
	}
	identities := make([]harnessRunIdentity, len(runs))
	for index, run := range runs {
		identities[index] = harnessRunIdentity{namespace: enterprisetask.RunNamespace, scopeKey: enterprisetask.RunScopeKey(run.TenantID), runID: harness.RunID(run.ID)}
	}
	states, err := s.harnessCommits.loadCommittedStates(ctx, tx, identities)
	if err != nil {
		return nil, err
	}
	candidates = make([]enterprisetask.ApprovalExpiryCandidate, len(runs))
	for index, run := range runs {
		key := harnessCommitRunKey(enterprisetask.RunNamespace, enterprisetask.RunScopeKey(run.TenantID), harness.RunID(run.ID))
		committed, found := states[key]
		if !found || committed.State.Status() != harness.RunStateWaiting || committed.State.Wait() != harness.WaitStateApproval ||
			committed.Fence.Owner != run.Lease.Owner || committed.Fence.Token != run.Lease.FencingToken {
			return nil, fmt.Errorf("expired Task approval Kernel state conflict for run %q", run.ID)
		}
		candidates[index] = enterprisetask.ApprovalExpiryCandidate{Run: run, Committed: committed.CommittedState}
	}
	if err = tx.Commit(); err != nil {
		return nil, err
	}
	return candidates, nil
}

func validAgentTaskTenant(tenantID string) bool {
	return tenantID != "" && strings.TrimSpace(tenantID) == tenantID && len(tenantID) <= agentRunIndexKeyLength
}

var _ enterprisetask.ApprovalExpiryRepository = (*AgentTaskRunStore)(nil)
