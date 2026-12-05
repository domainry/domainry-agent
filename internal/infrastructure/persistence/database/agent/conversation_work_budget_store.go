package agent

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-orm/query"
)

type conversationWorkReservation struct {
	persistence.ConversationWorkStepReservation
	OwnerKey       string    `json:"owner_key"`
	DelegationID   string    `json:"delegation_id,omitempty"`
	ConversationID string    `json:"conversation_id"`
	RunID          string    `json:"run_id"`
	EffectID       string    `json:"effect_id"`
	Step           int       `json:"step"`
	ModelAttempt   int       `json:"model_attempt"`
	Fence          int64     `json:"fence"`
	Counted        bool      `json:"counted,omitempty"`
	StartedAt      time.Time `json:"started_at"`
}

type conversationWorkAllocation struct {
	sdk.ConversationWorkAllocation
	ToolFingerprints map[string]int `json:"tool_fingerprints,omitempty"`
}

type conversationWorkLedger struct {
	Revision     int64
	Budget       sdk.ConversationWorkBudget             `json:"budget"`
	Usage        sdk.ConversationWorkUsage              `json:"usage"`
	Delegations  int                                    `json:"delegations"`
	Reservations map[string]conversationWorkReservation `json:"reservations,omitempty"`
	Allocations  map[string]conversationWorkAllocation  `json:"allocations,omitempty"`
	UpdatedAt    time.Time                              `json:"updated_at"`
}

func defaultConversationWorkBudget() sdk.ConversationWorkBudget {
	return sdk.ConversationWorkBudget{MaxInputTokens: 16 * 1024 * 1024, MaxOutputTokens: 1024 * 1024, MaxDurationSeconds: 6 * 60 * 60}
}

func validConversationWorkBudget(value sdk.ConversationWorkBudget) bool {
	if value.MaxInputTokens < 1 || value.MaxInputTokens > 1_000_000_000 || value.MaxOutputTokens < 1 || value.MaxOutputTokens > 100_000_000 || value.MaxDurationSeconds < 1 || value.MaxDurationSeconds > 30*24*60*60 {
		return false
	}
	if value.MaxModelCost == nil {
		return value.Currency == ""
	}
	return *value.MaxModelCost > 0 && !math.IsNaN(*value.MaxModelCost) && !math.IsInf(*value.MaxModelCost, 0) && len(value.Currency) > 0 && len(value.Currency) <= 16
}

func workLedgerScope(a sdk.ConversationAuthority, root string) query.Predicate {
	return query.And(query.Equal("runtime_id", a.RuntimeID), query.Equal("tenant_id", a.TenantID), query.Equal("root_conversation_id", root))
}

func (s *ConversationStore) readConversationWorkLedgerHeader(ctx context.Context, db conversationDB, root string, a sdk.ConversationAuthority) (conversationWorkLedger, bool, error) {
	out := conversationWorkLedger{
		Reservations: map[string]conversationWorkReservation{},
		Allocations:  map[string]conversationWorkAllocation{},
	}
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationWorkBudgetTable).Columns(
		"revision", "max_input_tokens", "max_output_tokens", "max_duration_milliseconds", "max_model_cost", "currency",
		"usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_calls", "usage_tool_calls",
		"usage_model_cost", "usage_currency", "usage_cost_known", "usage_started_at", "delegation_count", "updated_at",
	).Where(workLedgerScope(a, root)).Build()
	if err != nil {
		return out, false, fmt.Errorf("build Conversation work budget read: %w", err)
	}
	var maxCost sql.NullFloat64
	var startedAt, updatedAt int64
	err = db.QueryRowContext(ctx, q, args...).Scan(
		&out.Revision,
		&out.Budget.MaxInputTokens,
		&out.Budget.MaxOutputTokens,
		&out.Budget.MaxDurationSeconds,
		&maxCost,
		&out.Budget.Currency,
		&out.Usage.InputTokens,
		&out.Usage.OutputTokens,
		&out.Usage.DurationMilliseconds,
		&out.Usage.ModelCalls,
		&out.Usage.ToolCalls,
		&out.Usage.ModelCost,
		&out.Usage.Currency,
		&out.Usage.CostKnown,
		&startedAt,
		&out.Delegations,
		&updatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, fmt.Errorf("read Conversation work budget: %w", err)
	}
	if out.Revision < 1 || out.Budget.MaxDurationSeconds < 1 || out.Budget.MaxDurationSeconds%1000 != 0 {
		return out, false, fmt.Errorf("Conversation work budget physical projection is invalid")
	}
	out.Budget.MaxDurationSeconds /= 1000
	if maxCost.Valid {
		out.Budget.MaxModelCost = &maxCost.Float64
	}
	out.Usage.StartedAt = time.UnixMilli(startedAt).UTC()
	out.UpdatedAt = time.UnixMilli(updatedAt).UTC()
	return out, true, nil
}

func (s *ConversationStore) readConversationWorkLedger(ctx context.Context, db conversationDB, root string, a sdk.ConversationAuthority) (conversationWorkLedger, bool, error) {
	out, found, err := s.readConversationWorkLedgerHeader(ctx, db, root, a)
	if err != nil || !found {
		return out, found, err
	}
	if err = s.readConversationWorkReservations(ctx, db, root, a, &out); err != nil {
		return conversationWorkLedger{}, false, err
	}
	if err = s.readConversationWorkAllocations(ctx, db, root, a, &out); err != nil {
		return conversationWorkLedger{}, false, err
	}
	return out, true, nil
}

func (s *ConversationStore) saveConversationWorkLedger(ctx context.Context, tx *sql.Tx, root string, a sdk.ConversationAuthority, ledger conversationWorkLedger, insert bool) error {
	next, err := s.saveConversationWorkLedgerHeader(ctx, tx, root, a, ledger, insert)
	if err != nil {
		return err
	}
	return s.replaceConversationWorkChildren(ctx, tx, root, a, next)
}

func (s *ConversationStore) saveConversationWorkLedgerHeader(ctx context.Context, tx *sql.Tx, root string, a sdk.ConversationAuthority, ledger conversationWorkLedger, insert bool) (conversationWorkLedger, error) {
	ledger.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	var maxCost any
	if ledger.Budget.MaxModelCost != nil {
		maxCost = *ledger.Budget.MaxModelCost
	}
	if insert {
		ledger.Revision = 1
		q, args, err := query.NewInsertBuilder(s.store.Renderer(), conversationWorkBudgetTable).Columns(
			"runtime_id", "tenant_id", "root_conversation_id", "revision",
			"max_input_tokens", "max_output_tokens", "max_duration_milliseconds", "max_model_cost", "currency",
			"usage_input_tokens", "usage_output_tokens", "usage_duration_milliseconds", "usage_model_calls", "usage_tool_calls",
			"usage_model_cost", "usage_currency", "usage_cost_known", "usage_started_at", "delegation_count", "updated_at",
		).Values(
			a.RuntimeID, a.TenantID, root, ledger.Revision,
			ledger.Budget.MaxInputTokens, ledger.Budget.MaxOutputTokens, ledger.Budget.MaxDurationSeconds*1000, maxCost, ledger.Budget.Currency,
			ledger.Usage.InputTokens, ledger.Usage.OutputTokens, ledger.Usage.DurationMilliseconds, ledger.Usage.ModelCalls, ledger.Usage.ToolCalls,
			ledger.Usage.ModelCost, ledger.Usage.Currency, ledger.Usage.CostKnown, ledger.Usage.StartedAt.UnixMilli(), ledger.Delegations, ledger.UpdatedAt.UnixMilli(),
		).Build()
		if err = conversationExec(ctx, tx, q, args, err); err != nil {
			return conversationWorkLedger{}, fmt.Errorf("insert Conversation work budget: %w", err)
		}
		return ledger, nil
	}
	expectedRevision := ledger.Revision
	if expectedRevision < 1 || expectedRevision == math.MaxInt64 {
		return conversationWorkLedger{}, fmt.Errorf("Conversation work budget revision %d is invalid", expectedRevision)
	}
	q, args, err := query.NewUpdateBuilder(s.store.Renderer(), conversationWorkBudgetTable).
		Set("revision", expectedRevision+1).
		Set("max_input_tokens", ledger.Budget.MaxInputTokens).
		Set("max_output_tokens", ledger.Budget.MaxOutputTokens).
		Set("max_duration_milliseconds", ledger.Budget.MaxDurationSeconds*1000).
		Set("max_model_cost", maxCost).
		Set("currency", ledger.Budget.Currency).
		Set("usage_input_tokens", ledger.Usage.InputTokens).
		Set("usage_output_tokens", ledger.Usage.OutputTokens).
		Set("usage_duration_milliseconds", ledger.Usage.DurationMilliseconds).
		Set("usage_model_calls", ledger.Usage.ModelCalls).
		Set("usage_tool_calls", ledger.Usage.ToolCalls).
		Set("usage_model_cost", ledger.Usage.ModelCost).
		Set("usage_currency", ledger.Usage.Currency).
		Set("usage_cost_known", ledger.Usage.CostKnown).
		Set("usage_started_at", ledger.Usage.StartedAt.UnixMilli()).
		Set("delegation_count", ledger.Delegations).
		Set("updated_at", ledger.UpdatedAt.UnixMilli()).
		Where(query.And(workLedgerScope(a, root), query.Equal("revision", expectedRevision))).Build()
	if err = conversationCAS(ctx, tx, q, args, err); err != nil {
		return conversationWorkLedger{}, fmt.Errorf("CAS Conversation work budget revision %d: %w", expectedRevision, err)
	}
	ledger.Revision = expectedRevision + 1
	return ledger, nil
}

func (s *ConversationStore) conversationWorkDelegationCount(ctx context.Context, db conversationDB, root string) (int, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationPeerLinkTable).Projections(query.Project(query.CountAll())).Where(query.And(query.Equal("link_kind", conversationPeerLinkKindDelegation), query.Equal("root_conversation_id", root))).Build()
	if err != nil {
		return 0, err
	}
	var count int
	err = db.QueryRowContext(ctx, q, args...).Scan(&count)
	return count, err
}

func (s *ConversationStore) admitConversationWorkBudget(ctx context.Context, tx *sql.Tx, root string, requested *sdk.ConversationWorkBudget, a sdk.ConversationAuthority) (sdk.ConversationWorkBudget, sdk.ConversationWorkUsage, error) {
	ledger, found, err := s.readConversationWorkLedgerHeader(ctx, tx, root, a)
	if err != nil {
		return sdk.ConversationWorkBudget{}, sdk.ConversationWorkUsage{}, err
	}
	if found {
		if requested != nil {
			equal, compareErr := conversationValuesEqual(*requested, ledger.Budget)
			if compareErr != nil {
				return ledger.Budget, ledger.Usage, fmt.Errorf("compare Conversation work budget: %w", compareErr)
			}
			if !equal {
				return ledger.Budget, ledger.Usage, conversationError("conflict", "work_budget_changed")
			}
		}
		if ledger.Usage.InputTokens >= ledger.Budget.MaxInputTokens || ledger.Usage.OutputTokens >= ledger.Budget.MaxOutputTokens || ledger.Usage.DurationMilliseconds >= ledger.Budget.MaxDurationSeconds*1000 || ledger.Budget.MaxModelCost != nil && ledger.Usage.ModelCost >= *ledger.Budget.MaxModelCost {
			return ledger.Budget, ledger.Usage, conversationError("conflict", "work_budget_exhausted")
		}
		if ledger.Delegations == 0 {
			ledger.Delegations, err = s.conversationWorkDelegationCount(ctx, tx, root)
			if err != nil {
				return ledger.Budget, ledger.Usage, err
			}
		}
		if ledger.Delegations >= 32 {
			return ledger.Budget, ledger.Usage, conversationError("rate_limited", "delegation_limit")
		}
		ledger.Delegations++
		_, err = s.saveConversationWorkLedgerHeader(ctx, tx, root, a, ledger, false)
		return ledger.Budget, ledger.Usage, err
	}
	budget := defaultConversationWorkBudget()
	if requested != nil {
		budget = *requested
	}
	if !validConversationWorkBudget(budget) {
		return budget, sdk.ConversationWorkUsage{}, conversationError("bad_request", "work_budget_invalid")
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	usage := sdk.ConversationWorkUsage{Currency: budget.Currency, CostKnown: true, StartedAt: now}
	ledger = conversationWorkLedger{Budget: budget, Usage: usage, Delegations: 1, Reservations: map[string]conversationWorkReservation{}, Allocations: map[string]conversationWorkAllocation{}, UpdatedAt: now}
	return budget, usage, s.saveConversationWorkLedger(ctx, tx, root, a, ledger, true)
}

func (s *ConversationStore) ConversationWorkBudget(ctx context.Context, id string, a sdk.ConversationAuthority) (sdk.ConversationWorkBudget, sdk.ConversationWorkUsage, error) {
	d, _, err := s.participantDelegation(ctx, s.store.Database(), id, a, "view")
	if err != nil {
		return sdk.ConversationWorkBudget{}, sdk.ConversationWorkUsage{}, err
	}
	ledger, found, err := s.readConversationWorkLedgerHeader(ctx, s.store.Database(), d.RootConversationID, a)
	if err != nil {
		return sdk.ConversationWorkBudget{}, sdk.ConversationWorkUsage{}, err
	}
	if !found {
		return sdk.ConversationWorkBudget{}, sdk.ConversationWorkUsage{}, conversationError("not_found", "work_budget_unavailable")
	}
	return ledger.Budget, ledger.Usage, nil
}

func (s *ConversationStore) ConversationWorkAllocation(ctx context.Context, id string, a sdk.ConversationAuthority) (sdk.ConversationWorkAllocation, error) {
	d, _, err := s.participantDelegation(ctx, s.store.Database(), id, a, "view")
	if err != nil {
		return sdk.ConversationWorkAllocation{}, err
	}
	ledger, found, err := s.readConversationWorkLedgerHeader(ctx, s.store.Database(), d.RootConversationID, a)
	if err != nil {
		return sdk.ConversationWorkAllocation{}, err
	}
	if !found {
		return sdk.ConversationWorkAllocation{}, conversationError("not_found", "work_budget_unavailable")
	}
	allocation, err := s.readConversationWorkAllocation(ctx, s.store.Database(), d.RootConversationID, d.ID, a)
	if err != nil {
		return sdk.ConversationWorkAllocation{}, err
	}
	if allocation.Usage.StartedAt.IsZero() {
		allocation.Usage.StartedAt = ledger.Usage.StartedAt
		allocation.Usage.Currency = ledger.Budget.Currency
		allocation.Usage.CostKnown = true
	}
	return allocation, nil
}

func workReservationKey(claim persistence.ConversationClaim, step int) string {
	return conversationStringsHash(claim.Run.ConversationID, claim.Run.ID, strconv.Itoa(step))
}

func (s *ConversationStore) pruneConversationWorkReservations(ctx context.Context, tx *sql.Tx, ledger *conversationWorkLedger) error {
	if len(ledger.Reservations) == 0 {
		return nil
	}
	type runIdentity struct {
		ownerKey, conversationID, runID string
	}
	type runState struct {
		status         string
		fence, expires int64
	}
	predicates := make([]query.Predicate, 0, len(ledger.Reservations))
	seen := make(map[runIdentity]struct{}, len(ledger.Reservations))
	for _, item := range ledger.Reservations {
		identity := runIdentity{ownerKey: item.OwnerKey, conversationID: item.ConversationID, runID: item.RunID}
		if _, exists := seen[identity]; exists {
			continue
		}
		seen[identity] = struct{}{}
		predicates = append(predicates, query.And(
			query.Equal("owner_key", identity.ownerKey),
			query.Equal("conversation_id", identity.conversationID),
			query.Equal("run_id", identity.runID),
		))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), agentRunTable).
		Columns("owner_key", "conversation_id", "run_id", "status", "fencing_token", "lease_expires_at").
		Where(query.And(agentRunKindPredicate(agentRunKindConversation), query.Or(predicates...))).
		Limit(len(predicates) + 1).Build()
	if err != nil {
		return fmt.Errorf("build active Conversation work reservation Run set: %w", err)
	}
	rows, err := tx.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("read active Conversation work reservation Run set: %w", err)
	}
	states := make(map[runIdentity]runState, len(predicates))
	for rows.Next() {
		var identity runIdentity
		var state runState
		if err = rows.Scan(&identity.ownerKey, &identity.conversationID, &identity.runID, &state.status, &state.fence, &state.expires); err != nil {
			return errorsJoinClose(fmt.Errorf("scan active Conversation work reservation Run: %w", err), rows)
		}
		if _, duplicate := states[identity]; duplicate {
			return errorsJoinClose(fmt.Errorf("active Conversation work reservation Run projection is duplicated"), rows)
		}
		states[identity] = state
	}
	if err = rows.Err(); err != nil {
		return errorsJoinClose(fmt.Errorf("iterate active Conversation work reservation Run set: %w", err), rows)
	}
	if err = rows.Close(); err != nil {
		return fmt.Errorf("close active Conversation work reservation Run set: %w", err)
	}
	now := time.Now().UnixMilli()
	for key, item := range ledger.Reservations {
		state, found := states[runIdentity{ownerKey: item.OwnerKey, conversationID: item.ConversationID, runID: item.RunID}]
		if !found || state.status != "running" || state.fence != item.Fence || state.expires <= now {
			settleAbandonedConversationWork(ledger, item, time.UnixMilli(now).UTC())
			delete(ledger.Reservations, key)
		}
	}
	return nil
}

func settleAbandonedConversationWork(ledger *conversationWorkLedger, item conversationWorkReservation, now time.Time) {
	if !item.Counted {
		return
	}
	duration := now.Sub(item.StartedAt).Milliseconds()
	if duration < 1 {
		duration = 1
	}
	if item.MaxDurationMilliseconds > 0 {
		duration = min(duration, item.MaxDurationMilliseconds)
	}
	ledger.Usage.DurationMilliseconds += duration
	ledger.Usage.CostKnown = false
	if item.DelegationID == "" {
		return
	}
	allocation := workAllocation(ledger, item.DelegationID, now)
	allocation.Usage.DurationMilliseconds += duration
	allocation.Usage.CostKnown = false
	allocation.UpdatedAt = now
	ledger.Allocations[item.DelegationID] = allocation
}

func workReservationCost(item persistence.ConversationWorkStepReservation, input, output int64) float64 {
	if item.Price == nil {
		return 0
	}
	return (float64(input)*item.Price.InputPerMillion + float64(output)*item.Price.OutputPerMillion) / 1_000_000
}

func (s *ConversationStore) workLedgerForClaim(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim) (sdk.ConversationDelegation, conversationWorkLedger, error) {
	if claim.Run.BackgroundTask == nil || claim.Run.BackgroundTask.DelegationID == "" {
		return sdk.ConversationDelegation{}, conversationWorkLedger{}, conversationError("bad_request", "work_budget_unavailable")
	}
	d, err := s.conversationDelegation(ctx, tx, claim.Run.BackgroundTask.DelegationID, claim.Authority)
	if err != nil {
		return d, conversationWorkLedger{}, err
	}
	ledger, found, err := s.readConversationWorkLedger(ctx, tx, d.RootConversationID, claim.Authority)
	if err != nil {
		return d, ledger, err
	}
	if !found {
		return d, ledger, conversationError("conflict", "work_budget_unavailable")
	}
	return d, ledger, nil
}

func workAllocation(ledger *conversationWorkLedger, delegationID string, now time.Time) conversationWorkAllocation {
	allocation := ledger.Allocations[delegationID]
	if allocation.ToolFingerprints == nil {
		allocation.ToolFingerprints = map[string]int{}
	}
	if allocation.Usage.StartedAt.IsZero() {
		allocation.Usage.StartedAt = now
		allocation.Usage.Currency = ledger.Budget.Currency
		allocation.Usage.CostKnown = true
	}
	return allocation
}

func conversationWorkCallFingerprint(call sdk.ConversationToolCall) (string, error) {
	var arguments any
	if err := unmarshalDurableJSON([]byte(call.Arguments), &arguments); err != nil {
		return "", fmt.Errorf("decode Conversation work Tool arguments: %w", err)
	}
	fingerprint, err := conversationValueHash([]any{call.Name, arguments})
	if err != nil {
		return "", fmt.Errorf("hash Conversation work Tool call: %w", err)
	}
	return fingerprint, nil
}
