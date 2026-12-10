package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	"github.com/domainry/domainry-orm/query"
	ormschema "github.com/domainry/domainry-orm/schema"
	"github.com/domainry/domainry-orm/sqlhost"
	ormsqlite "github.com/domainry/domainry-orm/sqlite"
)

type Engine struct{ ormsqlite.Profile }

func NewEngine() agentdriver.Engine { return Engine{Profile: ormsqlite.NewProfile()} }

func (Engine) SupportsHarnessAtomicCommit() bool { return false }

func (Engine) BuildAgentSchemaDialectStatements(renderer ormschema.Renderer, plan agentdriver.AgentSchemaPlan) ([]string, error) {
	if renderer == nil {
		return nil, fmt.Errorf("build SQLite Agent schema: renderer is required")
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	identifier := renderer.Identifier
	takeover := "CREATE INDEX " + identifier("idx_agent_run_task_takeover_v1") + " ON " + renderer.Table(plan.RunTable) + " (" +
		strings.Join([]string{identifier("tenant_id"), identifier("lease_expires_at")}, ", ") + ") WHERE " +
		identifier("run_kind") + " = 'task' AND " + identifier("status") + " = 'running'"
	return []string{takeover}, nil
}

func (Engine) SupportsAgentTaskAtomicClaim() bool { return false }

func (Engine) BuildAgentTaskClaimUpdate(builder *query.UpdateBuilder, columns []string) (string, []any, bool, error) {
	statement, args, err := builder.Returning(columns...).Build()
	return statement, args, true, err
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
	insert, args, err := query.NewInsertBuilder(renderer, clockTable).
		Columns("queue_key", "next_sequence", "last_recovery_at", "updated_at").Values(queueKey, int64(0), int64(0), now).
		OnConflictDoNothing("queue_key").Build()
	if err != nil {
		return 0, 0, err
	}
	if _, err = tx.ExecContext(ctx, insert, args...); err != nil {
		return 0, 0, err
	}
	statement, args, err := query.NewUpdateBuilder(renderer, clockTable).
		SetExpression("next_sequence", query.Add(query.Column("next_sequence"), query.Value(int64(1)))).Set("updated_at", now).
		Where(query.Equal("queue_key", queueKey)).Returning("next_sequence", "last_recovery_at").Build()
	if err != nil {
		return 0, 0, err
	}
	var sequence, lastRecovery int64
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&sequence, &lastRecovery); err != nil {
		return 0, 0, err
	}
	return sequence, lastRecovery, nil
}

func (Engine) TryLockReadyQueueRecovery(context.Context, *sql.Tx, query.Renderer, string, string, int64) (bool, error) {
	return true, nil
}

func (Engine) TryLockWorkerScope(ctx context.Context, tx *sql.Tx, renderer query.Renderer, table, owner, scopeKey string, now int64) (bool, error) {
	statement, args, err := query.NewUpdateBuilder(renderer, table).
		SetExpression("checkpoint", query.Add(query.Column("checkpoint"), query.Value(int64(1)))).Set("updated_at", now).
		Where(query.And(query.Equal("owner", owner), query.Equal("scope_key", scopeKey))).Build()
	if err != nil {
		return false, fmt.Errorf("build SQLite Worker Scope lock: %w", err)
	}
	result, err := tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return false, fmt.Errorf("lock SQLite Worker Scope: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("inspect SQLite Worker Scope lock: %w", err)
	}
	return rows == 1, nil
}

func (Engine) BuildAgentTaskToolLedgerLock(renderer query.Renderer, table, tenantID string, predicate query.Predicate, columns []string) (string, []any, error) {
	return query.NewTenantUpdateBuilder(renderer, table, tenantID).
		SetExpression("updated_at", query.Column("updated_at")).
		Where(predicate).Returning(columns...).Build()
}

func (Engine) SupportsHarnessSetBasedMaintenance() bool { return false }
