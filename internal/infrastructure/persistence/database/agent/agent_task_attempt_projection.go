package agent

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisetask "github.com/domainry/domainry-agent/internal/enterprise/task"
	"github.com/domainry/domainry-agent/internal/harness"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
	"github.com/domainry/domainry-orm/query"
)

const agentTaskAttemptProjectionChunkSize = 200

type agentTaskAttemptProjectionKey struct {
	scopeKey   string
	runID      string
	runAttempt int64
	attempt    int64
}

// hydrateAgentTaskAttempts reconstructs the legacy SDK aggregate view from
// the canonical Harness Provider Effects. It performs one set query per
// bounded chunk; callers must never replace it with a Run-by-Run read loop.
func (s *AgentTaskRunStore) hydrateAgentTaskAttempts(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun) (map[string]int64, error) {
	candidateAttempts := make(map[string]int64, len(runs))
	if s == nil || s.store == nil || database == nil || len(runs) == 0 {
		return candidateAttempts, nil
	}
	indexes := make(map[string]int, len(runs))
	authorizationKeys := make([]map[string]struct{}, len(runs))
	for index := range runs {
		runs[index].Attempts = nil
		runs[index].Evidence.Usage = nil
		runs[index].Evidence.Authorization = nil
		authorizationKeys[index] = make(map[string]struct{})
		key := taskProjectionKey(runs[index].TenantID, runs[index].ID)
		if _, exists := indexes[key]; exists {
			return nil, fmt.Errorf("duplicate Agent Task attempt projection identity %q", runs[index].ID)
		}
		indexes[key] = index
	}
	seen := make(map[agentTaskAttemptProjectionKey]bool)
	for offset := 0; offset < len(runs); offset += agentTaskAttemptProjectionChunkSize {
		end := min(offset+agentTaskAttemptProjectionChunkSize, len(runs))
		if err := s.hydrateAgentTaskAttemptChunk(ctx, database, runs, indexes, seen, authorizationKeys, candidateAttempts, offset, end); err != nil {
			return nil, err
		}
	}
	for index := range runs {
		sort.Slice(runs[index].Attempts, func(left, right int) bool {
			return runs[index].Attempts[left].Number < runs[index].Attempts[right].Number
		})
	}
	return candidateAttempts, nil
}

func (s *AgentTaskRunStore) hydrateAgentTaskAttemptChunk(ctx context.Context, database harnessQueryContext, runs []agentmodel.AgentTaskRun, indexes map[string]int, seen map[agentTaskAttemptProjectionKey]bool, authorizationKeys []map[string]struct{}, candidateAttempts map[string]int64, offset, end int) (returnErr error) {
	predicates := make([]query.Predicate, end-offset)
	for index := offset; index < end; index++ {
		predicates[index-offset] = query.And(query.Equal("scope_key", runs[index].TenantID), query.Equal("run_id", runs[index].ID))
	}
	statement, args, err := query.NewSelectBuilder(s.store.Renderer(), harnessRunEffectTable).Columns(
		"authorization_json", "plan_json",
		"scope_key", "run_id", "attempt_number", "operation_present", "operation_scope", "operation_kind", "operation_run_attempt", "operation_step", "operation_attempt",
		"status", "failure_class", "failure_code", "result_json", "usage_json",
		"usage_present", "usage_input_tokens", "usage_output_tokens", "usage_cache_read_tokens", "usage_cache_write_tokens",
		"usage_cost_micros", "usage_tool_calls", "usage_cost_units", "usage_duration_milliseconds",
		"provider_operation_id", "provider_idempotency_receipt", "external_version", "prepared_at", "started_at", "settled_at",
	).Where(query.And(
		query.Equal("run_namespace", enterprisetask.RunNamespace),
		query.Equal("handler_key", enterprisetask.ProviderEffectHandlerKey),
		query.Or(predicates...),
	)).OrderBy(query.Ascending("scope_key"), query.Ascending("run_id"), query.Ascending("operation_run_attempt"), query.Ascending("operation_attempt")).Build()
	if err != nil {
		return err
	}
	rows, err := database.QueryContext(ctx, statement, args...)
	if err != nil {
		return fmt.Errorf("query Agent Task attempt projections: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("close Agent Task attempt projection rows: %w", closeErr))
		}
	}()
	for rows.Next() {
		var authorizationJSON, planJSON []byte
		var scopeKey, runID, operationScope, operationKind, status string
		var kernelAttempt, operationRunAttempt, operationStep, operationAttempt, preparedAt, startedAt, settledAt int64
		var operationPresent bool
		var failureClass, failureCode, providerOperation, providerReceipt, externalVersion sql.NullString
		var resultJSON, usageJSON []byte
		var usagePresent bool
		var usageInputTokens, usageOutputTokens, usageCacheReadTokens, usageCacheWriteTokens int64
		var usageCostMicros, usageToolCalls, usageCostUnits, usageDurationMilliseconds int64
		if err = rows.Scan(
			&authorizationJSON, &planJSON,
			&scopeKey, &runID, &kernelAttempt, &operationPresent, &operationScope, &operationKind, &operationRunAttempt, &operationStep, &operationAttempt,
			&status, &failureClass, &failureCode, &resultJSON, &usageJSON,
			&usagePresent, &usageInputTokens, &usageOutputTokens, &usageCacheReadTokens, &usageCacheWriteTokens,
			&usageCostMicros, &usageToolCalls, &usageCostUnits, &usageDurationMilliseconds,
			&providerOperation, &providerReceipt, &externalVersion, &preparedAt, &startedAt, &settledAt,
		); err != nil {
			return fmt.Errorf("scan Agent Task attempt projection: %w", err)
		}
		position, exists := indexes[taskProjectionKey(scopeKey, runID)]
		attemptKey := agentTaskAttemptProjectionKey{scopeKey: scopeKey, runID: runID, runAttempt: operationRunAttempt, attempt: operationAttempt}
		if !exists || kernelAttempt <= 0 || !operationPresent || operationScope != "task.provider" || operationKind != "execute" || operationRunAttempt <= 0 || operationStep != 0 || operationAttempt <= 0 || seen[attemptKey] {
			return fmt.Errorf("Agent Task attempt physical operation projection is invalid for run %q coordinate (%d,%d)", runID, operationRunAttempt, operationAttempt)
		}
		seen[attemptKey] = true
		reference, authorizationEvidence, decodeErr := decodeAgentTaskProviderAuthorization(authorizationJSON, planJSON)
		if decodeErr != nil {
			return fmt.Errorf("decode Agent Task Provider authorization for run %q attempt %d: %w", runID, operationAttempt, decodeErr)
		}
		if reference.TenantID != scopeKey || reference.TaskRunID != runID || int64(reference.RunAttempt) != operationRunAttempt || int64(reference.ProviderAttempt) != operationAttempt || operationRunAttempt != kernelAttempt {
			return fmt.Errorf("Agent Task attempt physical/frozen operation projection drift for run %q coordinate (%d,%d)", runID, operationRunAttempt, operationAttempt)
		}
		if appendErr := appendAgentAuthorizationEvidence(&runs[position].Evidence.Authorization, authorizationKeys[position], authorizationEvidence); appendErr != nil {
			return fmt.Errorf("project Agent Task Provider authorization for run %q attempt %d: %w", runID, operationAttempt, appendErr)
		}
		attempt, usage, candidates, decodeErr := decodeAgentTaskAttemptProjection(
			operationRunAttempt, status, failureClass, failureCode, resultJSON, usageJSON,
			usagePresent, harness.EffectUsageSpec{
				InputTokens: usageInputTokens, OutputTokens: usageOutputTokens,
				CacheReadTokens: usageCacheReadTokens, CacheWriteTokens: usageCacheWriteTokens,
				CostMicros: usageCostMicros, ToolCalls: usageToolCalls, CostUnits: usageCostUnits,
				DurationMilliseconds: usageDurationMilliseconds,
			},
			providerOperation, providerReceipt, externalVersion, preparedAt, startedAt, settledAt,
		)
		if decodeErr != nil {
			return fmt.Errorf("decode Agent Task attempt projection for run %q attempt %d: %w", runID, operationAttempt, decodeErr)
		}
		runs[position].Attempts = append(runs[position].Attempts, attempt)
		// Provider Effects are ordered by attempt number. Preserve the latest
		// non-empty billed usage, matching Task projection semantics without
		// duplicating the usage snapshot in the root payload.
		if len(usage) != 0 {
			runs[position].Evidence.Usage = usage
		}
		if len(candidates) != 0 {
			if runs[position].Evidence.Memory == nil {
				runs[position].Evidence.Memory = &agentsdk.AgentMemoryEvidence{}
			}
			runs[position].Evidence.Memory.Candidates = append([]agentsdk.AgentMemoryCandidate(nil), candidates...)
			runs[position].Evidence.Memory.CandidateReceipts = nil
			candidateAttempts[taskProjectionKey(scopeKey, runID)] = operationRunAttempt
		}
	}
	if err = rows.Err(); err != nil {
		return fmt.Errorf("iterate Agent Task attempt projections: %w", err)
	}
	return nil
}

func decodeAgentTaskProviderAuthorization(authorizationJSON, planJSON []byte) (enterprisetask.ProviderEffectReference, agentmodel.AgentAuthorizationEvidence, error) {
	var authorization, plan harness.InputSnapshot
	if err := json.Unmarshal(authorizationJSON, &authorization); err != nil {
		return enterprisetask.ProviderEffectReference{}, agentmodel.AgentAuthorizationEvidence{}, fmt.Errorf("decode Provider Effect authorization snapshot: %w", err)
	}
	if err := json.Unmarshal(planJSON, &plan); err != nil {
		return enterprisetask.ProviderEffectReference{}, agentmodel.AgentAuthorizationEvidence{}, fmt.Errorf("decode Provider Effect plan snapshot: %w", err)
	}
	reference, providerAuthorization, err := enterprisetask.DecodeProviderEffectPreparedSnapshots(authorization, plan)
	if err != nil {
		return enterprisetask.ProviderEffectReference{}, agentmodel.AgentAuthorizationEvidence{}, fmt.Errorf("decode Provider PreparedEffect authorization: %w", err)
	}
	return reference, providerAuthorization.Evidence, nil
}

func appendAgentAuthorizationEvidence(values *[]agentmodel.AgentAuthorizationEvidence, keys map[string]struct{}, value agentmodel.AgentAuthorizationEvidence) error {
	raw, err := marshalDurableJSON(value)
	if err != nil {
		return fmt.Errorf("encode Agent Task authorization evidence: %w", err)
	}
	key := string(raw)
	if _, exists := keys[key]; exists {
		return nil
	}
	keys[key] = struct{}{}
	*values = append(*values, value)
	return nil
}

func decodeAgentTaskAttemptProjection(
	attemptNumber int64,
	status string,
	failureClass, failureCode sql.NullString,
	resultJSON, usageJSON []byte,
	usagePresent bool,
	usageProjection harness.EffectUsageSpec,
	providerOperation, providerReceipt, externalVersion sql.NullString,
	preparedAt, startedAt, settledAt int64,
) (agentmodel.AgentTaskAttempt, map[string]any, []agentsdk.AgentMemoryCandidate, error) {
	started := startedAt
	if started <= 0 {
		started = preparedAt
	}
	if started <= 0 {
		return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("attempt start time is unavailable")
	}
	attempt := agentmodel.AgentTaskAttempt{
		Number: int(attemptNumber), StartedAt: timeValueFromMillis(started), ExternalRunID: nullStringValue(providerOperation),
		ErrorClass: nullStringValue(failureClass), ErrorCode: nullStringValue(failureCode),
		Retryable: nullStringValue(failureClass) == string(harness.FailureClassRetryable),
	}
	if settledAt > 0 && harnessEffectStateFinished(status) {
		finished := timeValueFromMillis(settledAt)
		attempt.FinishedAt = &finished
	}
	if len(resultJSON) == 0 {
		return attempt, nil, nil, nil
	}
	var resultSnapshot harness.InputSnapshot
	if err := json.Unmarshal(resultJSON, &resultSnapshot); err != nil {
		return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("decode Provider Effect result snapshot: %w", err)
	}
	var usageSnapshot *harness.EffectUsage
	if len(usageJSON) != 0 {
		var usage harness.EffectUsage
		if err := json.Unmarshal(usageJSON, &usage); err != nil {
			return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("decode Provider Effect usage snapshot: %w", err)
		}
		if !usagePresent || !effectUsageProjectionMatches(usage, usageProjection) {
			return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("Provider Effect usage physical projection drift")
		}
		usageSnapshot = &usage
	} else if usagePresent || !emptyEffectUsageProjection(usageProjection) {
		return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("Provider Effect usage physical projection drift")
	}
	outcome, failure, err := agentTaskEffectOutcome(status, failureClass, failureCode)
	if err != nil {
		return agentmodel.AgentTaskAttempt{}, nil, nil, err
	}
	result, err := harnessports.NewEffectResultWithMetadata(harnessports.EffectResultSpec{
		Outcome: outcome, Receipt: resultSnapshot, ProviderOperation: nullStringValue(providerOperation),
		IdempotencyReceipt: nullStringValue(providerReceipt), ExternalVersion: nullStringValue(externalVersion), Usage: usageSnapshot, Failure: failure,
	})
	if err != nil {
		return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("restore Provider Effect result: %w", err)
	}
	providerOutcome, err := enterprisetask.DecodeProviderEffectOutcome(result)
	if err != nil {
		return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("decode Provider Effect outcome: %w", err)
	}
	attempt.ExternalRunID = strings.TrimSpace(providerOutcome.Result.ExternalRunID)
	if providerOutcome.Result.Status == "failed" {
		attempt.ErrorCode = strings.TrimSpace(providerOutcome.Result.ErrorCode)
		if providerOutcome.FailureClass == "" || attempt.ErrorClass != string(providerOutcome.FailureClass) || attempt.Retryable != (providerOutcome.FailureClass == harness.FailureClassRetryable) {
			return agentmodel.AgentTaskAttempt{}, nil, nil, fmt.Errorf("Provider Effect failure physical projection drift")
		}
	}
	var candidates []agentsdk.AgentMemoryCandidate
	if providerOutcome.Result.Status == agentsdk.ProviderRunCompleted {
		candidates = providerOutcome.Result.MemoryCandidates
	}
	return attempt, providerOutcome.Result.Usage, candidates, nil
}

func effectUsageProjectionMatches(usage harness.EffectUsage, projection harness.EffectUsageSpec) bool {
	return usage.Valid() && usage.InputTokens() == projection.InputTokens && usage.OutputTokens() == projection.OutputTokens &&
		usage.CacheReadTokens() == projection.CacheReadTokens && usage.CacheWriteTokens() == projection.CacheWriteTokens &&
		usage.CostMicros() == projection.CostMicros && usage.ToolCalls() == projection.ToolCalls && usage.CostUnits() == projection.CostUnits &&
		usage.DurationMilliseconds() == projection.DurationMilliseconds
}

func emptyEffectUsageProjection(projection harness.EffectUsageSpec) bool {
	return projection.InputTokens == 0 && projection.OutputTokens == 0 && projection.CacheReadTokens == 0 && projection.CacheWriteTokens == 0 &&
		projection.CostMicros == 0 && projection.ToolCalls == 0 && projection.CostUnits == 0 && projection.DurationMilliseconds == 0
}

func agentTaskEffectOutcome(status string, failureClass, failureCode sql.NullString) (harness.EffectOutcome, *harness.EffectFailure, error) {
	var outcome harness.EffectOutcome
	switch status {
	case string(harness.EffectStateSucceeded), string(harness.EffectStateCompensated):
		outcome = harness.EffectOutcomeSucceeded
	case string(harness.EffectStateFailed), string(harness.EffectStateCompensationFailed):
		outcome = harness.EffectOutcomeFailed
	case string(harness.EffectStateCancelled):
		outcome = harness.EffectOutcomeCancelled
	case string(harness.EffectStateUncertain):
		outcome = harness.EffectOutcomeUncertain
	default:
		return "", nil, fmt.Errorf("Provider Effect state %q has a result before settlement", status)
	}
	if outcome == harness.EffectOutcomeSucceeded {
		return outcome, nil, nil
	}
	failure, err := harness.NewEffectFailure(harness.FailureClass(nullStringValue(failureClass)), nullStringValue(failureCode))
	if err != nil {
		return "", nil, fmt.Errorf("restore Provider Effect failure: %w", err)
	}
	return outcome, &failure, nil
}

func harnessEffectStateFinished(state string) bool {
	switch state {
	case string(harness.EffectStateSucceeded), string(harness.EffectStateFailed), string(harness.EffectStateCancelled), string(harness.EffectStateCompensated), string(harness.EffectStateCompensationFailed):
		return true
	default:
		return false
	}
}
