package agenteval

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	agentharness "github.com/domainry/domainry-agent/internal/harness"
)

const (
	ProviderCallModeExternal  = "external"
	ProviderCallModeSimulated = "simulated"
)

// ProviderCallSource records whether model attempts crossed a real Provider
// transport or used an in-process deterministic model. External evidence must
// bind the redacted Provider call batch so a release gate cannot infer a live
// call merely from model-attempt counters in the Harness trajectory.
type ProviderCallSource struct {
	mode          string
	recordSHA256  string
	externalCalls int
}

func ExternalProviderCallSource(recordSHA256 string, externalCalls int) (ProviderCallSource, error) {
	source := ProviderCallSource{mode: ProviderCallModeExternal, recordSHA256: strings.ToLower(strings.TrimSpace(recordSHA256)), externalCalls: externalCalls}
	if !validSHA256(source.recordSHA256) || source.externalCalls < 1 {
		return ProviderCallSource{}, fmt.Errorf("external Provider record SHA-256 or call count is invalid")
	}
	return source, nil
}

func SimulatedProviderCallSource() ProviderCallSource {
	return ProviderCallSource{mode: ProviderCallModeSimulated}
}

func (source ProviderCallSource) validate() error {
	switch source.mode {
	case ProviderCallModeExternal:
		if !validSHA256(source.recordSHA256) || source.externalCalls < 1 {
			return fmt.Errorf("external Provider record SHA-256 or call count is invalid")
		}
	case ProviderCallModeSimulated:
		if source.recordSHA256 != "" || source.externalCalls != 0 {
			return fmt.Errorf("simulated Provider source cannot carry an external record")
		}
	default:
		return fmt.Errorf("Provider call source is required")
	}
	return nil
}

// ModelFixtureObservation converts the production trajectory replay contract
// into evaluation evidence. It deliberately accepts no live-call counters: a
// recorded fixture that reaches a provider or a tool is invalid by definition.
func ModelFixtureObservation(trajectory agentsdk.ConversationTrajectory, replay agentsdk.ConversationTrajectoryReplay, fixtureID string) (ExecutionEvidence, Usage, error) {
	if err := validateTrajectory(trajectory); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if trajectory.RunStatus != "completed" {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("model fixture requires a completed trajectory")
	}
	fixtureID = strings.TrimSpace(fixtureID)
	if fixtureID == "" || replay.Mode != agentsdk.ConversationReplayModelFixture || replay.EffectsExecuted || replay.TrajectorySHA256 != trajectory.SHA256 || replay.Source.ConversationID != trajectory.Source.ConversationID || replay.Source.RunID != trajectory.Source.RunID {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("model fixture replay does not match the trajectory")
	}
	if replay.ConsumedRequests != len(trajectory.Requests) || len(replay.RecordedResponses) != len(trajectory.Responses) || len(replay.RecordedTools) != len(trajectory.Tools) {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("model fixture replay did not consume the complete trajectory")
	}
	for index := range trajectory.Responses {
		if replay.RecordedResponses[index].SHA256 != trajectory.Responses[index].SHA256 {
			return ExecutionEvidence{}, Usage{}, fmt.Errorf("model fixture response %d does not match the trajectory", index)
		}
	}
	for index := range trajectory.Tools {
		if replay.RecordedTools[index].SHA256 != trajectory.Tools[index].SHA256 {
			return ExecutionEvidence{}, Usage{}, fmt.Errorf("model fixture tool %d does not match the trajectory", index)
		}
	}
	usage, tools, err := trajectoryUsage(trajectory)
	if err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	return ExecutionEvidence{
		TrajectorySHA256:         trajectory.SHA256,
		ObservedSteps:            len(trajectory.Responses),
		FixtureKind:              "trajectory",
		FixtureID:                fixtureID,
		ExpectedModelCalls:       len(trajectory.Requests),
		ConsumedModelCalls:       replay.ConsumedRequests,
		ExpectedToolCalls:        tools.executions,
		ConsumedToolCalls:        tools.executions,
		ExpectedToolInteractions: tools.interactions,
		ConsumedToolInteractions: tools.interactions,
	}, usage, nil
}

// IsolatedEffectObservation converts a live production trajectory into the
// metrics used by the evaluation scorer. Side-effect receipts remain explicit
// Case/Run evidence because the generic trajectory contract cannot decide which
// business effects a scenario expected or prohibited.
func IsolatedEffectObservation(trajectory agentsdk.ConversationTrajectory, run agentsdk.ConversationRun, source ProviderCallSource) (ExecutionEvidence, Usage, error) {
	if err := source.validate(); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if err := validateTrajectory(trajectory); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if run.ID != trajectory.Source.RunID || run.ConversationID != trajectory.Source.ConversationID || run.Status != trajectory.RunStatus || run.ErrorCode != trajectory.ErrorCode || len(run.ModelAttempts) == 0 {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("conversation run does not match the isolated trajectory")
	}
	trajectoryUsage, tools, err := trajectoryUsage(trajectory)
	if err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	usage, successful, err := modelAttemptUsage(run.ModelAttempts)
	if err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if successful.ModelCalls != trajectoryUsage.ModelCalls || successful.InputTokens != trajectoryUsage.InputTokens || successful.OutputTokens != trajectoryUsage.OutputTokens || successful.CacheReadTokens != trajectoryUsage.CacheReadTokens || successful.CacheWriteTokens != trajectoryUsage.CacheWriteTokens || successful.CostMicros != trajectoryUsage.CostMicros {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("durable model attempts do not match the isolated trajectory")
	}
	usage.ToolCalls = trajectoryUsage.ToolCalls
	if source.externalCalls > usage.ModelCalls {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("external Provider record has %d calls but the run has %d model attempts", source.externalCalls, usage.ModelCalls)
	}
	evidence := ExecutionEvidence{
		TrajectorySHA256: trajectory.SHA256, ObservedSteps: len(trajectory.Responses), ProviderCallMode: source.mode,
		ProviderRecordSHA256: source.recordSHA256, LiveToolExecutions: tools.executions,
		LiveToolInteractions: tools.interactions, RejectedToolCalls: tools.rejected,
	}
	if source.mode == ProviderCallModeExternal {
		evidence.ExternalProviderCalls = source.externalCalls
		evidence.LocalModelCalls = usage.ModelCalls - source.externalCalls
	} else {
		evidence.LocalModelCalls = usage.ModelCalls
	}
	return evidence, usage, nil
}

func modelAttemptUsage(attempts []agentsdk.ConversationModelAttempt) (Usage, Usage, error) {
	all := Usage{ModelCalls: len(attempts)}
	successful := Usage{}
	for index, attempt := range attempts {
		if attempt.Status != "completed" && attempt.Status != "failed" && attempt.Status != "retry_scheduled" {
			return Usage{}, Usage{}, fmt.Errorf("model attempt %d has invalid terminal status", index)
		}
		input, inputFound, err := usageCount(attempt.Usage, "input_tokens", "prompt_tokens")
		if err != nil {
			return Usage{}, Usage{}, fmt.Errorf("model attempt %d input usage: %w", index, err)
		}
		output, outputFound, err := usageCount(attempt.Usage, "output_tokens", "completion_tokens")
		if err != nil {
			return Usage{}, Usage{}, fmt.Errorf("model attempt %d output usage: %w", index, err)
		}
		if attempt.Status == "completed" && (!inputFound || !outputFound) {
			return Usage{}, Usage{}, fmt.Errorf("model attempt %d successful usage is incomplete", index)
		}
		cost, _, err := usageCount(attempt.Usage, "cost_micros")
		if err != nil {
			return Usage{}, Usage{}, fmt.Errorf("model attempt %d cost usage: %w", index, err)
		}
		cacheRead, cacheWrite, err := cacheUsageCounts(attempt.Usage)
		if err != nil {
			return Usage{}, Usage{}, fmt.Errorf("model attempt %d cache usage: %w", index, err)
		}
		all.InputTokens += input
		all.OutputTokens += output
		all.CacheReadTokens += cacheRead
		all.CacheWriteTokens += cacheWrite
		all.CostMicros += cost
		if attempt.Status == "completed" {
			successful.ModelCalls++
			successful.InputTokens += input
			successful.OutputTokens += output
			successful.CacheReadTokens += cacheRead
			successful.CacheWriteTokens += cacheWrite
			successful.CostMicros += cost
		}
	}
	return all, successful, nil
}

func validateTrajectory(trajectory agentsdk.ConversationTrajectory) error {
	if trajectory.Version != agentsdk.ConversationTrajectoryVersion || !validSHA256(trajectory.SHA256) || strings.TrimSpace(trajectory.Source.ConversationID) == "" || strings.TrimSpace(trajectory.Source.RunID) == "" || len(trajectory.Requests) == 0 || len(trajectory.Responses) > len(trajectory.Requests) {
		return fmt.Errorf("conversation trajectory is incomplete")
	}
	switch trajectory.RunStatus {
	case "completed":
		if trajectory.ErrorCode != "" || len(trajectory.Requests) != len(trajectory.Responses) {
			return fmt.Errorf("completed conversation trajectory is incomplete")
		}
	case "failed":
		if strings.TrimSpace(trajectory.ErrorCode) == "" || len(trajectory.Requests)-len(trajectory.Responses) > 1 {
			return fmt.Errorf("failed conversation trajectory is incomplete")
		}
	case "cancelled":
		if len(trajectory.Requests)-len(trajectory.Responses) > 1 {
			return fmt.Errorf("cancelled conversation trajectory is incomplete")
		}
	default:
		return fmt.Errorf("conversation trajectory is not terminal")
	}
	for index, request := range trajectory.Requests {
		if request.Index != index || request.SHA256 == "" || !validSHA256(request.SHA256) {
			return fmt.Errorf("conversation trajectory request %d is invalid", index)
		}
		if index >= len(trajectory.Responses) {
			continue
		}
		response := trajectory.Responses[index]
		if response.RequestIndex != index || !validSHA256(response.SHA256) {
			return fmt.Errorf("conversation trajectory response %d is invalid", index)
		}
	}
	for index, tool := range trajectory.Tools {
		if strings.TrimSpace(tool.Call.ID) == "" || !validSHA256(tool.SHA256) || !validSHA256(tool.Definition.SHA256) {
			return fmt.Errorf("conversation trajectory tool %d is invalid", index)
		}
	}
	return nil
}

type trajectoryToolUsage struct {
	executions   int
	interactions int
	rejected     int
}

func observeTrajectoryTools(tools []agentsdk.ConversationTrajectoryTool) trajectoryToolUsage {
	out := trajectoryToolUsage{interactions: len(tools)}
	for _, tool := range tools {
		if tool.Result != nil {
			if _, rejected := agentharness.ParseToolRejection(tool.Result.Status, tool.Result.Completion, tool.Result.ErrorCode, tool.Result.Content); rejected {
				out.rejected++
				continue
			}
		}
		out.executions++
	}
	return out
}

func trajectoryUsage(trajectory agentsdk.ConversationTrajectory) (Usage, trajectoryToolUsage, error) {
	tools := observeTrajectoryTools(trajectory.Tools)
	out := Usage{ModelCalls: len(trajectory.Responses), ToolCalls: tools.executions}
	for index, response := range trajectory.Responses {
		input, found, err := usageCount(response.Usage, "input_tokens", "prompt_tokens")
		if err != nil {
			return Usage{}, trajectoryToolUsage{}, fmt.Errorf("trajectory response %d input usage: %w", index, err)
		}
		if !found {
			return Usage{}, trajectoryToolUsage{}, fmt.Errorf("trajectory response %d input usage is missing", index)
		}
		output, found, err := usageCount(response.Usage, "output_tokens", "completion_tokens")
		if err != nil {
			return Usage{}, trajectoryToolUsage{}, fmt.Errorf("trajectory response %d output usage: %w", index, err)
		}
		if !found {
			return Usage{}, trajectoryToolUsage{}, fmt.Errorf("trajectory response %d output usage is missing", index)
		}
		cost, _, err := usageCount(response.Usage, "cost_micros")
		if err != nil {
			return Usage{}, trajectoryToolUsage{}, fmt.Errorf("trajectory response %d cost usage: %w", index, err)
		}
		cacheRead, cacheWrite, err := cacheUsageCounts(response.Usage)
		if err != nil {
			return Usage{}, trajectoryToolUsage{}, fmt.Errorf("trajectory response %d cache usage: %w", index, err)
		}
		out.InputTokens += input
		out.OutputTokens += output
		out.CacheReadTokens += cacheRead
		out.CacheWriteTokens += cacheWrite
		out.CostMicros += cost
	}
	return out, tools, nil
}

func usageCount(usage map[string]any, keys ...string) (int64, bool, error) {
	for _, key := range keys {
		value, exists := usage[key]
		if !exists || value == nil {
			continue
		}
		switch typed := value.(type) {
		case int:
			if typed < 0 {
				return 0, true, fmt.Errorf("%s is negative", key)
			}
			return int64(typed), true, nil
		case int64:
			if typed < 0 {
				return 0, true, fmt.Errorf("%s is negative", key)
			}
			return typed, true, nil
		case float64:
			if typed < 0 || math.IsNaN(typed) || math.IsInf(typed, 0) || math.Trunc(typed) != typed || typed > math.MaxInt64 {
				return 0, true, fmt.Errorf("%s is not a non-negative integer", key)
			}
			return int64(typed), true, nil
		case json.Number:
			parsed, err := typed.Int64()
			if err != nil || parsed < 0 {
				return 0, true, fmt.Errorf("%s is not a non-negative integer", key)
			}
			return parsed, true, nil
		default:
			return 0, true, fmt.Errorf("%s has unsupported type %T", key, value)
		}
	}
	return 0, false, nil
}

func cacheUsageCounts(usage map[string]any) (int64, int64, error) {
	readPaths := [][]string{
		{"cache_read_input_tokens"},
		{"prompt_tokens_details", "cached_tokens"},
		{"input_tokens_details", "cached_tokens"},
		{"cached_tokens"},
	}
	var read int64
	readFound := false
	for _, path := range readPaths {
		value, found := nestedUsageValue(usage, path)
		if !found || value == nil {
			continue
		}
		parsed, _, err := usageCount(map[string]any{"value": value}, "value")
		if err != nil {
			return 0, 0, fmt.Errorf("%s: %w", strings.Join(path, "."), err)
		}
		if readFound && parsed != read {
			return 0, 0, fmt.Errorf("conflicting cache-read token aliases")
		}
		read, readFound = parsed, true
	}
	write, _, err := usageCount(usage, "cache_creation_input_tokens")
	if err != nil {
		return 0, 0, err
	}
	return read, write, nil
}

func nestedUsageValue(usage map[string]any, path []string) (any, bool) {
	var current any = usage
	for _, key := range path {
		object, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = object[key]
		if !ok {
			return nil, false
		}
	}
	return current, true
}
