package agent

import (
	"database/sql"
	"errors"
	"fmt"
)

// rollbackSQLTransaction preserves a cleanup failure alongside the operation
// error. A successful Commit makes Rollback return sql.ErrTxDone, which is the
// only non-error cleanup result intentionally ignored here.
func rollbackSQLTransaction(tx *sql.Tx, operation string, returnErr *error) {
	if tx == nil || returnErr == nil {
		return
	}
	if err := tx.Rollback(); err != nil && !errors.Is(err, sql.ErrTxDone) {
		*returnErr = errors.Join(*returnErr, fmt.Errorf("rollback %s: %w", operation, err))
	}
}
