package conversation

import (
	"errors"
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/enterprise/effectusage"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

const (
	WorkBudgetProjectionHandlerKey     = "enterprise.conversation.work-budget"
	WorkBudgetStartProjectionContract  = "enterprise.conversation.work-budget-start"
	WorkBudgetSettleProjectionContract = "enterprise.conversation.work-budget-settle"
)

type WorkBudgetProjectionScope struct {
	Authority      agentsdk.ConversationAuthority `json:"authority"`
	ConversationID string                         `json:"conversation_id"`
	RunID          string                         `json:"run_id"`
	LeaseOwner     string                         `json:"lease_owner"`
	Fence          int64                          `json:"fence"`
}

func (scope WorkBudgetProjectionScope) Valid() bool {
	return scope.Authority.Known && stableEnterpriseText(scope.Authority.RuntimeID, 255) &&
		stableEnterpriseText(scope.Authority.TenantID, 255) && stableEnterpriseText(scope.Authority.UserID, 255) &&
		stableEnterpriseText(scope.ConversationID, 96) && stableEnterpriseText(scope.RunID, 255) &&
		stableEnterpriseText(scope.LeaseOwner, 255) && scope.Fence > 0
}

type WorkBudgetStartItem struct {
	EffectID     harness.EffectID           `json:"effect_id"`
	Step         int                        `json:"step"`
	ModelAttempt int                        `json:"model_attempt"`
	Reservation  ModelWorkBudgetReservation `json:"reservation"`
}

func (item WorkBudgetStartItem) Valid() bool {
	return stableEnterpriseText(string(item.EffectID), 255) && item.Step >= 0 && item.Step <= 4096 &&
		item.ModelAttempt > 0 && item.ModelAttempt <= 1024 && item.Reservation.Valid()
}

type WorkBudgetStartProjection struct {
	Scope WorkBudgetProjectionScope `json:"scope"`
	Items []WorkBudgetStartItem     `json:"items"`
}

func (projection WorkBudgetStartProjection) Valid() bool {
	if !projection.Scope.Valid() || len(projection.Items) == 0 || len(projection.Items) > 500 {
		return false
	}
	seenEffects := make(map[harness.EffectID]bool, len(projection.Items))
	seenSteps := make(map[int]bool, len(projection.Items))
	for _, item := range projection.Items {
		if !item.Valid() || seenEffects[item.EffectID] || seenSteps[item.Step] {
			return false
		}
		seenEffects[item.EffectID], seenSteps[item.Step] = true, true
	}
	return true
}

type WorkBudgetSettleItem struct {
	EffectID          harness.EffectID                `json:"effect_id"`
	Step              int                             `json:"step"`
	ModelAttempt      int                             `json:"model_attempt"`
	Outcome           harness.EffectOutcome           `json:"outcome"`
	Usage             harness.EffectUsage             `json:"usage"`
	ReceiptPresent    bool                            `json:"receipt_present"`
	InputTokensKnown  bool                            `json:"input_tokens_known"`
	OutputTokensKnown bool                            `json:"output_tokens_known"`
	ToolCalls         []agentsdk.ConversationToolCall `json:"tool_calls,omitempty"`
	RetainReservation bool                            `json:"retain_reservation,omitempty"`
}

func (item WorkBudgetSettleItem) Valid() bool {
	if !stableEnterpriseText(string(item.EffectID), 255) || item.Step < 0 || item.Step > 4096 || item.ModelAttempt < 1 || item.ModelAttempt > 1024 || !item.Outcome.Valid() || !item.Usage.Valid() {
		return false
	}
	if item.RetainReservation != (item.Outcome == harness.EffectOutcomeUncertain && !item.ReceiptPresent) {
		return false
	}
	seen := make(map[string]bool, len(item.ToolCalls))
	for _, call := range item.ToolCalls {
		if !stableEnterpriseText(call.ID, 256) || !stableEnterpriseText(call.Name, 128) || seen[call.ID] || len(call.Arguments) == 0 {
			return false
		}
		seen[call.ID] = true
	}
	return true
}

type WorkBudgetSettleProjection struct {
	Scope WorkBudgetProjectionScope `json:"scope"`
	Items []WorkBudgetSettleItem    `json:"items"`
}

func (projection WorkBudgetSettleProjection) Valid() bool {
	if !projection.Scope.Valid() || len(projection.Items) == 0 || len(projection.Items) > 500 {
		return false
	}
	seenEffects := make(map[harness.EffectID]bool, len(projection.Items))
	seenSteps := make(map[int]bool, len(projection.Items))
	for _, item := range projection.Items {
		if !item.Valid() || seenEffects[item.EffectID] || seenSteps[item.Step] {
			return false
		}
		seenEffects[item.EffectID], seenSteps[item.Step] = true, true
	}
	return true
}

func CompileWorkBudgetStartProjection(scope WorkBudgetProjectionScope, prepared []harness.PreparedEffect) (WorkBudgetStartProjection, bool, error) {
	requests, enabled, err := delegatedModelRequests(prepared)
	if err != nil || !enabled {
		return WorkBudgetStartProjection{}, enabled, err
	}
	projection := WorkBudgetStartProjection{Scope: scope, Items: make([]WorkBudgetStartItem, len(requests))}
	for index, request := range requests {
		projection.Items[index] = WorkBudgetStartItem{
			EffectID: prepared[index].Request().ID, Step: request.Scope.Step, ModelAttempt: request.Scope.ModelAttempt,
			Reservation: *request.WorkBudget,
		}
	}
	if !projection.Valid() {
		return WorkBudgetStartProjection{}, false, ErrModelEffectInvalid
	}
	return projection, true, nil
}

func CompileWorkBudgetSettleProjection(scope WorkBudgetProjectionScope, prepared []harness.PreparedEffect, outcomes []harnessports.EffectExecutionOutcome, settlements []harness.EffectSettlement) (WorkBudgetSettleProjection, bool, error) {
	requests, enabled, err := delegatedModelRequests(prepared)
	if err != nil || !enabled {
		return WorkBudgetSettleProjection{}, enabled, err
	}
	if len(outcomes) != len(requests) || len(settlements) != len(requests) {
		return WorkBudgetSettleProjection{}, false, ErrModelEffectInvalid
	}
	projection := WorkBudgetSettleProjection{Scope: scope, Items: make([]WorkBudgetSettleItem, len(requests))}
	for index, request := range requests {
		effectID := prepared[index].Request().ID
		outcome, settlement := outcomes[index], settlements[index]
		if outcome.Index != index || outcome.EffectID != effectID || settlement.EffectID != effectID {
			return WorkBudgetSettleProjection{}, false, ErrModelEffectInvalid
		}
		usage, err := modelSettlementUsage(settlement)
		if err != nil {
			return WorkBudgetSettleProjection{}, false, fmt.Errorf("compile work-budget usage for Effect %q: %w", effectID, err)
		}
		item := WorkBudgetSettleItem{
			EffectID: effectID, Step: request.Scope.Step, ModelAttempt: request.Scope.ModelAttempt,
			Outcome: settlement.Outcome, Usage: usage, ReceiptPresent: settlement.Receipt != nil,
			RetainReservation: settlement.Outcome == harness.EffectOutcomeUncertain && settlement.Receipt == nil,
		}
		if evidence, evidenceErr := effectusage.DecodeMap(&usage, modelUsageContract); evidenceErr != nil {
			return WorkBudgetSettleProjection{}, false, fmt.Errorf("decode work-budget usage evidence for Effect %q: %w", effectID, evidenceErr)
		} else {
			item.InputTokensKnown = usageMapContains(evidence, "input_tokens", "prompt_tokens")
			item.OutputTokensKnown = usageMapContains(evidence, "output_tokens", "completion_tokens")
		}
		if settlement.Outcome == harness.EffectOutcomeSucceeded {
			decoded, decodeErr := DecodeModelEffectResult(outcome.Result)
			if decodeErr != nil || decoded.Mode != ModelEffectModeExecution || decoded.Step == nil {
				return WorkBudgetSettleProjection{}, false, errors.Join(ErrModelEffectInvalid, decodeErr)
			}
			item.ToolCalls = append([]agentsdk.ConversationToolCall(nil), decoded.Step.Message.ToolCalls...)
		}
		projection.Items[index] = item
	}
	if !projection.Valid() {
		return WorkBudgetSettleProjection{}, false, ErrModelEffectInvalid
	}
	return projection, true, nil
}

func delegatedModelRequests(prepared []harness.PreparedEffect) ([]ModelEffectRequest, bool, error) {
	if len(prepared) == 0 || len(prepared) > 500 {
		return nil, false, ErrModelEffectInvalid
	}
	requests := make([]ModelEffectRequest, len(prepared))
	var authority agentsdk.ConversationAuthority
	conversationID, runID := "", ""
	enabled := false
	for index, effect := range prepared {
		request, err := DecodeModelEffectRequest(effect.Request())
		if err != nil || request.Mode != ModelEffectModeExecution {
			return nil, false, errors.Join(ErrModelEffectInvalid, err)
		}
		if index == 0 {
			enabled = request.WorkBudget != nil
			authority, conversationID, runID = request.Scope.Authority, request.Scope.ConversationID, request.Scope.RunID
		}
		if (request.WorkBudget != nil) != enabled || request.Scope.Authority != authority || request.Scope.ConversationID != conversationID || request.Scope.RunID != runID {
			return nil, false, ErrModelEffectInvalid
		}
		requests[index] = request
	}
	return requests, enabled, nil
}

func modelSettlementUsage(settlement harness.EffectSettlement) (harness.EffectUsage, error) {
	if settlement.Receipt != nil {
		if usage := settlement.Receipt.Usage(); usage != nil {
			return *usage, nil
		}
	}
	return harness.NewEffectUsage(harness.EffectUsageSpec{Steps: 1, ModelAttempts: 1, DurationMilliseconds: 1})
}

func usageMapContains(usage map[string]any, keys ...string) bool {
	for _, key := range keys {
		if _, exists := usage[key]; exists {
			return true
		}
	}
	return false
}
