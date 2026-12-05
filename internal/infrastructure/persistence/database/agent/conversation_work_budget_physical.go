package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-orm/query"
)

func (s *ConversationStore) readConversationWorkReservations(ctx context.Context, db conversationDB, root string, a sdk.ConversationAuthority, ledger *conversationWorkLedger) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkReservationTable).Columns(
		"reservation_key", "owner_key", "delegation_id", "conversation_id", "run_id", "effect_id", "step_no", "model_attempt", "fencing_token",
		"input_token_upper_bound", "max_output_tokens", "max_duration_milliseconds",
		"price_input_per_million", "price_output_per_million", "price_currency", "price_basis", "price_updated_at",
		"counted", "started_at",
	).Where(workLedgerScope(a, root)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation work reservation set read: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read Conversation work reservation set: %w", err)
	}
	for rows.Next() {
		var key string
		var item conversationWorkReservation
		var priceInput, priceOutput sql.NullFloat64
		var priceCurrency string
		var priceBasis sql.NullString
		var priceUpdatedAt, startedAt int64
		if err = rows.Scan(
			&key, &item.OwnerKey, &item.DelegationID, &item.ConversationID, &item.RunID, &item.EffectID, &item.Step, &item.ModelAttempt, &item.Fence,
			&item.InputTokenUpperBound, &item.MaxOutputTokens, &item.MaxDurationMilliseconds,
			&priceInput, &priceOutput, &priceCurrency, &priceBasis, &priceUpdatedAt,
			&item.Counted, &startedAt,
		); err != nil {
			return errorsJoinClose(fmt.Errorf("scan Conversation work reservation: %w", err), rows)
		}
		if key == "" || item.OwnerKey == "" || item.ConversationID == "" || item.RunID == "" || item.EffectID == "" || item.Step < 0 || item.ModelAttempt < 1 || item.Fence < 1 || item.InputTokenUpperBound < 1 || item.MaxOutputTokens < 1 || item.MaxDurationMilliseconds < 1 || startedAt < 1 {
			return errorsJoinClose(fmt.Errorf("Conversation work reservation physical projection is invalid"), rows)
		}
		if priceInput.Valid != priceOutput.Valid {
			return errorsJoinClose(fmt.Errorf("Conversation work reservation price projection is incomplete"), rows)
		}
		if priceInput.Valid {
			item.Price = &sdk.ConversationModelPrice{
				Currency:         priceCurrency,
				InputPerMillion:  priceInput.Float64,
				OutputPerMillion: priceOutput.Float64,
				Basis:            priceBasis.String,
				UpdatedAt:        time.UnixMilli(priceUpdatedAt).UTC(),
			}
		}
		item.StartedAt = time.UnixMilli(startedAt).UTC()
		ledger.Reservations[key] = item
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(fmt.Errorf("iterate Conversation work reservation set: %w", err), rows)
	}
	return rows.Close()
}

func (s *ConversationStore) readConversationWorkAllocations(ctx context.Context, db conversationDB, root string, a sdk.ConversationAuthority, ledger *conversationWorkLedger) error {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkAllocationTable).Columns(
		"delegation_id", "usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_calls", "usage_tool_calls",
		"usage_model_cost", "usage_currency", "usage_cost_known", "usage_started_at", "repeated_tool_calls", "updated_at",
	).Where(workLedgerScope(a, root)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation work allocation set read: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read Conversation work allocation set: %w", err)
	}
	for rows.Next() {
		var delegationID string
		var allocation conversationWorkAllocation
		var repeated int64
		var startedAt, updatedAt int64
		if err = rows.Scan(
			&delegationID,
			&allocation.Usage.InputTokens,
			&allocation.Usage.OutputTokens,
			&allocation.Usage.DurationMilliseconds,
			&allocation.Usage.ModelCalls,
			&allocation.Usage.ToolCalls,
			&allocation.Usage.ModelCost,
			&allocation.Usage.Currency,
			&allocation.Usage.CostKnown,
			&startedAt,
			&repeated,
			&updatedAt,
		); err != nil {
			return errorsJoinClose(fmt.Errorf("scan Conversation work allocation: %w", err), rows)
		}
		if delegationID == "" || repeated < 0 || startedAt < 1 || updatedAt < 1 {
			return errorsJoinClose(fmt.Errorf("Conversation work allocation physical projection is invalid"), rows)
		}
		allocation.Usage.StartedAt = time.UnixMilli(startedAt).UTC()
		allocation.RepeatedToolCalls = int(repeated)
		allocation.UpdatedAt = time.UnixMilli(updatedAt).UTC()
		allocation.ToolFingerprints = map[string]int{}
		ledger.Allocations[delegationID] = allocation
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(fmt.Errorf("iterate Conversation work allocation set: %w", err), rows)
	}
	if err = rows.Close(); err != nil {
		return fmt.Errorf("close Conversation work allocation set: %w", err)
	}

	statement, args, err = query.NewSelectBuilder(s.store.Renderer(), conversationWorkToolFingerprintTable).Columns(
		"delegation_id", "fingerprint", "call_count",
	).Where(workLedgerScope(a, root)).Build()
	if err != nil {
		return fmt.Errorf("build Conversation work fingerprint set read: %w", err)
	}
	rows, err = db.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read Conversation work fingerprint set: %w", err)
	}
	for rows.Next() {
		var delegationID, fingerprint string
		var count int
		if err = rows.Scan(&delegationID, &fingerprint, &count); err != nil {
			return errorsJoinClose(fmt.Errorf("scan Conversation work fingerprint: %w", err), rows)
		}
		allocation, ok := ledger.Allocations[delegationID]
		if !ok || fingerprint == "" || count < 1 {
			return errorsJoinClose(fmt.Errorf("Conversation work fingerprint physical projection is invalid"), rows)
		}
		allocation.ToolFingerprints[fingerprint] = count
		ledger.Allocations[delegationID] = allocation
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(fmt.Errorf("iterate Conversation work fingerprint set: %w", err), rows)
	}
	return rows.Close()
}

func (s *ConversationStore) readConversationWorkAllocation(ctx context.Context, db conversationDB, root, delegationID string, a sdk.ConversationAuthority) (sdk.ConversationWorkAllocation, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkAllocationTable).Columns(
		"usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_calls", "usage_tool_calls",
		"usage_model_cost", "usage_currency", "usage_cost_known", "usage_started_at", "repeated_tool_calls", "updated_at",
	).Where(query.And(workLedgerScope(a, root), query.Equal("delegation_id", delegationID))).Build()
	if err != nil {
		return sdk.ConversationWorkAllocation{}, fmt.Errorf("build Conversation work allocation read: %w", err)
	}
	var allocation sdk.ConversationWorkAllocation
	var repeated, startedAt, updatedAt int64
	err = db.QueryRowContext(ctx, statement, args...).Scan(
		&allocation.Usage.InputTokens,
		&allocation.Usage.OutputTokens,
		&allocation.Usage.DurationMilliseconds,
		&allocation.Usage.ModelCalls,
		&allocation.Usage.ToolCalls,
		&allocation.Usage.ModelCost,
		&allocation.Usage.Currency,
		&allocation.Usage.CostKnown,
		&startedAt,
		&repeated,
		&updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return sdk.ConversationWorkAllocation{}, nil
	}
	if err != nil {
		return sdk.ConversationWorkAllocation{}, fmt.Errorf("read Conversation work allocation: %w", err)
	}
	if repeated < 0 || startedAt < 1 || updatedAt < 1 {
		return sdk.ConversationWorkAllocation{}, fmt.Errorf("Conversation work allocation physical projection is invalid")
	}
	allocation.Usage.StartedAt = time.UnixMilli(startedAt).UTC()
	allocation.RepeatedToolCalls = int(repeated)
	allocation.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return allocation, nil
}

func (s *ConversationStore) replaceConversationWorkChildren(ctx context.Context, tx *sql.Tx, root string, a sdk.ConversationAuthority, ledger conversationWorkLedger) error {
	// The root budget is tenant-serialized. Replacing each bounded child set
	// uses a fixed number of set statements and never calls a single-row Store
	// method in a loop.
	for _, table := range []string{conversationWorkToolFingerprintTable, conversationWorkAllocationTable, conversationWorkReservationTable} {
		statement, args, err := query.NewDeleteBuilder(s.store.Renderer(), table).Where(workLedgerScope(a, root)).Build()
		if err != nil {
			return fmt.Errorf("build replacement delete for %s: %w", table, err)
		}
		if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
			return fmt.Errorf("replace Conversation work child set %s: %w", table, err)
		}
	}

	reservationKeys := make([]string, 0, len(ledger.Reservations))
	for key := range ledger.Reservations {
		reservationKeys = append(reservationKeys, key)
	}
	sort.Strings(reservationKeys)
	if len(reservationKeys) > 0 {
		builder := query.NewInsertBuilder(s.store.Renderer(), conversationWorkReservationTable).Columns(
			"runtime_id", "tenant_id", "root_conversation_id", "reservation_key", "owner_key", "delegation_id", "conversation_id", "run_id", "effect_id", "step_no", "model_attempt", "fencing_token",
			"input_token_upper_bound", "max_output_tokens", "max_duration_milliseconds",
			"price_input_per_million", "price_output_per_million", "price_currency", "price_basis", "price_updated_at", "counted", "started_at",
		)
		for _, key := range reservationKeys {
			item := ledger.Reservations[key]
			var priceInput, priceOutput, priceBasis any
			priceCurrency := ""
			var priceUpdatedAt int64
			if item.Price != nil {
				priceInput = item.Price.InputPerMillion
				priceOutput = item.Price.OutputPerMillion
				priceCurrency = item.Price.Currency
				if item.Price.Basis != "" {
					priceBasis = item.Price.Basis
				}
				priceUpdatedAt = item.Price.UpdatedAt.UnixMilli()
			}
			builder.Values(
				a.RuntimeID, a.TenantID, root, key, item.OwnerKey, item.DelegationID, item.ConversationID, item.RunID, item.EffectID, item.Step, item.ModelAttempt, item.Fence,
				item.InputTokenUpperBound, item.MaxOutputTokens, item.MaxDurationMilliseconds,
				priceInput, priceOutput, priceCurrency, priceBasis, priceUpdatedAt, item.Counted, item.StartedAt.UnixMilli(),
			)
		}
		statement, args, err := builder.Build()
		if err != nil {
			return fmt.Errorf("build Conversation work reservation batch: %w", err)
		}
		if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
			return fmt.Errorf("insert Conversation work reservation batch: %w", err)
		}
	}

	allocationIDs := make([]string, 0, len(ledger.Allocations))
	for delegationID := range ledger.Allocations {
		allocationIDs = append(allocationIDs, delegationID)
	}
	sort.Strings(allocationIDs)
	if len(allocationIDs) == 0 {
		return nil
	}
	allocations := query.NewInsertBuilder(s.store.Renderer(), conversationWorkAllocationTable).Columns(
		"runtime_id", "tenant_id", "root_conversation_id", "delegation_id",
		"usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_calls", "usage_tool_calls",
		"usage_model_cost", "usage_currency", "usage_cost_known", "usage_started_at", "repeated_tool_calls", "updated_at",
	)
	fingerprints := query.NewInsertBuilder(s.store.Renderer(), conversationWorkToolFingerprintTable).Columns(
		"runtime_id", "tenant_id", "root_conversation_id", "delegation_id", "fingerprint", "call_count",
	)
	fingerprintCount := 0
	for _, delegationID := range allocationIDs {
		allocation := ledger.Allocations[delegationID]
		allocations.Values(
			a.RuntimeID, a.TenantID, root, delegationID,
			allocation.Usage.InputTokens, allocation.Usage.OutputTokens, allocation.Usage.DurationMilliseconds, allocation.Usage.ModelCalls, allocation.Usage.ToolCalls,
			allocation.Usage.ModelCost, allocation.Usage.Currency, allocation.Usage.CostKnown, allocation.Usage.StartedAt.UnixMilli(), allocation.RepeatedToolCalls, allocation.UpdatedAt.UnixMilli(),
		)
		keys := make([]string, 0, len(allocation.ToolFingerprints))
		for fingerprint := range allocation.ToolFingerprints {
			keys = append(keys, fingerprint)
		}
		sort.Strings(keys)
		for _, fingerprint := range keys {
			fingerprints.Values(a.RuntimeID, a.TenantID, root, delegationID, fingerprint, allocation.ToolFingerprints[fingerprint])
			fingerprintCount++
		}
	}
	statement, args, err := allocations.Build()
	if err != nil {
		return fmt.Errorf("build Conversation work allocation batch: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("insert Conversation work allocation batch: %w", err)
	}
	if fingerprintCount == 0 {
		return nil
	}
	statement, args, err = fingerprints.Build()
	if err != nil {
		return fmt.Errorf("build Conversation work fingerprint batch: %w", err)
	}
	if _, err = tx.ExecContext(ctx, statement, args...); err != nil {
		return fmt.Errorf("insert Conversation work fingerprint batch: %w", err)
	}
	return nil
}

func (s *ConversationStore) deleteConversationWorkRows(ctx context.Context, db conversationDB, predicate query.Predicate) (map[string]int64, error) {
	counts := make(map[string]int64, 4)
	// Cross-table deletion cannot be one portable SQL statement. The number of
	// statements is fixed by the schema, never by the number of reservations or
	// delegations being removed.
	for _, table := range []string{
		conversationWorkToolFingerprintTable,
		conversationWorkAllocationTable,
		conversationWorkReservationTable,
		conversationWorkBudgetTable,
	} {
		statement, args, err := query.NewDeleteBuilder(s.store.Renderer(), table).Where(predicate).Build()
		if err != nil {
			return nil, fmt.Errorf("build Conversation work ledger delete for %s: %w", table, err)
		}
		result, err := db.ExecContext(ctx, statement, args...)
		if err != nil {
			return nil, fmt.Errorf("delete Conversation work ledger rows from %s: %w", table, err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("read Conversation work ledger delete count for %s: %w", table, err)
		}
		counts[table] = count
	}
	return counts, nil
}
