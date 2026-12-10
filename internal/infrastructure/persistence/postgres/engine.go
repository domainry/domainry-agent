package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	agentdriver "github.com/domainry/domainry-agent/internal/infrastructure/persistence/driver"
	ormdriver "github.com/domainry/domainry-orm/driver"
	ormpostgres "github.com/domainry/domainry-orm/postgres"
	"github.com/domainry/domainry-orm/query"
	ormschema "github.com/domainry/domainry-orm/schema"
	"github.com/domainry/domainry-orm/sqlhost"
	"github.com/jackc/pgx/v5/pgconn"
)

type Engine struct{ ormpostgres.Profile }

func NewEngine() agentdriver.Engine { return Engine{Profile: ormpostgres.NewProfile()} }

// ClassifyError extends the ORM's SQLSTATE classification with transport
// failures that have no PostgreSQL ErrorResponse. In particular, pgx returns
// ErrConnClosed when COMMIT reached the server but its response was lost. The
// caller must treat that result as unknown and re-read its idempotent durable
// fact; classifying it as an ordinary application error would strand a commit
// that may already be visible to every other connection.
func (engine Engine) ClassifyError(err error) ormdriver.ErrorKind {
	if kind := engine.Profile.ClassifyError(err); kind != ormdriver.ErrorUnknown {
		return kind
	}
	if err == nil || errors.Is(err, context.Canceled) {
		return ormdriver.ErrorUnknown
	}
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) && strings.HasPrefix(postgresError.Code, "08") {
		return ormdriver.ErrorUnavailable
	}
	if pgconn.Timeout(err) {
		return ormdriver.ErrorTimeout
	}
	if pgconn.SafeToRetry(err) || errors.Is(err, pgconn.ErrConnClosed) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return ormdriver.ErrorUnavailable
	}
	var networkError net.Error
	if errors.As(err, &networkError) {
		if networkError.Timeout() {
			return ormdriver.ErrorTimeout
		}
		return ormdriver.ErrorUnavailable
	}
	return ormdriver.ErrorUnknown
}

func (Engine) ObserveDatabaseRuntime(ctx context.Context, database sqlhost.Database) (agentdriver.DatabaseRuntimeStats, error) {
	if database == nil {
		return agentdriver.DatabaseRuntimeStats{}, fmt.Errorf("observe PostgreSQL runtime: database is required")
	}
	var waiters int
	var longestMilliseconds float64
	const statement = `SELECT COUNT(*),COALESCE(MAX(EXTRACT(EPOCH FROM (clock_timestamp()-query_start))*1000),0)
FROM pg_stat_activity
WHERE datname=current_database() AND pid<>pg_backend_pid() AND wait_event_type='Lock'`
	if err := database.QueryRowContext(ctx, statement).Scan(&waiters, &longestMilliseconds); err != nil {
		return agentdriver.DatabaseRuntimeStats{}, fmt.Errorf("observe PostgreSQL lock waits: %w", err)
	}
	if waiters < 0 || longestMilliseconds < 0 {
		return agentdriver.DatabaseRuntimeStats{}, fmt.Errorf("observe PostgreSQL lock waits: invalid result")
	}
	return agentdriver.DatabaseRuntimeStats{LockWaiters: waiters, LongestLockWait: time.Duration(longestMilliseconds * float64(time.Millisecond))}, nil
}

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
