package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func sameEffectArguments(a, b string) (bool, error) {
	decode := func(raw string) (any, error) {
		d := json.NewDecoder(strings.NewReader(raw))
		d.UseNumber()
		var v any
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		var trailing any
		if err := d.Decode(&trailing); err != io.EOF {
			if err == nil {
				return nil, fmt.Errorf("multiple JSON values")
			}
			return nil, err
		}
		return v, nil
	}
	x, e := decode(a)
	if e != nil {
		return false, fmt.Errorf("decode original Effect arguments: %w", e)
	}
	y, e := decode(b)
	if e != nil {
		return false, fmt.Errorf("decode candidate Effect arguments: %w", e)
	}
	equal, err := conversationValuesEqual(x, y)
	if err != nil {
		return false, fmt.Errorf("compare Effect arguments: %w", err)
	}
	return equal, nil
}
func (s *ConversationStore) ReuseConversationDelegationEffect(ctx context.Context, claim persistence.ConversationClaim, number int, call sdk.ConversationToolCall, definition sdk.ConversationToolDefinition) (sdk.ConversationToolResult, bool, error) {
	var out sdk.ConversationToolResult
	found := false
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		task := row.Run.BackgroundTask
		if task == nil || task.Handoff == nil || definition.Effect != "write" {
			return nil
		}
		for _, effect := range task.Handoff.Effects {
			if effect.Status != "completed" || effect.Tool != call.Name {
				continue
			}
			argumentsEqual, compareErr := sameEffectArguments(effect.Arguments, call.Arguments)
			if compareErr != nil {
				return compareErr
			}
			if !argumentsEqual {
				continue
			}
			ref := effect.Reference
			d, err := s.conversationDelegation(ctx, tx, task.DelegationID, claim.Authority)
			if err != nil {
				return err
			}
			originalAuthority, err := s.assignmentRunAuthority(ctx, tx, d, ref.ConversationID, claim.Authority)
			if err != nil {
				return err
			}
			oldRun, err := s.runRow(ctx, tx, ref.ConversationID, ref.RunID, originalAuthority)
			if err != nil {
				return err
			}
			if !oldRun.Run.Terminal() || oldRun.Run.BackgroundTask == nil || oldRun.Run.BackgroundTask.DelegationID != task.DelegationID {
				return conversationError("conflict", "delegation_handoff_changed")
			}
			var original persistence.ConversationToolExecution
			exists, err := s.readExecutionTool(ctx, tx, persistence.ConversationClaim{Authority: originalAuthority, Run: oldRun.Run}, ref.Step, ref.CallID, &original)
			if err != nil {
				return err
			}
			if !exists || original.State != "completed" || original.Result == nil {
				return conversationError("conflict", "delegation_handoff_changed")
			}
			originalResultHash, hashErr := conversationValueHash(original.Result)
			if hashErr != nil {
				return fmt.Errorf("hash reusable Conversation Tool result: %w", hashErr)
			}
			if originalResultHash != ref.SHA256 {
				return conversationError("conflict", "delegation_handoff_changed")
			}
			definitionEqual, compareErr := conversationValuesEqual(original.Definition, definition)
			if compareErr != nil {
				return fmt.Errorf("compare reusable Conversation Tool definition: %w", compareErr)
			}
			if !definitionEqual {
				return conversationError("conflict", "delegation_effect_changed")
			}
			argumentsEqual, compareErr = sameEffectArguments(original.Call.Arguments, call.Arguments)
			if compareErr != nil {
				return compareErr
			}
			if !argumentsEqual {
				return conversationError("conflict", "delegation_handoff_changed")
			}
			var step persistence.ConversationExecutionStep
			exists, err = s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, number), &step)
			if err != nil {
				return err
			}
			if !exists || step.Result == nil || step.Result.FinishReason != "tool_calls" {
				return conversationError("conflict", "step_not_ready")
			}
			selected := false
			frozen := false
			for _, d := range step.Input.Tools {
				equal, compareErr := conversationValuesEqual(d, definition)
				if compareErr != nil {
					return fmt.Errorf("compare frozen reusable Conversation Tool definition: %w", compareErr)
				}
				frozen = frozen || equal
			}
			for _, c := range step.Result.Message.ToolCalls {
				if c.ID == call.ID {
					selected, compareErr = conversationValuesEqual(c, call)
					if compareErr != nil {
						return fmt.Errorf("compare selected reusable Conversation Tool call: %w", compareErr)
					}
					break
				}
				var previous persistence.ConversationToolExecution
				present, e := s.readExecutionTool(ctx, tx, claim, number, c.ID, &previous)
				if e != nil {
					return e
				}
				if !present || previous.State != "completed" {
					return conversationError("conflict", "previous_tool_incomplete")
				}
			}
			if !selected || !frozen {
				return conversationError("conflict", "tool_input_conflict")
			}
			var existing persistence.ConversationToolExecution
			exists, err = s.readExecutionTool(ctx, tx, claim, number, call.ID, &existing)
			if err != nil {
				return err
			}
			if exists {
				if existing.State != "completed" || existing.Result == nil {
					return conversationError("conflict", "delegation_reconciliation_required")
				}
				resultsEqual, compareErr := conversationValuesEqual(existing.Result, original.Result)
				if compareErr != nil {
					return fmt.Errorf("compare replayed reusable Conversation Tool result: %w", compareErr)
				}
				if !resultsEqual {
					return conversationToolResultConflict("reuse Conversation Tool Effect", number, call.ID, existing.State, existing.Result, *original.Result)
				}
				out = *existing.Result
				found = true
				return nil
			}
			now := time.Now().UTC()
			record := persistence.ConversationToolExecution{Step: number, Call: call, Definition: definition, IdempotencyKey: original.IdempotencyKey, State: "started", LeaseOwner: claim.Owner, Fence: claim.Fence, ReusedFrom: &ref, CreatedAt: now, UpdatedAt: now}
			if err = s.executionWrite(ctx, tx, conversationRunStepKindTool, claim, number, call.ID, record, true); err != nil {
				return err
			}
			if err = s.finishExecutionToolReceipt(ctx, tx, claim, number, call.ID, *original.Result, row); err != nil {
				return err
			}
			row, err = s.runRow(ctx, tx, claim.Run.ConversationID, claim.Run.ID, claim.Authority)
			if err != nil {
				return err
			}
			if err = s.executionEvent(ctx, tx, row, "tool.receipt.reused", map[string]any{"step": number, "call_id": call.ID, "tool": call.Name, "status": "reused", "reference": ref}); err != nil {
				return err
			}
			out = *original.Result
			found = true
			return nil
		}
		return nil
	})
	return out, found, err
}
