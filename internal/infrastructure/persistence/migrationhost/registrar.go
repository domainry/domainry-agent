// Package migrationhost owns the single owner-aware migration ledger used by
// standalone Agent deployments. Embedded deployments receive the equivalent
// registrar from their Runtime host.
package migrationhost

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/domainry/domainry-agent-sdk/modulehost"
	"github.com/domainry/domainry-orm/driver"
	"github.com/domainry/domainry-orm/migration"
	"github.com/domainry/domainry-orm/query"
	"github.com/domainry/domainry-orm/schema"
)

// Registrar is used during sequential startup under the host's exclusive
// startup database lock. It keeps every module in one ledger, partitioned by
// the schema owner supplied by that module.
type Registrar struct {
	DatabaseDriver, Namespace string
	Profile                   driver.Profile
	DB                        modulehost.Database
	Renderer                  modulehost.Dialect
}

func (r *Registrar) Driver() string {
	if r.DatabaseDriver == "" {
		return "sqlite"
	}
	return r.DatabaseDriver
}

func (r *Registrar) Schema() string { return r.Namespace }

func (r *Registrar) Prepare(ctx context.Context) error {
	statement, args, err := schema.NewTableWithRequiredColumns(r.Renderer, "_schema_migrations", schema.Column("id", schema.BigInt()).NotNull().AutoIncrement()).IfNotExists().Columns(
		schema.Column("owner", schema.TextKey(191)).NotNull(),
		schema.Column("version", schema.BigInt()).NotNull(),
		schema.Column("name", schema.TextKey(191)).NotNull(),
		schema.Column("checksum", schema.TextKey(64)).NotNull(),
		schema.Column("dirty", schema.Boolean()).NotNull(),
		schema.Column("applied_at", schema.BigInt()).NotNull(),
	).PrimaryKey("id").Unique("owner", "version").Build()
	if err != nil {
		return fmt.Errorf("build migration ledger schema: %w", err)
	}
	if _, err = r.DB.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("prepare migration ledger: %w", err)
	}
	return nil
}

func (r *Registrar) ApplyOwnedMigrations(ctx context.Context, owner string, migrations []modulehost.SchemaMigration) error {
	for _, value := range migrations {
		migrationValue := value
		if err := r.ApplyOwnedMigration(ctx, owner, migrationValue.Version, migrationValue.Name, migration.Checksum(migrationValue), func(ctx context.Context) (returnErr error) {
			if r.Profile != nil && !r.Profile.Capabilities().TransactionalDDL {
				// DDL migrations are intentionally sequential: statement order is part
				// of the migration contract and the supported engines do not expose a
				// portable batch-DDL API with per-statement failure attribution.
				for statementIndex, statement := range migrationValue.Statements {
					if _, err := r.DB.ExecContext(ctx, statement); err != nil {
						return fmt.Errorf("execute non-transactional migration statement %d: %w", statementIndex+1, err)
					}
				}
				return nil
			}
			tx, err := r.DB.BeginTx(ctx, nil)
			if err != nil {
				return fmt.Errorf("begin migration transaction: %w", err)
			}
			committed := false
			defer func() {
				if !committed {
					if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
						returnErr = errors.Join(returnErr, fmt.Errorf("rollback migration transaction: %w", rollbackErr))
					}
				}
			}()
			for statementIndex, statement := range migrationValue.Statements {
				if _, err := tx.ExecContext(ctx, statement); err != nil {
					return fmt.Errorf("execute transactional migration statement %d: %w", statementIndex+1, err)
				}
			}
			if err = tx.Commit(); err != nil {
				return fmt.Errorf("commit migration transaction: %w", err)
			}
			committed = true
			return nil
		}); err != nil {
			return fmt.Errorf("apply migration %s/%d (%s): %w", owner, migrationValue.Version, migrationValue.Name, err)
		}
	}
	return nil
}

func (r *Registrar) ApplyOwnedMigration(ctx context.Context, owner string, version uint, name, checksum string, apply func(context.Context) error) error {
	if strings.TrimSpace(owner) == "" || version == 0 || name == "" || checksum == "" || apply == nil {
		return fmt.Errorf("invalid host migration")
	}
	predicate := query.And(query.Equal("owner", owner), query.Equal("version", version))
	statement, args, err := query.NewSelectBuilder(r.Renderer, "_schema_migrations").Columns("name", "checksum", "dirty").Where(predicate).Build()
	if err != nil {
		return fmt.Errorf("build migration %s/%d ledger lookup: %w", owner, version, err)
	}
	var previousName, previousChecksum string
	var dirty bool
	err = r.DB.QueryRowContext(ctx, statement, args...).Scan(&previousName, &previousChecksum, &dirty)
	if err == nil {
		if dirty {
			return fmt.Errorf("migration %s/%d is dirty; inspect the failed migration before restarting", owner, version)
		}
		if name != previousName || checksum != previousChecksum {
			return fmt.Errorf("migration %s/%d checksum drift", owner, version)
		}
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read migration %s/%d ledger state: %w", owner, version, err)
	}
	statement, args, err = query.NewInsertBuilder(r.Renderer, "_schema_migrations").Columns("owner", "version", "name", "checksum", "dirty", "applied_at").Values(owner, version, name, checksum, true, int64(0)).Build()
	if err != nil {
		return fmt.Errorf("build migration %s/%d dirty marker: %w", owner, version, err)
	}
	if _, err = r.DB.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("record migration %s/%d dirty marker: %w", owner, version, err)
	}
	if err = apply(ctx); err != nil {
		return fmt.Errorf("apply %s/%d: %w", owner, version, err)
	}
	statement, args, err = query.NewUpdateBuilder(r.Renderer, "_schema_migrations").Set("dirty", false).Set("applied_at", time.Now().UTC().UnixMilli()).Where(predicate).Build()
	if err != nil {
		return fmt.Errorf("build migration %s/%d completion marker: %w", owner, version, err)
	}
	if _, err = r.DB.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("record migration %s/%d completion: %w", owner, version, err)
	}
	return nil
}
