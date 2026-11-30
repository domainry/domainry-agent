package agenteval

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// ModelFixtureObservation converts the production trajectory replay contract
// into evaluation evidence. It deliberately accepts no live-call counters: a
// recorded fixture that reaches a provider or a tool is invalid by definition.
func ModelFixtureObservation(trajectory agentsdk.ConversationTrajectory, replay agentsdk.ConversationTrajectoryReplay, fixtureID string) (ExecutionEvidence, Usage, error) {
	if err := validateTrajectory(trajectory); err != nil {
		return ExecutionEvidence{}, Usage{}, err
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
	usage, err := trajectoryUsage(trajectory)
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
		ExpectedToolCalls:        len(trajectory.Tools),
		ConsumedToolCalls:        len(replay.RecordedTools),
		ExpectedToolInteractions: len(trajectory.Tools),
		ConsumedToolInteractions: len(replay.RecordedTools),
	}, usage, nil
}

// IsolatedEffectObservation converts a live production trajectory into the
// metrics used by the evaluation scorer. Side-effect receipts remain explicit
// Case/Run evidence because the generic trajectory contract cannot decide which
// business effects a scenario expected or prohibited.
func IsolatedEffectObservation(trajectory agentsdk.ConversationTrajectory, run agentsdk.ConversationRun) (ExecutionEvidence, Usage, error) {
	if err := validateTrajectory(trajectory); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if run.ID != trajectory.Source.RunID || run.ConversationID != trajectory.Source.ConversationID || len(run.ModelAttempts) == 0 {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("conversation run does not match the isolated trajectory")
	}
	trajectoryUsage, err := trajectoryUsage(trajectory)
	if err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	usage, successful, err := modelAttemptUsage(run.ModelAttempts)
	if err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if successful.ModelCalls != trajectoryUsage.ModelCalls || successful.InputTokens != trajectoryUsage.InputTokens || successful.OutputTokens != trajectoryUsage.OutputTokens || successful.CostMicros != trajectoryUsage.CostMicros {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("durable model attempts do not match the isolated trajectory")
	}
	usage.ToolCalls = trajectoryUsage.ToolCalls
	return ExecutionEvidence{TrajectorySHA256: trajectory.SHA256, ObservedSteps: len(trajectory.Responses), LiveProviderCalls: usage.ModelCalls, LiveToolCalls: usage.ToolCalls}, usage, nil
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
		all.InputTokens += input
		all.OutputTokens += output
		all.CostMicros += cost
		if attempt.Status == "completed" {
			successful.ModelCalls++
			successful.InputTokens += input
			successful.OutputTokens += output
			successful.CostMicros += cost
		}
	}
	return all, successful, nil
}

func validateTrajectory(trajectory agentsdk.ConversationTrajectory) error {
	if trajectory.Version != agentsdk.ConversationTrajectoryVersion || !validSHA256(trajectory.SHA256) || strings.TrimSpace(trajectory.Source.ConversationID) == "" || strings.TrimSpace(trajectory.Source.RunID) == "" || trajectory.RunStatus == "" || len(trajectory.Requests) == 0 || len(trajectory.Requests) != len(trajectory.Responses) {
		return fmt.Errorf("conversation trajectory is incomplete")
	}
	for index, request := range trajectory.Requests {
		if request.Index != index || request.SHA256 == "" || !validSHA256(request.SHA256) {
			return fmt.Errorf("conversation trajectory request %d is invalid", index)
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

func trajectoryUsage(trajectory agentsdk.ConversationTrajectory) (Usage, error) {
	out := Usage{ModelCalls: len(trajectory.Responses), ToolCalls: len(trajectory.Tools)}
	for index, response := range trajectory.Responses {
		input, found, err := usageCount(response.Usage, "input_tokens", "prompt_tokens")
		if err != nil {
			return Usage{}, fmt.Errorf("trajectory response %d input usage: %w", index, err)
		}
		if !found {
			return Usage{}, fmt.Errorf("trajectory response %d input usage is missing", index)
		}
		output, found, err := usageCount(response.Usage, "output_tokens", "completion_tokens")
		if err != nil {
			return Usage{}, fmt.Errorf("trajectory response %d output usage: %w", index, err)
		}
		if !found {
			return Usage{}, fmt.Errorf("trajectory response %d output usage is missing", index)
		}
		cost, _, err := usageCount(response.Usage, "cost_micros")
		if err != nil {
			return Usage{}, fmt.Errorf("trajectory response %d cost usage: %w", index, err)
		}
		out.InputTokens += input
		out.OutputTokens += output
		out.CostMicros += cost
	}
	return out, nil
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
