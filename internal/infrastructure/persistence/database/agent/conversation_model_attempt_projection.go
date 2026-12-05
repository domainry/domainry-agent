package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	enterpriseconversation "github.com/domainry/domainry-agent/internal/enterprise/conversation"
	"github.com/domainry/domainry-agent/internal/enterprise/effectusage"
	"github.com/domainry/domainry-agent/internal/execution"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-orm/query"
)

// settledConversationModelAttempt distinguishes a durable Provider outcome
// from a merely started product coordinate. Reclaim may replay a settled
// Effect receipt, but it must never invoke a prepared, executing or uncertain
// generative Model Effect again: model output is nondeterministic even when the
// request and idempotency key are identical.
func (s *ConversationStore) settledConversationModelAttempt(ctx context.Context, db conversationDB, row conversationRunRow) (settled bool, returnErr error) {
	if s == nil || s.store == nil || db == nil || !row.ModelPresent || row.ModelRunAttempt <= 0 || row.ModelAttempt <= 0 {
		return false, fmt.Errorf("inspect Conversation Model attempt recovery: invalid store or coordinate")
	}
	predicate := query.And(
		query.Equal("run_namespace", enterpriseconversation.RunNamespace),
		query.Equal("scope_key", conversationRunScopeKey(row.Authority, row.Run.ConversationID)),
		query.Equal("run_id", row.Run.ID),
		query.Equal("effect_kind", string(harness.EffectKindModel)),
		query.Equal("operation_present", true),
		query.Equal("operation_scope", "conversation.model"),
		query.Equal("operation_run_attempt", int64(row.ModelRunAttempt)),
		query.Equal("operation_step", int64(row.ModelStep)),
		query.Equal("operation_attempt", int64(row.ModelAttempt)),
	)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectTable).
		Columns("status").Where(predicate).Limit(2).Build()
	if err != nil {
		return false, fmt.Errorf("build Conversation Model recovery query: %w", err)
	}
	rows, err := db.QueryContext(ctx, statement, args...)
	if err != nil {
		return false, fmt.Errorf("query Conversation Model recovery state: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Conversation Model recovery rows: %w", closeErr))
		}
	}()
	found := false
	for rows.Next() {
		if found {
			return false, fmt.Errorf("Conversation Model recovery coordinate is ambiguous")
		}
		var status string
		if scanErr := rows.Scan(&status); scanErr != nil {
			return false, fmt.Errorf("scan Conversation Model recovery state: %w", scanErr)
		}
		state, valid := harness.ParseEffectStateProjection(status)
		if !valid {
			return false, fmt.Errorf("Conversation Model recovery Effect state %q is invalid", status)
		}
		found = true
		settled = settledConversationModelEffectState(state)
	}
	if err = rows.Err(); err != nil {
		return false, fmt.Errorf("iterate Conversation Model recovery state: %w", err)
	}
	return found && settled, nil
}

func settledConversationModelEffectState(state harness.EffectState) bool {
	switch state {
	case harness.EffectStateSucceeded, harness.EffectStateFailed, harness.EffectStateCancelled:
		return true
	default:
		return false
	}
}

// hydrateConversationModelAttempts reconstructs the SDK read model from the
// canonical physical Effect ledger. The mutable Conversation Run payload never
// stores ModelAttempts and execution/recovery never reads this projection.
func (s *ConversationStore) hydrateConversationModelAttempts(ctx context.Context, row *conversationRunRow) (returnErr error) {
	if s == nil || s.store == nil || row == nil {
		return fmt.Errorf("hydrate Conversation Model attempts: invalid store or row")
	}
	row.Run.ModelAttempts = nil
	row.ModelProviderCalls = 0
	predicate := query.And(
		query.Equal("run_namespace", enterpriseconversation.RunNamespace),
		query.Equal("scope_key", conversationRunScopeKey(row.Authority, row.Run.ConversationID)),
		query.Equal("run_id", row.Run.ID),
		query.Equal("effect_kind", string(harness.EffectKindModel)),
		query.Equal("operation_present", true),
		query.Equal("operation_scope", "conversation.model"),
	)
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectTable).Columns(
		"operation_kind", "operation_run_attempt", "operation_step", "operation_attempt", "attempt_number",
		"status", "failure_class", "failure_code", "result_json", "usage_json",
		"usage_present", "usage_model_attempts", "usage_input_tokens", "usage_output_tokens", "usage_cache_read_tokens", "usage_cache_write_tokens",
		"usage_cost_micros", "usage_tool_calls", "usage_cost_units", "usage_duration_milliseconds",
		"prepared_at", "started_at", "settled_at",
	).Where(predicate).OrderBy(query.Ascending("prepared_at"), query.Ascending("operation_attempt")).Build()
	if err != nil {
		return fmt.Errorf("build Conversation Model attempt projection query: %w", err)
	}
	rows, err := s.store.Database().QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Conversation Model attempt projections: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Conversation Model attempt projection rows: %w", closeErr))
		}
	}()
	type attemptCoordinate struct {
		runAttempt int
		step       int
		number     int
	}
	seen := make(map[attemptCoordinate]bool)
	latestAttempts := make(map[[2]int]int)
	for rows.Next() {
		attempt, kernelAttempt, providerAttempts, scanErr := scanConversationModelAttemptProjection(rows)
		if scanErr != nil {
			return scanErr
		}
		if providerAttempts > int64(^uint(0)>>1)-int64(row.ModelProviderCalls) {
			return fmt.Errorf("Conversation Model Provider call count overflow")
		}
		row.ModelProviderCalls += int(providerAttempts)
		key := attemptCoordinate{runAttempt: attempt.RunAttempt, step: attempt.Step, number: attempt.Number}
		if seen[key] {
			return fmt.Errorf("duplicate Conversation Model attempt projection for run %q coordinate (%d,%d,%d)", row.Run.ID, key.runAttempt, key.step, key.number)
		}
		seen[key] = true
		series := [2]int{attempt.RunAttempt, attempt.Step}
		latestAttempts[series] = max(latestAttempts[series], attempt.Number)
		if row.KernelStatus == harness.RunStateRetryScheduled && uint32(kernelAttempt) == row.KernelAttemptNumber &&
			attempt.RunAttempt == row.Run.Attempt && attempt.Status == "failed" {
			retryAt := time.UnixMilli(row.KernelRetryAt)
			attempt.Status, attempt.RetryAt = "retry_scheduled", &retryAt
			if attempt.CompletedAt != nil && retryAt.After(*attempt.CompletedAt) {
				attempt.RetryDelayMilliseconds = retryAt.Sub(*attempt.CompletedAt).Milliseconds()
			}
		}
		row.Run.ModelAttempts = append(row.Run.ModelAttempts, attempt)
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Conversation Model attempt projections: %w", err)
	}
	sort.SliceStable(row.Run.ModelAttempts, func(left, right int) bool {
		if row.Run.ModelAttempts[left].StartedAt.Equal(row.Run.ModelAttempts[right].StartedAt) {
			return row.Run.ModelAttempts[left].Number < row.Run.ModelAttempts[right].Number
		}
		return row.Run.ModelAttempts[left].StartedAt.Before(row.Run.ModelAttempts[right].StartedAt)
	})
	for index := range row.Run.ModelAttempts {
		attempt := &row.Run.ModelAttempts[index]
		// A later physical Model Effect at the same Run/step coordinate is
		// durable proof that this failed attempt crossed ScheduleRetry and
		// RetryReady. Reconstruct that historical state from the ledger instead
		// of keeping a second mutable ModelAttempts copy in the Run JSON.
		if attempt.Status == "failed" && attempt.Number < latestAttempts[[2]int{attempt.RunAttempt, attempt.Step}] {
			attempt.Status = "retry_scheduled"
		}
		if attempt.Step < 0 || attempt.RunAttempt != row.Run.Attempt {
			continue
		}
		step := conversationRunStep(&row.Run, attempt.Step)
		if step == nil || attempt.Number < step.ModelAttempts {
			continue
		}
		step.ModelAttempts = attempt.Number
		if attempt.Status == "retry_scheduled" {
			step.Status, step.LastModelError = "retry_wait", attempt.ErrorCode
			step.RetryAt, step.RetryDelayMilliseconds = attempt.RetryAt, attempt.RetryDelayMilliseconds
		}
	}
	return nil
}

func scanConversationModelAttemptProjection(scanner interface{ Scan(...any) error }) (agentsdk.ConversationModelAttempt, int64, int64, error) {
	var operationKind, status string
	var runAttempt, step, attemptNumber, kernelAttempt, preparedAt, startedAt, settledAt int64
	var failureClass, failureCode sql.NullString
	var resultJSON, usageJSON []byte
	var usagePresent bool
	var usageModelAttempts, usageInputTokens, usageOutputTokens, usageCacheReadTokens, usageCacheWriteTokens int64
	var usageCostMicros, usageToolCalls, usageCostUnits, usageDurationMilliseconds int64
	if err := scanner.Scan(
		&operationKind, &runAttempt, &step, &attemptNumber, &kernelAttempt,
		&status, &failureClass, &failureCode, &resultJSON, &usageJSON,
		&usagePresent, &usageModelAttempts, &usageInputTokens, &usageOutputTokens, &usageCacheReadTokens, &usageCacheWriteTokens,
		&usageCostMicros, &usageToolCalls, &usageCostUnits, &usageDurationMilliseconds,
		&preparedAt, &startedAt, &settledAt,
	); err != nil {
		return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("scan Conversation Model attempt projection: %w", err)
	}
	if operationKind != enterpriseconversation.ModelEffectModeReply && operationKind != enterpriseconversation.ModelEffectModeSummary && operationKind != enterpriseconversation.ModelEffectModeExecution ||
		runAttempt <= 0 || step < -4096 || step > 4096 || attemptNumber <= 0 || kernelAttempt <= 0 || preparedAt <= 0 {
		return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("Conversation Model attempt physical projection is invalid")
	}
	started := startedAt
	if started <= 0 {
		started = preparedAt
	}
	attempt := agentsdk.ConversationModelAttempt{
		Step: int(step), RunAttempt: int(runAttempt), Number: int(attemptNumber), Status: "started", StartedAt: time.UnixMilli(started),
	}
	effectState, validEffectState := harness.ParseEffectStateProjection(status)
	if !validEffectState {
		return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("Conversation Model Effect state %q is invalid", status)
	}
	finished := false
	switch effectState {
	case harness.EffectStatePrepared, harness.EffectStateExecuting, harness.EffectStateUncertain:
	case harness.EffectStateSucceeded:
		attempt.Status, finished = "completed", true
	case harness.EffectStateFailed, harness.EffectStateCancelled:
		attempt.Status, attempt.ErrorCode, finished = "failed", failureCode.String, true
	default:
		return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("Conversation Model Effect state %q is invalid", status)
	}
	if finished {
		if settledAt <= 0 {
			return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("Conversation Model attempt settlement time is unavailable")
		}
		completed := time.UnixMilli(settledAt)
		attempt.CompletedAt = &completed
	}
	usage, err := decodeConversationModelEffectUsage(usageJSON, usagePresent, harness.EffectUsageSpec{
		ModelAttempts: usageModelAttempts,
		InputTokens:   usageInputTokens, OutputTokens: usageOutputTokens,
		CacheReadTokens: usageCacheReadTokens, CacheWriteTokens: usageCacheWriteTokens,
		CostMicros: usageCostMicros, ToolCalls: usageToolCalls, CostUnits: usageCostUnits,
		DurationMilliseconds: usageDurationMilliseconds,
	})
	if err != nil {
		return agentsdk.ConversationModelAttempt{}, 0, 0, err
	}
	attempt.Usage = usage
	if len(resultJSON) != 0 {
		var result harness.InputSnapshot
		if err = json.Unmarshal(resultJSON, &result); err != nil {
			return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("decode Conversation Model Effect result snapshot: %w", err)
		}
		receipt, receiptErr := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result})
		if receiptErr != nil {
			return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("restore Conversation Model Effect receipt: %w", receiptErr)
		}
		if len(usageJSON) != 0 {
			var usageValue harness.EffectUsage
			if err = json.Unmarshal(usageJSON, &usageValue); err != nil {
				return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("decode Conversation Model Effect usage snapshot: %w", err)
			}
			receipt, receiptErr = harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: result, Usage: &usageValue})
			if receiptErr != nil {
				return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("restore Conversation Model Effect receipt with usage: %w", receiptErr)
			}
		}
		if effectState == harness.EffectStateFailed && receipt.Result().Contract() == execution.EffectResourceAdmissionReceiptContract {
			attempt.ErrorCode = failureCode.String
		} else if effectState == harness.EffectStateFailed || effectState == harness.EffectStateCancelled {
			details, decodeErr := enterpriseconversation.DecodeModelEffectFailure(receipt)
			if decodeErr != nil {
				return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("decode Conversation Model failure receipt: %w", decodeErr)
			}
			attempt.ErrorCode, attempt.Usage = details.ErrorCode, details.Usage
		} else if effectState == harness.EffectStateSucceeded {
			result, resultErr := harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
				Outcome: harness.EffectOutcomeSucceeded, Receipt: receipt.Result(), Usage: receipt.Usage(),
			})
			if resultErr != nil {
				return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("restore successful Conversation Model Effect result: %w", resultErr)
			}
			if _, decodeErr := enterpriseconversation.DecodeModelEffectResult(result); decodeErr != nil {
				return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("decode successful Conversation Model Effect receipt: %w", decodeErr)
			}
		}
	} else if effectState == harness.EffectStateCancelled && failureClass.Valid && failureCode.Valid {
		// Lease takeover starts a new product attempt and atomically cancels an
		// older prepared/executing Model Effect as model_attempt_superseded. That
		// Kernel cancellation never crossed the Provider result boundary, so it
		// correctly has failure facts but no Provider receipt or usage. Successful
		// Effects and Handler-produced failures still require their typed receipt.
		attempt.ErrorCode = failureCode.String
	} else if finished {
		return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("settled Conversation Model Effect receipt is unavailable")
	}
	if attempt.Status == "completed" && (failureClass.Valid || failureCode.Valid) || attempt.Status == "failed" && (!failureClass.Valid || !failureCode.Valid) {
		return agentsdk.ConversationModelAttempt{}, 0, 0, fmt.Errorf("Conversation Model Effect failure physical projection drift")
	}
	return attempt, kernelAttempt, usageModelAttempts, nil
}

func decodeConversationModelEffectUsage(raw []byte, present bool, projection harness.EffectUsageSpec) (map[string]any, error) {
	if len(raw) == 0 {
		if present || !emptyEffectUsageProjection(projection) {
			return nil, fmt.Errorf("Conversation Model Effect usage physical projection drift")
		}
		return nil, nil
	}
	var usage harness.EffectUsage
	if err := json.Unmarshal(raw, &usage); err != nil {
		return nil, fmt.Errorf("decode Conversation Model Effect usage: %w", err)
	}
	if !present || !effectUsageProjectionMatches(usage, projection) {
		return nil, fmt.Errorf("Conversation Model Effect usage physical projection drift")
	}
	value, err := effectusage.DecodeMap(&usage, "enterprise.conversation.model-usage")
	if err != nil {
		return nil, fmt.Errorf("decode Conversation Model Effect usage evidence: %w", err)
	}
	return value, nil
}
