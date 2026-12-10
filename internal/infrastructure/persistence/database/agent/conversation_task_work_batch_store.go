package agent

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-orm/query"
)

const conversationTaskWorkBatchLimit = 256

type conversationTaskWorkBatchKey struct {
	root         string
	delegationID string
}

func (s *ConversationStore) ConversationTaskWorkBatch(ctx context.Context, requests []dataaccess.ConversationTaskWorkQuery) ([]dataaccess.ConversationTaskWorkResult, error) {
	if len(requests) > conversationTaskWorkBatchLimit {
		return nil, conversationError("bad_request", "task_work_limit_exceeded")
	}
	results := make([]dataaccess.ConversationTaskWorkResult, len(requests))
	keys := make([]conversationTaskWorkBatchKey, len(requests))
	valid := make([]bool, len(requests))
	roots := make([]any, 0, len(requests))
	delegationIDs := make([]any, 0, len(requests))
	seenRoots := make(map[string]bool, len(requests))
	seenDelegations := make(map[string]bool, len(requests))
	var authority sdk.ConversationAuthority
	for index, request := range requests {
		results[index].Query = request
		if err := conversationAuthority(request.Authority); err != nil {
			results[index].Err = err
			continue
		}
		if !personalMemoryKey(request.DelegationID) || !personalMemoryKey(request.RootConversationID) {
			results[index].Err = conversationError("bad_request", "task_work_reference_invalid")
			continue
		}
		if authority.Known && conversationOwner(authority) != conversationOwner(request.Authority) {
			return nil, conversationError("bad_request", "task_work_authority_mixed")
		}
		authority = request.Authority
		keys[index], valid[index] = conversationTaskWorkBatchKey{root: request.RootConversationID, delegationID: request.DelegationID}, true
		if !seenRoots[request.RootConversationID] {
			seenRoots[request.RootConversationID] = true
			roots = append(roots, request.RootConversationID)
		}
		if !seenDelegations[request.DelegationID] {
			seenDelegations[request.DelegationID] = true
			delegationIDs = append(delegationIDs, request.DelegationID)
		}
	}
	if len(roots) == 0 {
		return results, nil
	}
	budgets, err := s.readConversationTaskWorkBudgets(ctx, authority, roots)
	if err != nil {
		return nil, err
	}
	allocations, err := s.readConversationTaskWorkAllocations(ctx, authority, roots, delegationIDs)
	if err != nil {
		return nil, err
	}
	for index := range results {
		if !valid[index] {
			continue
		}
		ledger, found := budgets[keys[index].root]
		if !found {
			results[index].Err = conversationError("not_found", "work_budget_unavailable")
			continue
		}
		allocation := allocations[keys[index]]
		if allocation.Usage.StartedAt.IsZero() {
			allocation.Usage.StartedAt = ledger.Usage.StartedAt
			allocation.Usage.Currency = ledger.Budget.Currency
			allocation.Usage.CostKnown = true
		}
		results[index].Work = sdk.ConversationTaskWorkSummary{Budget: ledger.Budget, TotalUsage: ledger.Usage, Allocation: allocation}
	}
	return results, nil
}

func (s *ConversationStore) readConversationTaskWorkBudgets(ctx context.Context, authority sdk.ConversationAuthority, roots []any) (map[string]conversationWorkLedger, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkBudgetTable).Columns(
		"root_conversation_id", "revision", "max_input_tokens", "max_output_tokens", "max_duration_milliseconds", "max_model_cost", "currency",
		"usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_calls", "usage_tool_calls",
		"usage_model_cost", "usage_currency", "usage_cost_known", "usage_started_at", "delegation_count", "updated_at",
	).Where(query.And(query.Equal("runtime_id", authority.RuntimeID), query.Equal("tenant_id", authority.TenantID), query.In("root_conversation_id", roots...))).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Task work budget batch: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task work budget batch: %w", err)
	}
	out := make(map[string]conversationWorkLedger, len(roots))
	for rows.Next() {
		var root string
		var ledger conversationWorkLedger
		var maxCost sql.NullFloat64
		var startedAt, updatedAt int64
		if err = rows.Scan(
			&root, &ledger.Revision, &ledger.Budget.MaxInputTokens, &ledger.Budget.MaxOutputTokens, &ledger.Budget.MaxDurationSeconds, &maxCost, &ledger.Budget.Currency,
			&ledger.Usage.InputTokens, &ledger.Usage.OutputTokens, &ledger.Usage.DurationMilliseconds, &ledger.Usage.ModelCalls, &ledger.Usage.ToolCalls,
			&ledger.Usage.ModelCost, &ledger.Usage.Currency, &ledger.Usage.CostKnown, &startedAt, &ledger.Delegations, &updatedAt,
		); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation Task work budget batch: %w", err), rows)
		}
		if root == "" || ledger.Revision < 1 || ledger.Budget.MaxDurationSeconds < 1 || ledger.Budget.MaxDurationSeconds%1000 != 0 || startedAt < 1 || updatedAt < 1 {
			return nil, errorsJoinClose(fmt.Errorf("Conversation Task work budget projection is invalid"), rows)
		}
		if _, duplicate := out[root]; duplicate {
			return nil, errorsJoinClose(fmt.Errorf("Conversation Task work budget projection is duplicated"), rows)
		}
		ledger.Budget.MaxDurationSeconds /= 1000
		if maxCost.Valid {
			ledger.Budget.MaxModelCost = &maxCost.Float64
		}
		ledger.Usage.StartedAt = time.UnixMilli(startedAt).UTC()
		ledger.UpdatedAt = time.UnixMilli(updatedAt).UTC()
		out[root] = ledger
	}
	if err = errorsJoinClose(rows.Err(), rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Task work budget batch: %w", err)
	}
	return out, nil
}

func (s *ConversationStore) readConversationTaskWorkAllocations(ctx context.Context, authority sdk.ConversationAuthority, roots, delegationIDs []any) (map[conversationTaskWorkBatchKey]sdk.ConversationWorkAllocation, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkAllocationTable).Columns(
		"root_conversation_id", "delegation_id", "usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_calls", "usage_tool_calls",
		"usage_model_cost", "usage_currency", "usage_cost_known", "usage_started_at", "repeated_tool_calls", "updated_at",
	).Where(query.And(
		query.Equal("runtime_id", authority.RuntimeID), query.Equal("tenant_id", authority.TenantID),
		query.In("root_conversation_id", roots...), query.In("delegation_id", delegationIDs...),
	)).Build()
	if err != nil {
		return nil, fmt.Errorf("build Conversation Task work allocation batch: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, fmt.Errorf("read Conversation Task work allocation batch: %w", err)
	}
	out := make(map[conversationTaskWorkBatchKey]sdk.ConversationWorkAllocation, len(delegationIDs))
	for rows.Next() {
		var key conversationTaskWorkBatchKey
		var allocation sdk.ConversationWorkAllocation
		var repeated, startedAt, updatedAt int64
		if err = rows.Scan(
			&key.root, &key.delegationID, &allocation.Usage.InputTokens, &allocation.Usage.OutputTokens, &allocation.Usage.DurationMilliseconds,
			&allocation.Usage.ModelCalls, &allocation.Usage.ToolCalls, &allocation.Usage.ModelCost, &allocation.Usage.Currency, &allocation.Usage.CostKnown,
			&startedAt, &repeated, &updatedAt,
		); err != nil {
			return nil, errorsJoinClose(fmt.Errorf("scan Conversation Task work allocation batch: %w", err), rows)
		}
		if key.root == "" || key.delegationID == "" || repeated < 0 || startedAt < 1 || updatedAt < 1 {
			return nil, errorsJoinClose(fmt.Errorf("Conversation Task work allocation projection is invalid"), rows)
		}
		if _, duplicate := out[key]; duplicate {
			return nil, errorsJoinClose(fmt.Errorf("Conversation Task work allocation projection is duplicated"), rows)
		}
		allocation.Usage.StartedAt = time.UnixMilli(startedAt).UTC()
		allocation.RepeatedToolCalls = int(repeated)
		allocation.UpdatedAt = time.UnixMilli(updatedAt).UTC()
		out[key] = allocation
	}
	if err = errorsJoinClose(rows.Err(), rows); err != nil {
		return nil, fmt.Errorf("finish Conversation Task work allocation batch: %w", err)
	}
	return out, nil
}

var _ dataaccess.ConversationTaskWorkBatchReader = (*ConversationStore)(nil)
