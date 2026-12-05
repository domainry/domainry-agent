package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	persistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
	"github.com/domainry/domainry-orm/query"
	toolsdk "github.com/domainry/domainry-tools-sdk"
)

const (
	conversationRunStepTable     = "_agent_run_steps"
	conversationStepInputTable   = "_agent_step_inputs"
	conversationToolCatalogTable = "_agent_tool_catalogs"
	conversationToolCallTable    = "_agent_tool_calls"
	conversationStepSourceTable  = "_agent_step_sources"
	conversationRunStepKindStep  = "step"
	conversationRunStepKindTool  = "tool_call"
)

func conversationExecutionToolIdempotencyKey(owner, runID string, step int, callID string) string {
	return "conversation-tool:" + conversationStringsHash(owner, runID, strconv.Itoa(step), callID)
}

func storedInteractiveTerminalDefinition(definition agentsdk.ConversationToolDefinition) bool {
	return (definition.Key == "domainry_interactive_answer" || strings.HasPrefix(definition.Key, "domainry_interactive_route_")) &&
		definition.ActionKey == "agent.interactive.terminal" && definition.Version == "1" &&
		definition.Effect == "read" && definition.Idempotency == "natural"
}

func storedInteractiveTerminalCatalog(definitions []agentsdk.ConversationToolDefinition) bool {
	if len(definitions) == 0 {
		return false
	}
	for _, definition := range definitions {
		if !storedInteractiveTerminalDefinition(definition) {
			return false
		}
	}
	return true
}

func storedStepHasInteractiveTerminal(step persistence.ConversationExecutionStep) bool {
	if step.Result == nil || step.Result.FinishReason != "tool_calls" {
		return false
	}
	terminal := map[string]bool{}
	for _, definition := range step.Input.Tools {
		if storedInteractiveTerminalDefinition(definition) {
			terminal[definition.Key] = true
		}
	}
	for _, call := range step.Result.Message.ToolCalls {
		if terminal[call.Name] {
			return true
		}
	}
	return false
}

func storedRunPlanRequiresModelContinuation(plan *agentsdk.ConversationRunPlan) bool {
	if plan == nil {
		return false
	}
	for _, step := range plan.Steps {
		terminal := step.Status == agentsdk.ConversationRunProgressCompleted || step.Status == agentsdk.ConversationRunProgressSkipped || step.Status == agentsdk.ConversationRunProgressFailed
		if step.Optional || terminal || step.Binding.Kind == agentsdk.ConversationRunPlanBindingModel {
			continue
		}
		return true
	}
	return false
}

func conversationStepContextValidationIssue(input *agentsdk.ConversationStepRequest) string {
	if input.ContextWindow != nil {
		window := input.ContextWindow
		if window.LimitBytes < 4096 || window.InputBytes < 1 || window.InputBytes > window.LimitBytes || window.PressurePermille < 0 || window.PressurePermille > 1000 || window.PressurePermille != min(1000, window.InputBytes*1000/window.LimitBytes) {
			return "context_window"
		}
	}
	if input.Compaction != nil {
		value := input.Compaction
		if value.Version != 1 || value.Results < 0 || value.Intervals < 0 || value.Results+value.Intervals < 1 || value.BeforeBytes < 1 || value.AfterBytes < 1 || value.AfterBytes >= value.BeforeBytes {
			return "compaction"
		}
	}
	if input.Context == nil {
		for _, message := range input.Messages {
			if message.ContextSourceKey != "" {
				return "context_source_without_manifest"
			}
		}
		return ""
	}
	manifest := input.Context
	if manifest.Version != 1 || len(manifest.Sources) < 1 || len(manifest.Sources) > 32 || len(manifest.Changes) > 64 || manifest.RefreshedAt.IsZero() || len(manifest.StablePrefixHash) != 64 || len(manifest.DynamicHash) != 64 || input.ContextWindow == nil {
		return "context_manifest"
	}
	seen := map[string]bool{}
	for _, reference := range manifest.Sources {
		switch {
		case !personalMemoryKey(reference.Key):
			return "context_source_key"
		case seen[reference.Key]:
			return "context_source_duplicate"
		case reference.MessageIndex < 0 || reference.MessageIndex >= len(input.Messages):
			return "context_source_message_index"
		case input.Messages[reference.MessageIndex].ContextSourceKey != reference.Key:
			return "context_source_message_key"
		case conversationStringHash(input.Messages[reference.MessageIndex].Content) != reference.MessageHash:
			return "context_source_message_hash"
		case len(reference.DefinitionHash) != 64:
			return "context_source_definition_hash"
		case len(reference.ContentHash) != 64:
			return "context_source_content_hash"
		case len(reference.MessageHash) != 64:
			return "context_source_reference_message_hash"
		case strings.TrimSpace(reference.Version) == "" || len(reference.Version) > 256:
			return "context_source_version"
		case reference.UpdatedAt.IsZero() || reference.UpdatedAt.UnixMilli() == 0:
			return "context_source_updated_at"
		case len(reference.Sources) > 64:
			return "context_source_dependencies"
		}
		seen[reference.Key] = true
	}
	for _, change := range manifest.Changes {
		if !seen[change.Key] || strings.TrimSpace(change.PreviousVersion) == "" || strings.TrimSpace(change.CurrentVersion) == "" || change.PreviousVersion == change.CurrentVersion || change.ChangedAt.IsZero() {
			return "context_change"
		}
	}
	return ""
}

func validConversationStepContext(input *agentsdk.ConversationStepRequest) bool {
	return conversationStepContextValidationIssue(input) == ""
}

func conversationContextView(window *agentsdk.ConversationContextWindow, manifest *agentsdk.ConversationContextManifest, compaction *agentsdk.ConversationContextCompaction) *agentsdk.ConversationContextView {
	view := &agentsdk.ConversationContextView{Window: window, Compaction: compaction}
	if manifest != nil {
		for _, source := range manifest.Sources {
			view.Sources = append(view.Sources, agentsdk.ConversationContextSourceView{Key: source.Key, Kind: source.Kind, Scope: source.Scope, Refresh: source.Refresh, Version: source.Version, Order: source.Order, StablePrefix: source.StablePrefix, UpdatedAt: source.UpdatedAt})
		}
		view.Changes = append([]agentsdk.ConversationContextSourceChange(nil), manifest.Changes...)
	}
	if view.Window == nil && view.Compaction == nil && len(view.Sources) == 0 {
		return nil
	}
	return view
}

func executionScope(claim persistence.ConversationClaim, number int) query.Predicate {
	return query.And(conversationScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID), query.Equal("step_no", number))
}

func (s *ConversationStore) payloadRead(ctx context.Context, db conversationDB, table string, predicate query.Predicate, out any) (bool, error) {
	q, args, err := query.NewSelectBuilder(s.store.Renderer(), table).Columns("payload_json").Where(predicate).Build()
	if err != nil {
		return false, err
	}
	var raw []byte
	err = db.QueryRowContext(ctx, q, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, unmarshalDurableJSON(raw, out)
}

func (s *ConversationStore) executionRead(ctx context.Context, db conversationDB, kind string, predicate query.Predicate, out any) (bool, error) {
	switch kind {
	case conversationRunStepKindStep:
		step, ok := out.(*persistence.ConversationExecutionStep)
		if !ok {
			return false, conversationError("bad_request", "step_target_invalid")
		}
		return s.readExecutionStepPolicy(ctx, db, predicate, step)
	case conversationRunStepKindTool:
		tool, ok := out.(*persistence.ConversationToolExecution)
		if !ok {
			return false, conversationError("bad_request", "tool_target_invalid")
		}
		q, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).Columns(conversationToolRecordColumns...).Where(predicate).Build()
		if err != nil {
			return false, err
		}
		record, err := scanConversationToolRecord(db.QueryRowContext(ctx, q, args...))
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		*tool = record
		return true, nil
	default:
		return false, conversationError("bad_request", "execution_kind_invalid")
	}
}

func (s *ConversationStore) executionWrite(ctx context.Context, tx *sql.Tx, kind string, claim persistence.ConversationClaim, number int, callID string, payload any, insert bool) error {
	if kind == conversationRunStepKindStep {
		step, ok := payload.(persistence.ConversationExecutionStep)
		if !ok {
			return conversationError("bad_request", "step_target_invalid")
		}
		return s.writeSplitExecutionStep(ctx, tx, claim, number, step, insert)
	}
	if kind != conversationRunStepKindTool {
		return conversationError("bad_request", "execution_kind_invalid")
	}
	record, ok := payload.(persistence.ConversationToolExecution)
	if !ok || callID == "" || record.Call.ID != callID || record.Step != number {
		return conversationError("bad_request", "tool_target_invalid")
	}
	if insert {
		return s.insertConversationToolBatch(ctx, tx, claim, number, []persistence.ConversationToolExecution{record})
	}
	return s.updateConversationToolBatch(ctx, tx, claim, number, []persistence.ConversationToolExecution{record})
}

func (s *ConversationStore) executionEvent(ctx context.Context, tx *sql.Tx, row conversationRunRow, kind string, data map[string]any) error {
	old := row
	data["attempt"] = row.Run.Attempt
	if err := s.event(ctx, tx, &row, kind, data); err != nil {
		return err
	}
	return s.saveRun(ctx, tx, row, old)
}

func (s *ConversationStore) ExecutionStep(ctx context.Context, claim persistence.ConversationClaim, number int, input *agentsdk.ConversationStepRequest) (persistence.ConversationExecutionStep, bool, error) {
	var out persistence.ConversationExecutionStep
	found := false
	if number < 0 || number >= 256 {
		return out, false, conversationError("bad_request", "step_invalid")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		found, err = s.readFrozenExecutionStep(ctx, tx, claim, executionScope(claim, number), &out)
		if err != nil {
			return err
		}
		if found {
			if input != nil {
				requested, err := frozenExecutionInputHash(*input)
				if err != nil {
					return err
				}
				saved, err := frozenExecutionInputHash(out.Input)
				if err != nil {
					return err
				}
				if requested != saved {
					return conversationError("conflict", "step_input_conflict")
				}
			}
			return nil
		}
		if input == nil {
			return nil
		}
		messagesValid := validStoredConversationStepMessages(input.Messages, claim.Run.ConversationID)
		imagesSupported := !storedConversationStepMessagesHaveImages(input.Messages) || input.ModelCapabilities.ImageInput
		contextIssue := conversationStepContextValidationIssue(input)
		if len(input.Messages) == 0 || !messagesValid || !imagesSupported || input.ModelIdentity.Fingerprint == "" || input.IdempotencyKey == "" || input.MaxToolCalls < 1 || input.MaxToolCalls > 64 || input.MaxOutputBytes < 1 || input.MaxArgumentBytes < 1 || input.MaxParallelTools < 0 || input.MaxParallelTools > 16 || contextIssue != "" {
			return conversationError("bad_request", "step_input_invalid")
		}
		if number > 0 {
			var previous persistence.ConversationExecutionStep
			exists, err := s.readFrozenExecutionStep(ctx, tx, claim, executionScope(claim, number-1), &previous)
			if err != nil {
				return err
			}
			if !exists || previous.Result == nil {
				return conversationError("conflict", "previous_step_incomplete")
			}
			correction := input.OutputCorrection
			if correction != nil {
				previousCorrectable := previous.Result.FinishReason == "stop" || storedStepHasInteractiveTerminal(previous)
				if !previousCorrectable || previous.Input.OutputCorrection != nil || correction.Kind != agentsdk.ConversationOutputCorrectionInteractiveContract || correction.Attempt != 1 || correction.PreviousStep != number-1 || !storedInteractiveTerminalCatalog(input.Tools) {
					return conversationError("conflict", "output_correction_invalid")
				}
			} else {
				// A provider may stop before the next required Tool step. The
				// application preserves that response as an immutable model step and
				// adds a server-authored continuation instruction in the next one.
				// Accept that boundary only while the authoritative persisted plan
				// still has required non-model work; ordinary terminal stops remain
				// terminal and cannot silently open another model generation.
				planContinuation := previous.Result.FinishReason == "stop" && storedRunPlanRequiresModelContinuation(row.Run.Plan)
				if previous.Result.FinishReason != "tool_calls" && !planContinuation {
					return conversationError("conflict", "previous_step_incomplete")
				}
				for _, call := range previous.Result.Message.ToolCalls {
					var execution persistence.ConversationToolExecution
					exists, err = s.readExecutionTool(ctx, tx, claim, number-1, call.ID, &execution)
					if err != nil {
						return err
					}
					if !exists || execution.State != "completed" {
						return conversationError("conflict", "previous_tools_incomplete")
					}
				}
			}
		} else if input.OutputCorrection != nil {
			return conversationError("conflict", "output_correction_invalid")
		}
		now := time.Now().UTC()
		if err = s.consumeConversationPeerInbox(ctx, tx, claim, input.InboxMessageIDs, number); err != nil {
			return err
		}
		if err = s.recordAgreementAdoption(ctx, tx, row.Run, claim.Authority); err != nil {
			return err
		}
		out = persistence.ConversationExecutionStep{Number: number, Input: *input, CreatedAt: now, UpdatedAt: now}
		if err = s.executionWrite(ctx, tx, conversationRunStepKindStep, claim, number, "", out, true); err != nil {
			return err
		}
		if len(input.ContextSources) > 64 {
			return conversationError("bad_request", "source_limit_exceeded")
		}
		for _, ref := range input.ContextSources {
			if !personalMemoryKey(ref.ConversationID) || !personalMemoryKey(ref.RunID) || ref.BeforeStep < 0 || ref.BeforeStep > 257 || ref.ConversationID == claim.Run.ConversationID && ref.RunID == claim.Run.ID && (ref.BeforeStep == 0 || ref.BeforeStep > number+1) {
				return conversationError("bad_request", "source_reference_invalid")
			}
		}
		if err = s.writeStepSourceEdges(ctx, tx, claim, number, input.ContextSources); err != nil {
			return err
		}
		found = true
		old := row
		if info := input.Compaction; info != nil {
			if err = s.event(ctx, tx, &row, "context.tools_compacted", map[string]any{"attempt": claim.Run.Attempt, "kind": agentsdk.ConversationCompactionKindExecutionContext, "step": number, "version": info.Version, "results": info.Results, "intervals": info.Intervals, "before_bytes": info.BeforeBytes, "after_bytes": info.AfterBytes}); err != nil {
				return err
			}
		}
		contextView := conversationContextView(input.ContextWindow, input.Context, input.Compaction)
		if err = s.event(ctx, tx, &row, "step.started", map[string]any{"step": number, "model": input.ModelIdentity.Model, "attempt": row.Run.Attempt, "context": contextView}); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, row, old)
	})
	return out, found, err
}

func validateExecutionResult(step persistence.ConversationExecutionStep, result agentsdk.ConversationStepResult) error {
	message := result.Message
	if message.Role != "assistant" || message.ToolCallID != "" || message.IsError || message.ResultReference != nil || !executionText(message.Content, step.Input.MaxOutputBytes, false) || len(message.ProviderState) > 0 && !json.Valid(message.ProviderState) {
		return conversationError("bad_request", "step_result_invalid")
	}
	if result.FinishReason != "stop" && result.FinishReason != "tool_calls" || (result.FinishReason == "tool_calls") != (len(message.ToolCalls) > 0) || len(message.ToolCalls) == 0 && strings.TrimSpace(message.Content) == "" || len(message.ToolCalls) > step.Input.MaxToolCalls {
		return conversationError("bad_request", "step_result_invalid")
	}
	allowed := map[string]bool{}
	for _, def := range step.Input.Tools {
		allowed[def.Key] = true
	}
	seen := map[string]bool{}
	size := 0
	for _, call := range message.ToolCalls {
		var args map[string]json.RawMessage
		size += len(call.Arguments)
		if !executionText(call.ID, 256, true) || !allowed[call.Name] || seen[call.ID] || size > step.Input.MaxArgumentBytes {
			return conversationError("bad_request", "step_result_invalid")
		}
		if err := unmarshalDurableJSON([]byte(call.Arguments), &args); err != nil {
			return errors.Join(conversationError("bad_request", "step_result_invalid"), fmt.Errorf("decode Conversation Tool call %q arguments: %w", call.ID, err))
		}
		if args == nil {
			return conversationError("bad_request", "step_result_invalid")
		}
		seen[call.ID] = true
	}
	return nil
}

func (s *ConversationStore) CompleteExecutionStep(ctx context.Context, claim persistence.ConversationClaim, number int, result agentsdk.ConversationStepResult) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		var step persistence.ConversationExecutionStep
		found, err := s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, number), &step)
		if err != nil {
			return err
		}
		if !found {
			return conversationError("not_found", "step_not_found")
		}
		if step.Result != nil {
			equal, compareErr := conversationValuesEqual(step.Result, result)
			if compareErr != nil {
				return fmt.Errorf("compare Conversation execution Step result: %w", compareErr)
			}
			if !equal {
				return conversationError("conflict", "step_result_conflict")
			}
			return nil
		}
		if err = validateExecutionResult(step, result); err != nil {
			return err
		}
		step.Result = &result
		step.UpdatedAt = time.Now().UTC()
		if err = s.executionWrite(ctx, tx, conversationRunStepKindStep, claim, number, "", step, false); err != nil {
			return err
		}
		parallelWidth, parallelCalls := 1, 0
		if width := agentsdk.ConversationParallelReadWidth(step.Input.Tools, result.Message.ToolCalls, step.Input.MaxParallelTools); width > 1 {
			parallelWidth, parallelCalls = width, len(result.Message.ToolCalls)
		}
		return s.executionEvent(ctx, tx, row, "step.completed", map[string]any{"step": number, "finish_reason": result.FinishReason, "tool_calls": len(result.Message.ToolCalls), "calls": result.Message.ToolCalls, "text": result.Message.Content, "model": result.Model, "usage": result.Usage, "parallel_width": parallelWidth, "parallel_calls": parallelCalls})
	})
}

func (s *ConversationStore) readExecutionTool(ctx context.Context, db conversationDB, claim persistence.ConversationClaim, number int, callID string, out *persistence.ConversationToolExecution) (bool, error) {
	// A persisted receipt is a full snapshot. Decoding into a prior receipt
	// merges omitted fields (including a cleared error or completion marker).
	var saved persistence.ConversationToolExecution
	found, err := s.executionRead(ctx, db, conversationRunStepKindTool, query.And(executionScope(claim, number), query.Equal("call_key", conversationStringHash(callID))), &saved)
	if err == nil {
		*out = saved
	}
	return found, err
}

func (s *ConversationStore) executionToolsBatch(ctx context.Context, db conversationDB, claim persistence.ConversationClaim, number int) (out []persistence.ConversationToolExecution, returnErr error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).
		Columns(conversationToolRecordColumns...).Where(executionScope(claim, number)).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, closeErr)
		}
	}()
	out = make([]persistence.ConversationToolExecution, 0)
	for rows.Next() {
		record, scanErr := scanConversationToolRecord(rows)
		if scanErr != nil {
			err = scanErr
			return nil, err
		}
		out = append(out, record)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *ConversationStore) ExecutionTools(ctx context.Context, claim persistence.ConversationClaim, number int) ([]persistence.ConversationToolExecution, error) {
	out := []persistence.ConversationToolExecution{}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.claimed(ctx, tx, claim); err != nil {
			return err
		}
		var step persistence.ConversationExecutionStep
		found, err := s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, number), &step)
		if err != nil {
			return err
		}
		if !found {
			return conversationError("not_found", "step_not_found")
		}
		if step.Result == nil {
			return nil
		}
		records, err := s.executionToolsBatch(ctx, tx, claim, number)
		if err != nil {
			return err
		}
		byCallID := make(map[string]persistence.ConversationToolExecution, len(records))
		for _, record := range records {
			if record.ParentCallID == "" {
				byCallID[record.Call.ID] = record
			}
		}
		for _, call := range step.Result.Message.ToolCalls {
			if execution, exists := byCallID[call.ID]; exists {
				out = append(out, execution)
			}
		}
		return nil
	})
	return out, err
}

func (s *ConversationStore) executionSubtools(ctx context.Context, db conversationDB, claim persistence.ConversationClaim, number int, parentCallID string) ([]persistence.ConversationToolExecution, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).Columns(conversationToolRecordColumns...).
		Where(query.And(executionScope(claim, number), query.Equal("parent_call_id", parentCallID))).
		OrderBy(query.Ascending("dispatch_index")).Build()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return nil, err
	}
	out := []persistence.ConversationToolExecution{}
	for rows.Next() {
		record, scanErr := scanConversationToolRecord(rows)
		if scanErr != nil {
			return nil, errorsJoinClose(scanErr, rows)
		}
		out = append(out, record)
	}
	if err = rows.Err(); err != nil {
		return nil, errorsJoinClose(err, rows)
	}
	return out, rows.Close()
}

func (s *ConversationStore) ExecutionSubtools(ctx context.Context, claim persistence.ConversationClaim, number int, parentCallID string) ([]persistence.ConversationToolExecution, error) {
	if parentCallID == "" {
		return nil, conversationError("bad_request", "parent_call_invalid")
	}
	var out []persistence.ConversationToolExecution
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.claimed(ctx, tx, claim); err != nil {
			return err
		}
		var err error
		out, err = s.executionSubtools(ctx, tx, claim, number, parentCallID)
		return err
	})
	return out, err
}

func (s *ConversationStore) executionSubtoolCount(ctx context.Context, db conversationDB, claim persistence.ConversationClaim) (int, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationToolCallTable).
		Projections(query.Project(query.CountAll())).
		Where(query.And(conversationScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID), query.NotEqual("parent_call_id", ""))).Build()
	if err != nil {
		return 0, err
	}
	count := 0
	if err = db.QueryRowContext(ctx, statement, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

func (s *ConversationStore) ExecutionSubtoolCount(ctx context.Context, claim persistence.ConversationClaim) (int, error) {
	count := 0
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.claimed(ctx, tx, claim); err != nil {
			return err
		}
		var err error
		count, err = s.executionSubtoolCount(ctx, tx, claim)
		return err
	})
	return count, err
}

func (s *ConversationStore) executionTopLevelCallCount(ctx context.Context, db conversationDB, claim persistence.ConversationClaim) (int, error) {
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), conversationRunStepTable).
		Projections(query.Project(query.Coalesce(query.Sum(query.Column("tool_call_count")), query.Value(0)))).
		Where(query.And(conversationScope(claim.Authority, claim.Run.ConversationID), query.Equal("run_id", claim.Run.ID))).Build()
	if err != nil {
		return 0, err
	}
	count := 0
	if err = db.QueryRowContext(ctx, statement, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// PrepareExecutionSubtool durably reserves one deterministic run_code dispatch
// before authorization. It never starts the tool and cannot grant execution.
func (s *ConversationStore) PrepareExecutionSubtool(ctx context.Context, claim persistence.ConversationClaim, number int, parentCallID string, dispatchIndex int, call agentsdk.ConversationToolCall, definition agentsdk.ConversationToolDefinition, maxCalls int) (persistence.ConversationToolExecution, bool, error) {
	var out persistence.ConversationToolExecution
	replayed := false
	if parentCallID == "" || dispatchIndex < 0 || dispatchIndex >= 64 || maxCalls < 1 || maxCalls > 64 || !executionText(call.ID, 256, true) || !executionText(call.Name, 64, true) || call.Name != definition.Key || call.Name == agentsdk.ConversationCodeToolKey || len(call.Arguments) > 1024*1024 || !json.Valid([]byte(call.Arguments)) {
		return out, false, conversationError("bad_request", "code_dispatch_invalid")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		var step persistence.ConversationExecutionStep
		found, err := s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, number), &step)
		if err != nil {
			return err
		}
		if !found || step.Result == nil || step.Result.FinishReason != "tool_calls" {
			return conversationError("conflict", "step_not_ready")
		}
		var parent persistence.ConversationToolExecution
		found, err = s.readExecutionTool(ctx, tx, claim, number, parentCallID, &parent)
		if err != nil {
			return err
		}
		if !found || parent.ParentCallID != "" || parent.Call.Name != agentsdk.ConversationCodeToolKey || parent.State != "started" && parent.State != "uncertain" {
			return conversationError("conflict", "code_parent_not_running")
		}
		frozen := false
		for _, candidate := range step.Input.Tools {
			if candidate.Key == definition.Key {
				equal, compareErr := conversationValuesEqual(candidate, definition)
				if compareErr != nil {
					return fmt.Errorf("compare frozen Conversation Tool definition %q: %w", definition.Key, compareErr)
				}
				if equal {
					frozen = true
					break
				}
			}
		}
		if !frozen {
			return conversationError("conflict", "tool_definition_missing")
		}
		found, err = s.readExecutionTool(ctx, tx, claim, number, call.ID, &out)
		if err != nil {
			return err
		}
		if found {
			replayed = true
			callEqual, compareErr := conversationValuesEqual(out.Call, call)
			if compareErr != nil {
				return fmt.Errorf("compare replayed Conversation subtool call: %w", compareErr)
			}
			definitionEqual, compareErr := conversationValuesEqual(out.Definition, definition)
			if compareErr != nil {
				return fmt.Errorf("compare replayed Conversation subtool definition: %w", compareErr)
			}
			if out.ParentCallID != parentCallID || out.DispatchIndex != dispatchIndex || !callEqual || !definitionEqual ||
				parent.State == "uncertain" && out.State != "uncertain" && out.State != "completed" {
				return conversationError("conflict", "code_dispatch_changed")
			}
			return nil
		}
		if parent.State != "started" {
			return conversationError("conflict", "code_parent_not_running")
		}
		children, err := s.executionSubtools(ctx, tx, claim, number, parentCallID)
		if err != nil {
			return err
		}
		if dispatchIndex != len(children) {
			return conversationError("conflict", "code_dispatch_order")
		}
		topLevel, err := s.executionTopLevelCallCount(ctx, tx, claim)
		if err != nil {
			return err
		}
		nested, err := s.executionSubtoolCount(ctx, tx, claim)
		if err != nil {
			return err
		}
		if topLevel+nested >= maxCalls {
			return conversationError("rate_limited", "execution_limit")
		}
		now := time.Now().UTC()
		out = persistence.ConversationToolExecution{ParentCallID: parentCallID, DispatchIndex: dispatchIndex, Step: number, Call: call, Definition: definition, IdempotencyKey: conversationExecutionToolIdempotencyKey(conversationOwner(claim.Authority), claim.Run.ID, number, call.ID), State: "queued", CreatedAt: now, UpdatedAt: now, LeaseOwner: claim.Owner, Fence: claim.Fence}
		if err = s.executionWrite(ctx, tx, conversationRunStepKindTool, claim, number, call.ID, out, true); err != nil {
			return err
		}
		return s.executionEvent(ctx, tx, row, "tool.queued", map[string]any{"step": number, "call_id": call.ID, "tool": call.Name, "arguments": call.Arguments, "parent_call_id": parentCallID, "dispatch_index": dispatchIndex, "effect": definition.Effect})
	})
	return out, replayed, err
}

func (s *ConversationStore) BeginExecutionSubtool(ctx context.Context, claim persistence.ConversationClaim, number int, callID string, authorization agentsdk.ConversationToolAuthorization) (persistence.ConversationToolExecution, bool, error) {
	var out persistence.ConversationToolExecution
	replayed := false
	if !authorization.Granted || authorization.ConfirmationRequired {
		return out, false, conversationError("forbidden", "tool_not_authorized")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		found, err := s.readExecutionTool(ctx, tx, claim, number, callID, &out)
		if err != nil {
			return err
		}
		if !found || out.ParentCallID == "" {
			return conversationError("not_found", "tool_call_not_found")
		}
		replayed = out.State != "queued"
		if out.State == "completed" {
			return nil
		}
		out.Authorization, out.LeaseOwner, out.Fence, out.UpdatedAt = authorization, claim.Owner, claim.Fence, time.Now().UTC()
		if out.State == "queued" {
			out.State = "started"
		}
		if err = s.executionWrite(ctx, tx, conversationRunStepKindTool, claim, number, callID, out, false); err != nil {
			return err
		}
		return s.executionEvent(ctx, tx, row, "tool.started", map[string]any{"step": number, "call_id": callID, "tool": out.Call.Name, "version": out.Definition.Version, "effect": out.Definition.Effect, "parent_call_id": out.ParentCallID, "dispatch_index": out.DispatchIndex})
	})
	return out, replayed, err
}

func (s *ConversationStore) BeginExecutionTool(ctx context.Context, claim persistence.ConversationClaim, number int, callID string, authorization agentsdk.ConversationToolAuthorization) (persistence.ConversationToolExecution, bool, error) {
	var out persistence.ConversationToolExecution
	replayed := false
	if !authorization.Granted || authorization.ConfirmationRequired {
		return out, false, conversationError("forbidden", "tool_not_authorized")
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		var step persistence.ConversationExecutionStep
		found, err := s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, number), &step)
		if err != nil {
			return err
		}
		if !found || step.Result == nil || step.Result.FinishReason != "tool_calls" {
			return conversationError("conflict", "step_not_ready")
		}
		width := agentsdk.ConversationParallelReadWidth(step.Input.Tools, step.Result.Message.ToolCalls, step.Input.MaxParallelTools)
		selectedIndex := -1
		for index := range step.Result.Message.ToolCalls {
			if step.Result.Message.ToolCalls[index].ID == callID {
				selectedIndex = index
				break
			}
		}
		if selectedIndex < 0 {
			return conversationError("not_found", "tool_call_not_found")
		}
		selected := &step.Result.Message.ToolCalls[selectedIndex]
		parallelBatch := 0
		if width > 1 {
			parallelBatch = selectedIndex / width
		}
		requiredBefore := selectedIndex
		if width > 1 {
			requiredBefore = selectedIndex / width * width
		}
		records, err := s.executionToolsBatch(ctx, tx, claim, number)
		if err != nil {
			return err
		}
		byCallID := make(map[string]persistence.ConversationToolExecution, len(records))
		for _, record := range records {
			if record.ParentCallID == "" {
				byCallID[record.Call.ID] = record
			}
		}
		for index := 0; index < requiredBefore; index++ {
			previous, exists := byCallID[step.Result.Message.ToolCalls[index].ID]
			if !exists || previous.State != "completed" {
				return conversationError("conflict", "previous_tool_incomplete")
			}
		}
		out, found = byCallID[callID]
		if found {
			replayed = true
			if out.State != "completed" {
				out.LeaseOwner, out.Fence = claim.Owner, claim.Fence
				if err = s.executionWrite(ctx, tx, conversationRunStepKindTool, claim, number, callID, out, false); err != nil {
					return err
				}
				return s.executionEvent(ctx, tx, row, "tool.started", map[string]any{"step": number, "call_id": callID, "tool": selected.Name, "version": out.Definition.Version, "effect": out.Definition.Effect, "parallel_width": width, "parallel_batch": parallelBatch})
			}
			return nil
		}
		var definition agentsdk.ConversationToolDefinition
		for _, def := range step.Input.Tools {
			if def.Key == selected.Name {
				definition = def
				break
			}
		}
		if definition.Key == "" || definition.Version == "" {
			return conversationError("conflict", "tool_definition_missing")
		}
		now := time.Now().UTC()
		out = persistence.ConversationToolExecution{Step: number, Call: *selected, Definition: definition, IdempotencyKey: conversationExecutionToolIdempotencyKey(conversationOwner(claim.Authority), claim.Run.ID, number, callID), Authorization: authorization, State: "started", CreatedAt: now, UpdatedAt: now}
		out.LeaseOwner, out.Fence = claim.Owner, claim.Fence
		if err = s.executionWrite(ctx, tx, conversationRunStepKindTool, claim, number, callID, out, true); err != nil {
			return err
		}
		return s.executionEvent(ctx, tx, row, "tool.started", map[string]any{"step": number, "call_id": callID, "tool": selected.Name, "version": definition.Version, "effect": definition.Effect, "parallel_width": width, "parallel_batch": parallelBatch})
	})
	return out, replayed, err
}

func validExecutionToolRejection(result agentsdk.ConversationToolResult) bool {
	var failure agentharness.SanitizedError
	if result.Status != "failed" || result.Completion != "" || len(result.Content) == 0 || json.Unmarshal(result.Content, &failure) != nil || failure.Code() != result.ErrorCode || failure.Disposition() != agentharness.ErrorDispositionFailed {
		return false
	}
	switch result.ErrorCode {
	case "arguments_invalid":
		return failure.Recovery() == agentharness.ErrorRecoveryCorrectArguments
	case "run_plan_step_unexpected":
		return failure.Recovery() == agentharness.ErrorRecoveryFollowPlan
	case "execution_limit":
		return failure.Recovery() == ""
	default:
		return false
	}
}

// RejectExecutionTools atomically records a collection of model calls rejected
// before authorization or external execution. It deliberately stores no
// granted authorization and never transitions through "started", so these
// records cannot be mistaken for attempted side effects during recovery.
func (s *ConversationStore) RejectExecutionTools(ctx context.Context, claim persistence.ConversationClaim, number int, callIDs []string, results []agentsdk.ConversationToolResult) ([]persistence.ConversationToolExecution, []bool, error) {
	if len(callIDs) == 0 || len(callIDs) != len(results) || len(callIDs) > 128 {
		return nil, nil, conversationError("bad_request", "tool_rejection_invalid")
	}
	included := make(map[string]bool, len(callIDs))
	for index, callID := range callIDs {
		if strings.TrimSpace(callID) == "" || included[callID] || !validExecutionToolRejection(results[index]) {
			return nil, nil, conversationError("bad_request", "tool_rejection_invalid")
		}
		included[callID] = true
	}
	outputs := make([]persistence.ConversationToolExecution, len(callIDs))
	replayed := make([]bool, len(callIDs))
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			return err
		}
		var step persistence.ConversationExecutionStep
		found, err := s.executionRead(ctx, tx, conversationRunStepKindStep, executionScope(claim, number), &step)
		if err != nil {
			return err
		}
		if !found || step.Result == nil || step.Result.FinishReason != "tool_calls" {
			return conversationError("conflict", "step_not_ready")
		}
		records, err := s.executionToolsBatch(ctx, tx, claim, number)
		if err != nil {
			return err
		}
		byCallID := make(map[string]persistence.ConversationToolExecution, len(records))
		for _, record := range records {
			byCallID[record.Call.ID] = record
		}
		callIndexes := make(map[string]int, len(step.Result.Message.ToolCalls))
		definitions := make(map[string]agentsdk.ConversationToolDefinition, len(step.Input.Tools))
		for index, call := range step.Result.Message.ToolCalls {
			callIndexes[call.ID] = index
		}
		for _, definition := range step.Input.Tools {
			definitions[definition.Key] = definition
		}
		type rejectionEvent struct {
			callID, tool string
			result       agentsdk.ConversationToolResult
		}
		events := make([]rejectionEvent, 0, len(callIDs))
		inserts := make([]persistence.ConversationToolExecution, 0, len(callIDs))
		updates := make([]persistence.ConversationToolExecution, 0, len(callIDs))
		for index, callID := range callIDs {
			result := results[index]
			if existing, exists := byCallID[callID]; exists {
				outputs[index], replayed[index] = existing, true
				if existing.State == "completed" {
					if existing.Result == nil {
						return conversationToolResultConflict("reject Conversation Tool", number, callID, existing.State, nil, result)
					}
					equal, compareErr := conversationValuesEqual(existing.Result, result)
					if compareErr != nil {
						return fmt.Errorf("compare rejected Conversation Tool result: %w", compareErr)
					}
					if !equal {
						return conversationToolResultConflict("reject Conversation Tool", number, callID, existing.State, existing.Result, result)
					}
					continue
				}
				existing.Authorization = agentsdk.ConversationToolAuthorization{}
				existing.Result, existing.State, existing.UpdatedAt = &result, "completed", time.Now().UTC()
				outputs[index], byCallID[callID] = existing, existing
				updates = append(updates, existing)
				events = append(events, rejectionEvent{callID: callID, tool: existing.Call.Name, result: result})
				continue
			}
			selectedIndex, found := callIndexes[callID]
			if !found {
				return conversationError("not_found", "tool_call_not_found")
			}
			selected := step.Result.Message.ToolCalls[selectedIndex]
			definition, found := definitions[selected.Name]
			if !found || definition.Version == "" {
				return conversationError("conflict", "tool_definition_missing")
			}
			width := agentsdk.ConversationParallelReadWidth(step.Input.Tools, step.Result.Message.ToolCalls, step.Input.MaxParallelTools)
			requiredBefore := selectedIndex
			if width > 1 {
				requiredBefore = selectedIndex / width * width
			}
			for previousIndex := 0; previousIndex < requiredBefore; previousIndex++ {
				previousID := step.Result.Message.ToolCalls[previousIndex].ID
				previous, exists := byCallID[previousID]
				if (!exists || previous.State != "completed") && !included[previousID] {
					return conversationError("conflict", "previous_tool_incomplete")
				}
			}
			now := time.Now().UTC()
			out := persistence.ConversationToolExecution{
				Step: number, Call: selected, Definition: definition,
				IdempotencyKey: conversationExecutionToolIdempotencyKey(conversationOwner(claim.Authority), claim.Run.ID, number, callID),
				Result:         &result, State: "completed", CreatedAt: now, UpdatedAt: now, LeaseOwner: claim.Owner, Fence: claim.Fence,
			}
			outputs[index], byCallID[callID] = out, out
			inserts = append(inserts, out)
			events = append(events, rejectionEvent{callID: callID, tool: selected.Name, result: result})
		}
		if err = s.insertConversationToolBatch(ctx, tx, claim, number, inserts); err != nil {
			return err
		}
		if err = s.updateConversationToolBatch(ctx, tx, claim, number, updates); err != nil {
			return err
		}
		if len(events) == 0 {
			return nil
		}
		original := row
		batch := make([]conversationToolRejectionEvent, len(events))
		for index, event := range events {
			batch[index] = conversationToolRejectionEvent{Step: number, CallID: event.callID, Tool: event.tool, Status: event.result.Status, ErrorCode: event.result.ErrorCode}
		}
		if err = s.toolRejectionEventsBatch(ctx, tx, &row, batch); err != nil {
			return err
		}
		return s.saveRun(ctx, tx, row, original)
	})
	return outputs, replayed, err
}

// RejectExecutionTool keeps the single-call repository API as a thin wrapper
// around the collection transaction used by production execution.
func (s *ConversationStore) RejectExecutionTool(ctx context.Context, claim persistence.ConversationClaim, number int, callID string, result agentsdk.ConversationToolResult) (persistence.ConversationToolExecution, bool, error) {
	outputs, replayed, err := s.RejectExecutionTools(ctx, claim, number, []string{callID}, []agentsdk.ConversationToolResult{result})
	if err != nil {
		return persistence.ConversationToolExecution{}, false, err
	}
	return outputs[0], replayed[0], nil
}

func (s *ConversationStore) FinishExecutionTool(ctx context.Context, claim persistence.ConversationClaim, number int, callID string, result agentsdk.ConversationToolResult) error {
	if result.Completion != "" && (result.Completion != "accepted" || result.Status != "completed") {
		return conversationError("bad_request", "tool_result_invalid")
	}
	if result.Status != "completed" && result.Status != "failed" && result.Status != "pending" && result.Status != "uncertain" || len(result.Content) > 0 && !json.Valid(result.Content) || result.Status == "failed" && result.ErrorCode == "" {
		return conversationError("bad_request", "tool_result_invalid")
	}
	if result.Status == "failed" || result.Status == "uncertain" {
		if _, err := agentharness.NewSanitizedError(agentharness.SanitizedErrorSpec{Code: result.ErrorCode, Disposition: agentharness.ErrorDisposition(result.Status)}); err != nil {
			return conversationError("bad_request", "tool_result_invalid")
		}
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		row, err := s.claimed(ctx, tx, claim)
		if err != nil {
			row, err = s.cancelledToolReceiptRow(ctx, tx, claim, number, callID)
			if err != nil {
				return err
			}
		}
		return s.finishExecutionToolReceipt(ctx, tx, claim, number, callID, result, row)
	})
}

func (s *ConversationStore) finishExecutionTool(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim, number int, callID string, result agentsdk.ConversationToolResult) error {
	row, err := s.claimed(ctx, tx, claim)
	if err != nil {
		return err
	}
	return s.finishExecutionToolReceipt(ctx, tx, claim, number, callID, result, row)
}

func conversationToolProgressFinished(plan []toolsdk.ProgressStep, progress []agentsdk.ConversationToolProgressView) bool {
	if len(progress) != len(plan) {
		return false
	}
	for index, stage := range plan {
		if progress[index].Key != stage.Key || progress[index].Status != toolsdk.ProgressStatusCompleted && !(stage.Optional && progress[index].Status == toolsdk.ProgressStatusSkipped) {
			return false
		}
	}
	return true
}

// Only the public receipt method accepts a cancelled run. Transactional local
// mutations keep using finishExecutionTool and its strict live-lease check.
func (s *ConversationStore) finishExecutionToolReceipt(ctx context.Context, tx *sql.Tx, claim persistence.ConversationClaim, number int, callID string, result agentsdk.ConversationToolResult, row conversationRunRow) error {
	var out persistence.ConversationToolExecution
	found, err := s.readExecutionTool(ctx, tx, claim, number, callID, &out)
	if err != nil {
		return err
	}
	if !found {
		return conversationError("not_found", "tool_call_not_found")
	}
	if out.State == "completed" {
		equal, compareErr := conversationValuesEqual(out.Result, result)
		if compareErr != nil {
			return fmt.Errorf("compare completed Conversation Tool result: %w", compareErr)
		}
		if !equal {
			return conversationToolResultConflict("finish Conversation Tool", number, callID, out.State, out.Result, result)
		}
		return nil
	}
	if out.Definition.MaxOutputBytes < 1 || len(result.Content) > out.Definition.MaxOutputBytes {
		return conversationError("bad_request", "tool_result_exceeded")
	}
	toolCitations, validCitations := conversationToolResultCitations(result)
	if !validCitations {
		return conversationError("bad_request", "tool_result_invalid")
	}
	if result.Completion != "" && (out.Definition.Effect != "write" || result.Completion != "accepted" || result.Status != "completed") {
		return conversationError("bad_request", "tool_result_invalid")
	}
	if result.Status == "completed" && len(out.Definition.ExecutionPlan) > 0 {
		step := conversationRunStep(&row.Run, number)
		if step == nil {
			return conversationError("conflict", "step_call_missing")
		}
		call := conversationExecutionTool(step.Calls, callID)
		if call == nil || !conversationToolProgressFinished(out.Definition.ExecutionPlan, call.Progress) {
			return conversationError("conflict", "tool_progress_incomplete")
		}
	}
	out.Result = &result
	out.State = "completed"
	if result.Status == "uncertain" {
		out.State = "uncertain"
	}
	out.UpdatedAt = time.Now().UTC()
	if err = s.executionWrite(ctx, tx, conversationRunStepKindTool, claim, number, callID, out, false); err != nil {
		return err
	}
	old := row
	if i := row.Run.Interaction; out.State == "completed" && i != nil && i.Kind == "reconciliation" && i.Step == number && i.CallID == callID {
		if err = s.closeRunInteraction(ctx, tx, &row, "resolved"); err != nil {
			return err
		}
	}
	var reference *agentsdk.ConversationResultReference
	if out.State == "completed" {
		resultHash, hashErr := conversationValueHash(result)
		if hashErr != nil {
			return fmt.Errorf("hash completed Conversation Tool result: %w", hashErr)
		}
		reference = &agentsdk.ConversationResultReference{ConversationID: claim.Run.ConversationID, RunID: claim.Run.ID, Step: number, CallID: callID, SHA256: resultHash}
	}
	previewContent, projectedResourceID, err := conversationToolEventResult(result)
	if err != nil {
		return err
	}
	preview := historyPrefix(string(previewContent), 2048)
	var citations []agentsdk.ConversationCitation
	citations = append(citations, toolCitations...)
	if err = s.event(ctx, tx, &row, "tool."+out.State, map[string]any{"step": number, "call_id": callID, "tool": out.Call.Name, "status": result.Status, "effect": out.Definition.Effect, "completion": result.Completion, "error_code": result.ErrorCode, "resource_id": projectedResourceID, "result_preview": preview, "result_reference": reference, "result_truncated": len(preview) < len(previewContent), "citations": citations, "attempt": row.Run.Attempt, "parent_call_id": out.ParentCallID, "dispatch_index": out.DispatchIndex}); err != nil {
		return err
	}
	return s.saveRun(ctx, tx, row, old)
}

func conversationToolEventResult(result agentsdk.ConversationToolResult) (json.RawMessage, string, error) {
	if result.Status != "failed" && result.Status != "uncertain" {
		return append(json.RawMessage(nil), result.Content...), result.ResourceID, nil
	}
	failure, err := agentharness.NewSanitizedError(agentharness.SanitizedErrorSpec{Code: result.ErrorCode, Disposition: agentharness.ErrorDisposition(result.Status)})
	if err != nil {
		return nil, "", conversationError("bad_request", "tool_result_invalid")
	}
	raw, err := json.Marshal(failure)
	if err != nil {
		return nil, "", errors.Join(conversationError("unavailable", "tool_result_projection_failed"), err)
	}
	return raw, "", nil
}

func conversationToolResultCitations(result agentsdk.ConversationToolResult) ([]agentsdk.ConversationCitation, bool) {
	if len(result.Citations) == 0 {
		return nil, true
	}
	if result.Status != "completed" || len(result.Citations) > 100 {
		return nil, false
	}
	out := make([]agentsdk.ConversationCitation, 0, len(result.Citations))
	seen := make(map[string]bool, len(result.Citations))
	for _, citation := range result.Citations {
		id, source, operation := strings.TrimSpace(citation.ID), strings.TrimSpace(citation.Source), strings.TrimSpace(citation.Operation)
		objectKey, recordID := strings.TrimSpace(citation.ObjectKey), strings.TrimSpace(citation.RecordID)
		title, excerpt := strings.TrimSpace(citation.Title), strings.TrimSpace(citation.Excerpt)
		if id != citation.ID || source != citation.Source || operation != citation.Operation || objectKey != citation.ObjectKey || recordID != citation.RecordID || title != citation.Title || excerpt != citation.Excerpt ||
			id == "" || len(id) > 255 || source == "" || len(source) > 255 || operation == "" || len(operation) > 128 || len(objectKey) > 128 || len(recordID) > 256 || (objectKey == "") != (recordID == "") ||
			len(title) > 512 || len(excerpt) > 4096 || !utf8.ValidString(id+source+operation+objectKey+recordID+title+excerpt) || strings.ContainsRune(id+source+operation+objectKey+recordID+title+excerpt, 0) || seen[id] {
			return nil, false
		}
		seen[id] = true
		out = append(out, agentsdk.ConversationCitation{
			ID: id, Source: source, Operation: operation, ObjectKey: objectKey, RecordID: recordID,
			Title: title, Excerpt: excerpt,
		})
	}
	return out, true
}

var _ persistence.ConversationExecutionRepository = (*ConversationStore)(nil)
var _ persistence.ConversationCodeExecutionRepository = (*ConversationStore)(nil)

func executionText(value string, limit int, required bool) bool {
	return limit > 0 && len(value) <= limit && utf8.ValidString(value) && !strings.ContainsRune(value, 0) && (!required || strings.TrimSpace(value) != "")
}
