package mysql

import (
	"context"
	"database/sql"
	"fmt"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	ormmysql "github.com/domainry/domainry-orm/mysql"
	"github.com/domainry/domainry-orm/query"
	ormschema "github.com/domainry/domainry-orm/schema"
	"github.com/domainry/domainry-orm/sqlhost"
)

type Engine struct{ ormmysql.Profile }

func NewEngine() agentdriver.Engine { return Engine{Profile: ormmysql.NewProfile()} }

func (Engine) SupportsHarnessAtomicCommit() bool { return false }

func (Engine) BuildAgentSchemaDialectStatements(renderer ormschema.Renderer, plan agentdriver.AgentSchemaPlan) ([]string, error) {
	if renderer == nil {
		return nil, fmt.Errorf("build MySQL Agent schema: renderer is required")
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	statement, _, err := ormschema.NewIndex(renderer, "idx_agent_run_task_takeover_v1", plan.RunTable).
		Columns("run_kind", "tenant_id", "status", "lease_expires_at").Build()
	if err != nil {
		return nil, fmt.Errorf("build MySQL Agent Task takeover index: %w", err)
	}
	return []string{statement}, nil
}

func (Engine) SupportsAgentTaskAtomicClaim() bool { return false }

func (Engine) BuildAgentTaskClaimUpdate(builder *query.UpdateBuilder, _ []string) (string, []any, bool, error) {
	statement, args, err := builder.Build()
	return statement, args, false, err
}

func (Engine) CommitHarnessAtomically(context.Context, sqlhost.Database, query.Renderer, agentdriver.HarnessAtomicCommitPlan) (agentdriver.HarnessAtomicCommitResult, error) {
	return agentdriver.HarnessAtomicCommitResult{}, nil
}

func (Engine) CommitAgentTaskAdmission(context.Context, sqlhost.Database, query.Renderer, agentdriver.AgentTaskAtomicAdmissionPlan) (agentdriver.AgentTaskAtomicAdmissionResult, error) {
	return agentdriver.AgentTaskAtomicAdmissionResult{}, nil
}

func (Engine) CommitConversationInputAdmission(context.Context, sqlhost.Database, query.Renderer, agentdriver.ConversationInputAdmissionPlan) (agentdriver.ConversationInputAdmissionResult, error) {
	return agentdriver.ConversationInputAdmissionResult{}, nil
}

func (Engine) CommitConversationModelInputFreeze(context.Context, sqlhost.Database, query.Renderer, agentdriver.ConversationModelInputFreezePlan) (agentdriver.ConversationModelInputFreezeResult, error) {
	return agentdriver.ConversationModelInputFreezeResult{}, nil
}

func (Engine) BuildAgentTaskAtomicClaim(query.Renderer, agentdriver.AgentTaskAtomicClaimPlan) (string, []any, bool, error) {
	return "", nil, false, nil
}

func (Engine) BuildConversationAtomicClaim(query.Renderer, agentdriver.ConversationAtomicClaimPlan) (string, []any, bool, error) {
	return "", nil, false, nil
}

func (Engine) BuildAgentTaskSystemCandidate(query.Renderer, agentdriver.AgentTaskSystemCandidatePlan) (string, []any, bool, error) {
	return "", nil, false, nil
}

func (engine Engine) ApplyReadyQueueClaimLock(builder *query.SelectBuilder, _ string, skipLocked bool) (*query.SelectBuilder, error) {
	return engine.ApplyClaimLock(builder, skipLocked)
}

func (engine Engine) ReserveReadyQueueTurn(ctx context.Context, tx *sql.Tx, renderer query.Renderer, clockTable, queueKey string, now int64) (int64, int64, error) {
	return reserveLockedReadyQueueTurn(ctx, tx, renderer, engine.Profile, clockTable, queueKey, now)
}

func (Engine) TryLockReadyQueueRecovery(context.Context, *sql.Tx, query.Renderer, string, string, int64) (bool, error) {
	return true, nil
}

func (engine Engine) TryLockWorkerScope(ctx context.Context, tx *sql.Tx, renderer query.Renderer, table, owner, scopeKey string, _ int64) (bool, error) {
	builder := query.NewSelectBuilder(renderer, table).Columns("checkpoint").Where(query.And(
		query.Equal("owner", owner), query.Equal("scope_key", scopeKey),
	)).Limit(1)
	locked, err := engine.ApplyClaimLock(builder, true)
	if err != nil {
		return false, err
	}
	statement, args, err := locked.Build()
	if err != nil {
		return false, fmt.Errorf("build MySQL Worker Scope nonblocking lock: %w", err)
	}
	var checkpoint int64
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&checkpoint); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("lock MySQL Worker Scope without waiting: %w", err)
	}
	return true, nil
}

func reserveLockedReadyQueueTurn(ctx context.Context, tx *sql.Tx, renderer query.Renderer, profile interface {
	ApplyClaimLock(*query.SelectBuilder, bool, ...string) (*query.SelectBuilder, error)
}, clockTable, queueKey string, now int64) (int64, int64, error) {
	insert, args, err := query.NewInsertBuilder(renderer, clockTable).
		Columns("queue_key", "next_sequence", "last_recovery_at", "updated_at").Values(queueKey, int64(0), int64(0), now).
		OnConflictDoNothing("queue_key").Build()
	if err != nil {
		return 0, 0, err
	}
	if _, err = tx.ExecContext(ctx, insert, args...); err != nil {
		return 0, 0, err
	}
	locked, err := profile.ApplyClaimLock(query.NewSelectBuilder(renderer, clockTable).Columns("next_sequence", "last_recovery_at").Where(query.Equal("queue_key", queueKey)).Limit(1), false)
	if err != nil {
		return 0, 0, err
	}
	statement, args, err := locked.Build()
	if err != nil {
		return 0, 0, err
	}
	var current, lastRecovery int64
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&current, &lastRecovery); err != nil {
		return 0, 0, err
	}
	if current < 0 || current == 1<<63-1 {
		return 0, 0, fmt.Errorf("Ready Queue clock %q is exhausted", queueKey)
	}
	next := current + 1
	update, args, err := query.NewUpdateBuilder(renderer, clockTable).Set("next_sequence", next).Set("updated_at", now).
		Where(query.And(query.Equal("queue_key", queueKey), query.Equal("next_sequence", current))).Build()
	if err != nil {
		return 0, 0, err
	}
	result, err := tx.ExecContext(ctx, update, args...)
	if err != nil {
		return 0, 0, err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return 0, 0, fmt.Errorf("inspect Ready Queue clock %q reservation: %w", queueKey, err)
	}
	if rows != 1 {
		return 0, 0, fmt.Errorf("reserve Ready Queue clock %q: rows=%d", queueKey, rows)
	}
	return next, lastRecovery, nil
}

func (Engine) BuildAgentTaskToolLedgerLock(renderer query.Renderer, table, tenantID string, predicate query.Predicate, columns []string) (string, []any, error) {
	return query.NewTenantSelectBuilder(renderer, table, tenantID).Columns(columns...).Where(predicate).Limit(1).ForUpdate().Build()
}

func (Engine) SupportsHarnessSetBasedMaintenance() bool { return false }
