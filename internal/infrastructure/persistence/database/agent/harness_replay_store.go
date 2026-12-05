package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/domainry/domainry-agent/internal/harness"
	harnessreplay "github.com/domainry/domainry-agent/internal/harness/replay"
	"github.com/domainry/domainry-orm/query"
)

const harnessReplayJournalLimit = 100_000

type harnessReplayQueryContext interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// LoadReplayTrace reads the current Kernel snapshot and the complete ordered
// Journal in one read-only transaction. Query identity/order use physical
// columns; commit_json is an immutable replay value and never drives WHERE,
// CAS, scheduling or recovery selection.
func (s *HarnessCommitStore) LoadReplayTrace(ctx context.Context, runNamespace, scopeKey string, runID harness.RunID) (trace harnessreplay.Trace, returnErr error) {
	if s == nil || s.store == nil || !stableHarnessKey(runNamespace) || !stableHarnessKey(scopeKey) || strings.TrimSpace(string(runID)) == "" {
		return harnessreplay.Trace{}, harnessreplay.ErrTraceInvalid
	}
	tx, err := s.store.Database().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return harnessreplay.Trace{}, fmt.Errorf("begin Harness replay snapshot: %w", err)
	}
	defer func() {
		if rollbackErr := tx.Rollback(); rollbackErr != nil && !errors.Is(rollbackErr, sql.ErrTxDone) {
			returnErr = errors.Join(returnErr, fmt.Errorf("rollback Harness replay snapshot: %w", rollbackErr))
		}
	}()
	trace, err = s.loadReplayTrace(ctx, tx, runNamespace, scopeKey, runID)
	if err != nil {
		return harnessreplay.Trace{}, err
	}
	if err = tx.Commit(); err != nil {
		return harnessreplay.Trace{}, fmt.Errorf("commit Harness replay snapshot read: %w", err)
	}
	return trace, nil
}

func (s *HarnessCommitStore) loadReplayTrace(ctx context.Context, database harnessReplayQueryContext, runNamespace, scopeKey string, runID harness.RunID) (harnessreplay.Trace, error) {
	if s == nil || s.store == nil || database == nil || !stableHarnessKey(runNamespace) || !stableHarnessKey(scopeKey) || strings.TrimSpace(string(runID)) == "" {
		return harnessreplay.Trace{}, harnessreplay.ErrTraceInvalid
	}
	snapshot, found, err := s.loadCommittedState(ctx, database, runNamespace, scopeKey, runID)
	if err != nil {
		return harnessreplay.Trace{}, fmt.Errorf("load Harness replay Run snapshot: %w", err)
	}
	if !found {
		return harnessreplay.Trace{}, harnessreplay.ErrTraceInvalid
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunJournalTable).
		Columns("run_namespace", "scope_key", "run_id", "sequence", "signal_kind", "decision_digest", "commit_digest", "occurred_at", "commit_json").
		Where(query.And(query.Equal("run_namespace", runNamespace), query.Equal("scope_key", scopeKey), query.Equal("run_id", string(runID)))).
		OrderBy(query.Ascending("sequence")).Limit(harnessReplayJournalLimit + 1).Build()
	if err != nil {
		return harnessreplay.Trace{}, err
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return harnessreplay.Trace{}, fmt.Errorf("load Harness replay Journal collection: %w", err)
	}
	entries := make([]harnessreplay.JournalEntry, 0, min(int(snapshot.Revision), harnessReplayJournalLimit))
	for rows.Next() {
		if len(entries) == harnessReplayJournalLimit {
			return harnessreplay.Trace{}, errorsJoinClose(harnessreplay.ErrTraceInvalid, rows)
		}
		var namespace, scope, id, signal, decisionDigest, commitDigest string
		var sequence, occurredAt int64
		var raw []byte
		if err = rows.Scan(&namespace, &scope, &id, &sequence, &signal, &decisionDigest, &commitDigest, &occurredAt, &raw); err != nil {
			return harnessreplay.Trace{}, errorsJoinClose(fmt.Errorf("scan Harness replay Journal entry: %w", err), rows)
		}
		if sequence <= 0 {
			return harnessreplay.Trace{}, errorsJoinClose(harnessreplay.ErrTraceInvalid, rows)
		}
		var request harness.CommitRequest
		if err = json.Unmarshal(raw, &request); err != nil {
			return harnessreplay.Trace{}, errorsJoinClose(fmt.Errorf("decode Harness replay commit at sequence %d: %w", sequence, err), rows)
		}
		entry, entryErr := harnessreplay.NewJournalEntry(harnessreplay.JournalEntrySpec{
			RunNamespace: namespace, ScopeKey: scope, RunID: harness.RunID(id), Sequence: uint64(sequence), Signal: harness.SignalKind(signal),
			DecisionDigest: harness.Digest(decisionDigest), CommitDigest: harness.Digest(commitDigest), OccurredAt: occurredAt, Request: request,
		})
		if entryErr != nil {
			return harnessreplay.Trace{}, errorsJoinClose(fmt.Errorf("validate Harness replay Journal entry %d: %w", sequence, entryErr), rows)
		}
		entries = append(entries, entry)
	}
	if err = rows.Err(); err != nil {
		return harnessreplay.Trace{}, errorsJoinClose(fmt.Errorf("iterate Harness replay Journal: %w", err), rows)
	}
	if err = rows.Close(); err != nil {
		return harnessreplay.Trace{}, fmt.Errorf("close Harness replay Journal: %w", err)
	}
	trace, err := harnessreplay.NewTrace(snapshot.CommittedState, entries)
	if err != nil {
		return harnessreplay.Trace{}, fmt.Errorf("assemble Harness replay trace: %w", err)
	}
	return trace, nil
}

var _ harnessreplay.TraceReader = (*HarnessCommitStore)(nil)
