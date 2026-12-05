package base

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type ConnectionOptions struct{ Path, DSN, Schema string }
type Connection struct {
	DB                       *sql.DB
	Driver, Schema, FilePath string
	ReleaseStartup           func() error
	closeLocal               func() error
}

func (c *Connection) Close() error {
	var err error
	if c.ReleaseStartup != nil {
		if releaseErr := c.ReleaseStartup(); releaseErr != nil {
			err = errors.Join(err, fmt.Errorf("release database startup ownership: %w", releaseErr))
		}
		c.ReleaseStartup = nil
	}
	if c.DB != nil {
		if closeErr := c.DB.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close database pool: %w", closeErr))
		}
		c.DB = nil
	}
	if c.closeLocal != nil {
		if closeErr := c.closeLocal(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("release local database ownership: %w", closeErr))
		}
		c.closeLocal = nil
	}
	return err
}

// LockFile is held for the lifetime of local file ownership.
func LockFile(path string) (func() error, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create database lock directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open database lock file: %w", err)
	}
	if err = lockFileHandle(f); err != nil {
		return nil, errors.Join(
			fmt.Errorf("acquire database lock file: %w", err),
			wrapCleanupError("close database lock file after failed acquisition", f.Close()),
		)
	}
	return sync.OnceValue(func() error {
		return errors.Join(
			wrapCleanupError("unlock database lock file", unlockFileHandle(f)),
			wrapCleanupError("close database lock file", f.Close()),
		)
	}), nil
}
func (c *Connection) SetLocalRelease(release func() error) { c.closeLocal = release }

func wrapCleanupError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", operation, err)
}

// AcquireStartup pins one physical session for the entire recursive migration
// sequence. Engine adapters supply advisory-lock operations; the pool remains
// available to module callbacks. Releasing a broken session discards it.
func AcquireStartup(ctx context.Context, db *sql.DB, try func(context.Context, *sql.Conn) (bool, error), unlock func(context.Context, *sql.Conn) error) (func() error, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("pin database startup session: %w", err)
	}
	discard := func() error {
		// Returning ErrBadConn from Raw is the database/sql protocol for evicting
		// this exact physical session from the pool; it is joined with Close so an
		// unexpected cleanup failure is never hidden.
		rawErr := conn.Raw(func(any) error { return driver.ErrBadConn })
		if errors.Is(rawErr, driver.ErrBadConn) {
			rawErr = nil
		}
		return errors.Join(
			wrapCleanupError("discard host migration lock session", rawErr),
			wrapCleanupError("close discarded host migration lock session", conn.Close()),
		)
	}
	lockCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		ok, err := try(lockCtx, conn)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("acquire host migration lock: %w", err), discard())
		}
		if ok {
			break
		}
		timer := time.NewTimer(50 * time.Millisecond)
		select {
		case <-lockCtx.Done():
			timer.Stop()
			return nil, errors.Join(fmt.Errorf("host migration lock timeout: %w", lockCtx.Err()), discard())
		case <-timer.C:
		}
	}
	return sync.OnceValue(func() error {
		// Unlock is a cleanup boundary: retain request values while allowing the
		// advisory lock to be released even when startup's cancellation fired.
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := unlock(releaseCtx, conn); err != nil {
			return errors.Join(fmt.Errorf("release host migration lock: %w", err), discard())
		}
		if err := conn.Close(); err != nil {
			return fmt.Errorf("close host migration lock session: %w", err)
		}
		return nil
	}), nil
}
