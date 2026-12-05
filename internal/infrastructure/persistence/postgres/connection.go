package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/base"
	"github.com/domainry/domainry-orm/dialect"
	"github.com/domainry/domainry-orm/migration"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// ConnectionPolicy is the immutable production PostgreSQL session and pool
// contract. Applying it before the first connection opens prevents workers,
// migrations and recovery paths from silently using different timeout rules.
type ConnectionPolicy struct {
	maxOpenConnections int
	maxIdleConnections int
	connectionLifetime time.Duration
	connectionIdleTime time.Duration
	connectTimeout     time.Duration
	statementTimeout   time.Duration
	lockTimeout        time.Duration
	idleInTransaction  time.Duration
	isolation          string
}

func productionConnectionPolicy() ConnectionPolicy {
	return ConnectionPolicy{
		maxOpenConnections: 8,
		maxIdleConnections: 8,
		connectionLifetime: 5 * time.Minute,
		connectionIdleTime: time.Minute,
		connectTimeout:     5 * time.Second,
		statementTimeout:   30 * time.Second,
		lockTimeout:        5 * time.Second,
		idleInTransaction:  30 * time.Second,
		isolation:          "read committed",
	}
}

func (policy ConnectionPolicy) applyConfig(config *pgx.ConnConfig) error {
	if config == nil || policy.maxOpenConnections < 1 || policy.maxIdleConnections < 0 || policy.maxIdleConnections > policy.maxOpenConnections || policy.connectionLifetime <= 0 || policy.connectionIdleTime <= 0 || policy.connectTimeout <= 0 || policy.statementTimeout <= 0 || policy.lockTimeout <= 0 || policy.idleInTransaction <= 0 || policy.isolation == "" {
		return fmt.Errorf("PostgreSQL connection policy is invalid")
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = make(map[string]string, 4)
	}
	config.ConnectTimeout = policy.connectTimeout
	config.RuntimeParams["statement_timeout"] = fmt.Sprintf("%d", policy.statementTimeout.Milliseconds())
	config.RuntimeParams["lock_timeout"] = fmt.Sprintf("%d", policy.lockTimeout.Milliseconds())
	config.RuntimeParams["idle_in_transaction_session_timeout"] = fmt.Sprintf("%d", policy.idleInTransaction.Milliseconds())
	config.RuntimeParams["default_transaction_isolation"] = policy.isolation
	return nil
}

func (policy ConnectionPolicy) applyPool(database *sql.DB) error {
	if database == nil {
		return fmt.Errorf("PostgreSQL connection pool is required")
	}
	database.SetMaxOpenConns(policy.maxOpenConnections)
	database.SetMaxIdleConns(policy.maxIdleConnections)
	database.SetConnMaxLifetime(policy.connectionLifetime)
	database.SetConnMaxIdleTime(policy.connectionIdleTime)
	return nil
}

func OpenConnection(ctx context.Context, options base.ConnectionOptions) (_ *base.Connection, resultErr error) {
	if options.DSN == "" {
		return nil, fmt.Errorf("PostgreSQL DatabaseDSN is required")
	}
	config, err := pgx.ParseConfig(options.DSN)
	if err != nil {
		return nil, fmt.Errorf("parse PostgreSQL connection configuration: %w", err)
	}
	policy := productionConnectionPolicy()
	if err = policy.applyConfig(config); err != nil {
		return nil, fmt.Errorf("apply PostgreSQL connection policy: %w", err)
	}
	namespace := options.Schema
	if namespace == "" {
		namespace = "public"
	}
	d, err := dialect.New(dialect.Postgres)
	if err != nil {
		return nil, fmt.Errorf("initialize PostgreSQL dialect: %w", err)
	}
	config.RuntimeParams["search_path"] = d.Identifier(namespace)
	c := &base.Connection{DB: stdlib.OpenDB(*config), Driver: "postgres", Schema: namespace}
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, c.Close())
		}
	}()
	if err = policy.applyPool(c.DB); err != nil {
		return nil, fmt.Errorf("apply PostgreSQL pool policy: %w", err)
	}
	if err = c.DB.PingContext(ctx); err != nil {
		return nil, fmt.Errorf("connect PostgreSQL database: %w", err)
	}
	key := migration.NamespacedLockKey("domainry_host", namespace)
	// ORM has no advisory-lock or CREATE SCHEMA builder. Only this adapter owns
	// these dialect operations, with a pinned session and quoted identifiers.
	c.ReleaseStartup, err = base.AcquireStartup(ctx, c.DB, func(ctx context.Context, conn *sql.Conn) (bool, error) {
		var acquired bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock(hashtextextended($1, 0))", key).Scan(&acquired); err != nil {
			return false, fmt.Errorf("query PostgreSQL startup advisory lock: %w", err)
		}
		return acquired, nil
	}, func(ctx context.Context, conn *sql.Conn) error {
		var released bool
		if err := conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock(hashtextextended($1, 0))", key).Scan(&released); err != nil {
			return fmt.Errorf("query PostgreSQL startup advisory unlock: %w", err)
		}
		if !released {
			return fmt.Errorf("host migration lock was lost")
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("acquire PostgreSQL startup lock: %w", err)
	}
	if _, err = c.DB.ExecContext(ctx, "CREATE SCHEMA IF NOT EXISTS "+d.Identifier(namespace)); err != nil {
		return nil, fmt.Errorf("ensure PostgreSQL schema %q: %w", namespace, err)
	}
	return c, nil
}
