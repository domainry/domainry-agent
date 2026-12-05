package sqlite

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/domainry/domainry-agent/internal/infrastructure/persistence/base"
	"github.com/domainry/domainry-foundation/telemetry"
	ormsqlite "github.com/domainry/domainry-orm/sqlite"
	_ "modernc.org/sqlite"
)

func OpenConnection(ctx context.Context, options base.ConnectionOptions) (_ *base.Connection, resultErr error) {
	if options.Path == "" || options.DSN != "" || options.Schema != "" {
		return nil, fmt.Errorf("SQLite requires DatabasePath and no DSN/schema")
	}
	path, err := filepath.Abs(options.Path)
	if err != nil {
		return nil, fmt.Errorf("resolve SQLite database path: %w", err)
	}
	release, err := base.LockFile(path + ".lock")
	if err != nil {
		return nil, fmt.Errorf("acquire SQLite database ownership: %w", err)
	}
	c := &base.Connection{Driver: "sqlite", FilePath: path}
	c.SetLocalRelease(release)
	defer func() {
		if resultErr != nil {
			resultErr = errors.Join(resultErr, c.Close())
		}
	}()
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("initialize SQLite database file: %w", err)
	}
	if err = file.Close(); err != nil {
		return nil, fmt.Errorf("close SQLite database file after initialization: %w", err)
	}
	config := ormsqlite.DefaultOwnedConnectionConfig(path)
	config.MaxOpenConnections, config.MaxIdleConnections = 1, 1
	dsn, err := config.DSN()
	if err != nil {
		return nil, fmt.Errorf("build SQLite owned connection DSN: %w", err)
	}
	c.DB, err = telemetry.OpenObservedSQL("sqlite", dsn, "runtime", nil)
	if err != nil {
		return nil, fmt.Errorf("open SQLite observed connection: %w", err)
	}
	if err = ormsqlite.InitializeOwned(ctx, c.DB, config); err != nil {
		return nil, fmt.Errorf("initialize SQLite owned connection: %w", err)
	}
	return c, nil
}
