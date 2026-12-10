package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	"github.com/domainry/domainry-orm/query"
)

type agentTaskReadyCandidate struct {
	tenantID string
	runID    string
}

func agentTaskUsesReadyQueue(status agentmodel.AgentTaskRunStatus) bool {
	return status == agentmodel.AgentTaskRunPending || status == agentmodel.AgentTaskRunRetryScheduled
}

func (s *AgentTaskRunStore) syncAgentTaskReadyQueue(ctx context.Context, executor modulehost.Executor, run agentmodel.AgentTaskRun) error {
	return s.syncAgentTaskReadyQueueBatch(ctx, executor, []agentmodel.AgentTaskRun{run})
}

func (s *AgentTaskRunStore) syncAgentTaskReadyQueueBatch(ctx context.Context, executor modulehost.Executor, runs []agentmodel.AgentTaskRun) error {
	if s == nil || s.store == nil || executor == nil || len(runs) == 0 || len(runs) > 500 {
		return fmt.Errorf("Agent Task ready queue projection batch is invalid")
	}
	ready := make([]agentmodel.AgentTaskRun, 0, len(runs))
	remove := make([]query.Predicate, 0, len(runs))
	seen := make(map[string]struct{}, len(runs))
	for _, run := range runs {
		key := run.TenantID + "\x00" + run.ID
		if run.TenantID == "" || run.ID == "" {
			return fmt.Errorf("Agent Task ready queue projection is invalid")
		}
		if _, duplicate := seen[key]; duplicate {
			return fmt.Errorf("Agent Task ready queue projection batch contains duplicate run %q", run.ID)
		}
		seen[key] = struct{}{}
		if agentTaskUsesReadyQueue(run.Status) {
			if run.CreatedAt.IsZero() || run.UpdatedAt.IsZero() {
				return fmt.Errorf("Agent Task ready queue projection is invalid")
			}
			ready = append(ready, run)
			continue
		}
		remove = append(remove, query.And(query.Equal("tenant_id", run.TenantID), query.Equal("run_id", run.ID)))
	}
	if len(remove) > 0 {
		statement, args, err := query.NewDeleteBuilder(s.store.Renderer(), agentTaskReadyQueueTable).Where(query.Or(remove...)).Build()
		if err != nil {
			return fmt.Errorf("build Agent Task ready queue batch removal: %w", err)
		}
		if _, err = executor.ExecContext(ctx, statement, args...); err != nil {
			return fmt.Errorf("remove Agent Task ready queue projection batch: %w", err)
		}
	}
	if len(ready) == 0 {
		return nil
	}
	latest := ready[0].UpdatedAt
	for _, run := range ready[1:] {
		if run.UpdatedAt.After(latest) {
			latest = run.UpdatedAt
		}
	}
	if err := s.readyQueue.ensureClock(ctx, executor, agentRunKindTask, "", latest); err != nil {
		return err
	}
	insert := query.NewInsertBuilder(s.store.Renderer(), agentTaskReadyQueueTable).Columns("tenant_id", "run_id", "ready_at", "created_at", "updated_at")
	for _, run := range ready {
		insert.Values(run.TenantID, run.ID, timeMillis(run.NextAttemptAt), run.CreatedAt.UTC().UnixMilli(), run.UpdatedAt.UTC().UnixMilli())
	}
	insert, err := s.store.Profile().ApplyUpsert(insert, []string{"tenant_id", "run_id"},
		query.AssignExpression("ready_at", query.InsertedValue("ready_at")),
		query.AssignExpression("created_at", query.InsertedValue("created_at")),
		query.AssignExpression("updated_at", query.InsertedValue("updated_at")),
	)
	if err != nil {
		return fmt.Errorf("build Agent Task ready queue batch upsert: %w", err)
	}
	statement, args, err := insert.Build()
	if err != nil {
		return fmt.Errorf("build Agent Task ready queue projection batch: %w", err)
	}
	if _, err = executor.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("persist Agent Task ready queue projection batch: %w", err)
	}
	return nil
}

func (s *AgentTaskRunStore) selectAgentTaskReadyCandidate(ctx context.Context, tx *sql.Tx, tenantID string, now time.Time) (agentTaskReadyCandidate, bool, error) {
	builder := query.NewTenantSelectBuilder(s.store.Renderer(), agentTaskReadyQueueTable, tenantID).
		Alias(runReadyQueueCandidateAlias).
		Projections(
			query.Project(query.QualifiedColumn(runReadyQueueCandidateAlias, "tenant_id")),
			query.Project(query.QualifiedColumn(runReadyQueueCandidateAlias, "run_id")),
		).
		Where(query.LessThanOrEqual("ready_at", now.UTC().UnixMilli())).
		OrderBy(
			query.AscendingExpression(query.QualifiedColumn(runReadyQueueCandidateAlias, "ready_at")),
			query.AscendingExpression(query.QualifiedColumn(runReadyQueueCandidateAlias, "created_at")),
			query.AscendingExpression(query.QualifiedColumn(runReadyQueueCandidateAlias, "run_id")),
		).
		Limit(1)
	statement, args, err := buildRunClaimQuery(s.store, builder)
	if err != nil {
		return agentTaskReadyCandidate{}, false, err
	}
	var candidate agentTaskReadyCandidate
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&candidate.tenantID, &candidate.runID); errors.Is(err, sql.ErrNoRows) {
		return agentTaskReadyCandidate{}, false, nil
	} else if err != nil {
		return agentTaskReadyCandidate{}, false, err
	}
	if candidate.tenantID == "" || candidate.runID == "" {
		return agentTaskReadyCandidate{}, false, fmt.Errorf("Agent Task ready queue candidate is invalid")
	}
	return candidate, true, nil
}
