package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	ormpostgres "github.com/domainry/domainry-orm/postgres"
	"github.com/domainry/domainry-orm/query"
	ormschema "github.com/domainry/domainry-orm/schema"
)

type Engine struct{ ormpostgres.Profile }

func NewEngine() agentdriver.Engine { return Engine{Profile: ormpostgres.NewProfile()} }

func (Engine) SupportsHarnessAtomicCommit() bool { return true }

func (Engine) BuildAgentSchemaDialectStatements(renderer ormschema.Renderer, plan agentdriver.AgentSchemaPlan) ([]string, error) {
	if renderer == nil {
		return nil, fmt.Errorf("build PostgreSQL Agent schema: renderer is required")
	}
	if err := plan.Validate(); err != nil {
		return nil, err
	}
	identifier := renderer.Identifier
	takeover := "CREATE INDEX " + identifier("idx_agent_run_task_takeover_v1") + " ON " + renderer.Table(plan.RunTable) + " (" +
		strings.Join([]string{identifier("tenant_id"), identifier("lease_expires_at")}, ", ") + ") WHERE " +
		identifier("run_kind") + " = 'task' AND " + identifier("status") + " = 'running'"
	return []string{"CREATE SEQUENCE IF NOT EXISTS " + renderer.Table(plan.SchedulerSequence), takeover}, nil
}

func (Engine) SupportsAgentTaskAtomicClaim() bool { return true }

func (Engine) BuildAgentTaskClaimUpdate(builder *query.UpdateBuilder, columns []string) (string, []any, bool, error) {
	statement, args, err := builder.Returning(columns...).Build()
	return statement, args, true, err
}

func (Engine) ApplyReadyQueueClaimLock(builder *query.SelectBuilder, target string, skipLocked bool) (*query.SelectBuilder, error) {
	modifiers := make([]string, 0, 1)
	if skipLocked {
		modifiers = append(modifiers, "SKIP LOCKED")
	}
	return builder.ForUpdateOf([]string{target}, modifiers...), nil
}

func (Engine) ReserveReadyQueueTurn(ctx context.Context, tx *sql.Tx, renderer query.Renderer, clockTable, queueKey string, _ int64) (int64, int64, error) {
	var sequence, lastRecovery int64
	statement := "SELECT nextval($1::regclass), COALESCE((SELECT last_recovery_at FROM " + renderer.Table(clockTable) + " WHERE queue_key=$2),0)"
	if err := tx.QueryRowContext(ctx, statement, renderer.Table("_agent_run_scheduler_sequence"), queueKey).Scan(&sequence, &lastRecovery); err != nil {
		return 0, 0, fmt.Errorf("reserve PostgreSQL Ready Queue sequence: %w", err)
	}
	return sequence, lastRecovery, nil
}

func (Engine) TryLockReadyQueueRecovery(ctx context.Context, tx *sql.Tx, renderer query.Renderer, clockTable, queueKey string, lastRecoveryAt int64) (bool, error) {
	builder := query.NewSelectBuilder(renderer, clockTable).Columns("last_recovery_at").Where(query.And(
		query.Equal("queue_key", queueKey), query.Equal("last_recovery_at", lastRecoveryAt),
	)).Limit(1)
	locked := builder.ForUpdate("SKIP LOCKED")
	statement, args, err := locked.Build()
	if err != nil {
		return false, fmt.Errorf("build PostgreSQL Ready Queue recovery lock: %w", err)
	}
	var observed int64
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&observed); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("lock PostgreSQL Ready Queue recovery probe: %w", err)
	}
	return true, nil
}

func (Engine) TryLockWorkerScope(ctx context.Context, tx *sql.Tx, renderer query.Renderer, table, owner, scopeKey string, _ int64) (bool, error) {
	builder := query.NewSelectBuilder(renderer, table).Columns("checkpoint").Where(query.And(
		query.Equal("owner", owner), query.Equal("scope_key", scopeKey),
	)).Limit(1).ForUpdate("SKIP LOCKED")
	statement, args, err := builder.Build()
	if err != nil {
		return false, fmt.Errorf("build PostgreSQL Worker Scope nonblocking lock: %w", err)
	}
	var checkpoint int64
	if err = tx.QueryRowContext(ctx, statement, args...).Scan(&checkpoint); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, fmt.Errorf("lock PostgreSQL Worker Scope without waiting: %w", err)
	}
	return true, nil
}

func (Engine) BuildAgentTaskToolLedgerLock(renderer query.Renderer, table, tenantID string, predicate query.Predicate, columns []string) (string, []any, error) {
	return query.NewTenantSelectBuilder(renderer, table, tenantID).Columns(columns...).Where(predicate).Limit(1).ForUpdate().Build()
}

func (Engine) SupportsHarnessSetBasedMaintenance() bool { return true }
