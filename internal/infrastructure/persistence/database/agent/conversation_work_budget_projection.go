package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/harness"
)

type conversationWorkBudgetProjectionHandler struct{ store *ConversationStore }

func (conversationWorkBudgetProjectionHandler) HandlerKey() string {
	return enterpriseconversation.WorkBudgetProjectionHandlerKey
}

func (handler conversationWorkBudgetProjectionHandler) ApplyHarnessProjections(ctx context.Context, executor modulehost.Executor, mutations []harness.ProjectionMutation) error {
	if handler.store == nil || handler.store.store == nil || len(mutations) != 1 {
		return fmt.Errorf("Conversation work-budget projection batch is invalid")
	}
	tx, ok := executor.(*sql.Tx)
	if !ok {
		return fmt.Errorf("Conversation work-budget projection requires the Harness SQL transaction")
	}
	mutation := mutations[0]
	if mutation.HandlerKey != enterpriseconversation.WorkBudgetProjectionHandlerKey || mutation.Payload.Version() != 1 {
		return fmt.Errorf("Conversation work-budget projection contract is invalid")
	}
	switch mutation.Payload.Contract() {
	case enterpriseconversation.WorkBudgetStartProjectionContract:
		var projection enterpriseconversation.WorkBudgetStartProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode Conversation work-budget start projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("Conversation work-budget start projection is invalid")
		}
		return handler.store.startConversationWorkBudgetEffects(ctx, tx, projection)
	case enterpriseconversation.WorkBudgetSettleProjectionContract:
		var projection enterpriseconversation.WorkBudgetSettleProjection
		if err := json.Unmarshal(mutation.Payload.Payload(), &projection); err != nil {
			return fmt.Errorf("decode Conversation work-budget settlement projection: %w", err)
		}
		if !projection.Valid() {
			return fmt.Errorf("Conversation work-budget settlement projection is invalid")
		}
		return handler.store.settleConversationWorkBudgetEffects(ctx, tx, projection)
	default:
		return fmt.Errorf("Conversation work-budget projection contract is invalid")
	}
}

func workBudgetProjectionClaim(scope enterpriseconversation.WorkBudgetProjectionScope) agentpersistence.ConversationClaim {
	return agentpersistence.ConversationClaim{
		Authority: scope.Authority,
		Run:       conversationRunIdentity(scope.RunID, scope.ConversationID),
		Owner:     scope.LeaseOwner,
		Fence:     scope.Fence,
	}
}

func (s *ConversationStore) loadConversationWorkProjectionLedger(ctx context.Context, tx *sql.Tx, scope enterpriseconversation.WorkBudgetProjectionScope) (agentpersistence.ConversationClaim, conversationWorkLedger, string, string, error) {
	claim := workBudgetProjectionClaim(scope)
	row, err := s.claimed(ctx, tx, claim)
	if err != nil {
		return claim, conversationWorkLedger{}, "", "", err
	}
	claim.Run = row.Run
	if claim.Run.BackgroundTask == nil || claim.Run.BackgroundTask.DelegationID == "" {
		return claim, conversationWorkLedger{}, "", "", conversationError("conflict", "work_budget_unavailable")
	}
	if err = s.lockConversationTenantCapacity(ctx, tx, claim.Authority); err != nil {
		return claim, conversationWorkLedger{}, "", "", err
	}
	delegation, ledger, err := s.workLedgerForClaim(ctx, tx, claim)
	if err != nil {
		return claim, ledger, "", "", err
	}
	if err = s.pruneConversationWorkReservations(ctx, tx, &ledger); err != nil {
		return claim, ledger, "", "", err
	}
	return claim, ledger, delegation.ID, delegation.RootConversationID, nil
}

func (s *ConversationStore) startConversationWorkBudgetEffects(ctx context.Context, tx *sql.Tx, projection enterpriseconversation.WorkBudgetStartProjection) error {
	if s == nil || tx == nil || !projection.Valid() {
		return fmt.Errorf("Conversation work-budget start projection is invalid")
	}
	claim, ledger, delegationID, rootConversationID, err := s.loadConversationWorkProjectionLedger(ctx, tx, projection.Scope)
	if err != nil {
		return err
	}
	reservedInput, reservedOutput, reservedDuration, reservedCost, err := conversationWorkReservedTotals(ledger)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	for _, item := range projection.Items {
		key := workReservationKey(claim, item.Step)
		if _, exists := ledger.Reservations[key]; exists {
			return conversationError("conflict", "work_budget_reservation_conflict")
		}
		reservation := agentpersistence.ConversationWorkStepReservation{
			InputTokenUpperBound:    item.Reservation.InputTokenUpperBound,
			MaxOutputTokens:         item.Reservation.MaxOutputTokens,
			MaxDurationMilliseconds: item.Reservation.MaxDurationMilliseconds,
			Price:                   item.Reservation.Price,
		}
		if reservedInput, err = checkedConversationWorkAdd(reservedInput, reservation.InputTokenUpperBound); err != nil {
			return err
		}
		if reservedOutput, err = checkedConversationWorkAdd(reservedOutput, reservation.MaxOutputTokens); err != nil {
			return err
		}
		if reservedDuration, err = checkedConversationWorkAdd(reservedDuration, reservation.MaxDurationMilliseconds); err != nil {
			return err
		}
		reservedCost += workReservationCost(reservation, reservation.InputTokenUpperBound, reservation.MaxOutputTokens)
		ledger.Reservations[key] = conversationWorkReservation{
			ConversationWorkStepReservation: reservation,
			OwnerKey:                        conversationOwner(claim.Authority), DelegationID: delegationID,
			ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, EffectID: string(item.EffectID),
			Step: item.Step, ModelAttempt: item.ModelAttempt, Fence: claim.Fence, Counted: true, StartedAt: now,
		}
	}
	budget := ledger.Budget
	if exceedsConversationWorkLimit(ledger.Usage.InputTokens, reservedInput, budget.MaxInputTokens) ||
		exceedsConversationWorkLimit(ledger.Usage.OutputTokens, reservedOutput, budget.MaxOutputTokens) ||
		exceedsConversationWorkLimit(ledger.Usage.DurationMilliseconds, reservedDuration, budget.MaxDurationSeconds*1000) {
		return conversationError("conflict", "work_budget_exhausted")
	}
	if budget.MaxModelCost != nil {
		if !ledger.Usage.CostKnown {
			return conversationError("conflict", "work_budget_price_unavailable")
		}
		for _, item := range projection.Items {
			if item.Reservation.Price == nil || item.Reservation.Price.Currency != budget.Currency {
				return conversationError("conflict", "work_budget_price_unavailable")
			}
		}
		if ledger.Usage.ModelCost+reservedCost > *budget.MaxModelCost+1e-12 {
			return conversationError("conflict", "work_budget_exhausted")
		}
	}
	ledger.Usage.ModelCalls, err = checkedConversationWorkAdd(ledger.Usage.ModelCalls, int64(len(projection.Items)))
	if err != nil {
		return err
	}
	allocation := workAllocation(&ledger, delegationID, now)
	allocation.Usage.ModelCalls, err = checkedConversationWorkAdd(allocation.Usage.ModelCalls, int64(len(projection.Items)))
	if err != nil {
		return err
	}
	allocation.UpdatedAt = now
	ledger.Allocations[delegationID] = allocation
	return s.saveConversationWorkLedger(ctx, tx, rootConversationID, claim.Authority, ledger, false)
}

func (s *ConversationStore) settleConversationWorkBudgetEffects(ctx context.Context, tx *sql.Tx, projection enterpriseconversation.WorkBudgetSettleProjection) error {
	if s == nil || tx == nil || !projection.Valid() {
		return fmt.Errorf("Conversation work-budget settlement projection is invalid")
	}
	claim, ledger, delegationID, rootConversationID, err := s.loadConversationWorkProjectionLedger(ctx, tx, projection.Scope)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	allocation := workAllocation(&ledger, delegationID, now)
	for _, item := range projection.Items {
		key := workReservationKey(claim, item.Step)
		reservation, exists := ledger.Reservations[key]
		if !exists || reservation.Fence != claim.Fence || reservation.EffectID != string(item.EffectID) || reservation.ModelAttempt != item.ModelAttempt {
			return conversationError("conflict", "work_budget_reservation_lost")
		}
		if item.RetainReservation {
			continue
		}
		input, output := item.Usage.InputTokens(), item.Usage.OutputTokens()
		costKnown := item.InputTokensKnown && item.OutputTokensKnown
		if !item.InputTokensKnown {
			input = reservation.InputTokenUpperBound
		}
		if !item.OutputTokensKnown {
			output = reservation.MaxOutputTokens
		}
		duration := item.Usage.DurationMilliseconds()
		if duration < 1 {
			duration = now.Sub(reservation.StartedAt).Milliseconds()
			if duration < 1 {
				duration = 1
			}
			costKnown = false
		}
		if err = addConversationWorkUsage(&ledger.Usage, input, output, duration, int64(len(item.ToolCalls))); err != nil {
			return err
		}
		if err = addConversationWorkUsage(&allocation.Usage, input, output, duration, int64(len(item.ToolCalls))); err != nil {
			return err
		}
		for _, call := range item.ToolCalls {
			fingerprint, fingerprintErr := conversationWorkCallFingerprint(call)
			if fingerprintErr != nil {
				return fingerprintErr
			}
			if allocation.ToolFingerprints[fingerprint] > 0 {
				allocation.RepeatedToolCalls++
			}
			allocation.ToolFingerprints[fingerprint]++
		}
		if reservation.Price == nil || !costKnown {
			ledger.Usage.CostKnown = false
			allocation.Usage.CostKnown = false
		} else {
			cost := workReservationCost(reservation.ConversationWorkStepReservation, input, output)
			addConversationWorkCost(&ledger.Usage, reservation.Price.Currency, cost)
			addConversationWorkCost(&allocation.Usage, reservation.Price.Currency, cost)
		}
		delete(ledger.Reservations, key)
	}
	allocation.UpdatedAt = now
	ledger.Allocations[delegationID] = allocation
	return s.saveConversationWorkLedger(ctx, tx, rootConversationID, claim.Authority, ledger, false)
}

func conversationWorkReservedTotals(ledger conversationWorkLedger) (input, output, duration int64, cost float64, err error) {
	for _, reservation := range ledger.Reservations {
		if input, err = checkedConversationWorkAdd(input, reservation.InputTokenUpperBound); err != nil {
			return
		}
		if output, err = checkedConversationWorkAdd(output, reservation.MaxOutputTokens); err != nil {
			return
		}
		if duration, err = checkedConversationWorkAdd(duration, reservation.MaxDurationMilliseconds); err != nil {
			return
		}
		cost += workReservationCost(reservation.ConversationWorkStepReservation, reservation.InputTokenUpperBound, reservation.MaxOutputTokens)
	}
	return
}

func checkedConversationWorkAdd(left, right int64) (int64, error) {
	if left < 0 || right < 0 || left > math.MaxInt64-right {
		return 0, fmt.Errorf("Conversation work-budget counter overflow")
	}
	return left + right, nil
}

func exceedsConversationWorkLimit(used, reserved, limit int64) bool {
	value, err := checkedConversationWorkAdd(used, reserved)
	return err != nil || value > limit
}

func addConversationWorkUsage(usage *agentsdk.ConversationWorkUsage, input, output, duration, tools int64) error {
	if usage == nil {
		return fmt.Errorf("Conversation work-budget usage is nil")
	}
	nextInput, err := checkedConversationWorkAdd(usage.InputTokens, input)
	if err != nil {
		return err
	}
	nextOutput, err := checkedConversationWorkAdd(usage.OutputTokens, output)
	if err != nil {
		return err
	}
	nextDuration, err := checkedConversationWorkAdd(usage.DurationMilliseconds, duration)
	if err != nil {
		return err
	}
	nextTools, err := checkedConversationWorkAdd(usage.ToolCalls, tools)
	if err != nil {
		return err
	}
	usage.InputTokens, usage.OutputTokens = nextInput, nextOutput
	usage.DurationMilliseconds, usage.ToolCalls = nextDuration, nextTools
	return nil
}

func addConversationWorkCost(usage *agentsdk.ConversationWorkUsage, currency string, cost float64) {
	if usage.Currency == "" {
		usage.Currency = currency
	}
	if usage.Currency != currency {
		usage.CostKnown = false
		return
	}
	usage.ModelCost += cost
}
