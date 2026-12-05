package agenteval

import (
	"fmt"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

// FullFixtureObservation proves that a complete model/tool script was consumed
// by a real conversation loop. Unlike the public trajectory-only replay, the
// model script includes planning, summary, memory and failed attempts. Tool
// interactions include catalog and authorization checks, while ToolCalls counts
// unique model-issued call IDs so reconciliation does not look like a repeated
// business request.
func FullFixtureObservation(trajectory agentsdk.ConversationTrajectory, modelFixture ModelFixture, replayModel *ReplayModel, toolFixture *ToolFixture, replayTools *ReplayToolHost) (ExecutionEvidence, Usage, error) {
	if err := validateTrajectory(trajectory); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if replayModel == nil {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("full fixture replay model is required")
	}
	if err := validateModelFixture(modelFixture); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if replayModel.fixture.SHA256 != modelFixture.SHA256 {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("replay model uses a different fixture")
	}
	if err := replayModel.AssertConsumed(); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	stepResults := 0
	for _, call := range modelFixture.Calls {
		if call.StepResult != nil {
			stepResults++
		}
	}
	if stepResults != len(trajectory.Responses) {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("model fixture has %d completed execution steps, trajectory has %d", stepResults, len(trajectory.Responses))
	}
	for index, request := range trajectory.Requests {
		if request.Model.Provider != "" && request.Model != modelFixture.Identity {
			return ExecutionEvidence{}, Usage{}, fmt.Errorf("trajectory request %d used a different model identity", index)
		}
	}
	usage, err := modelFixtureUsage(modelFixture)
	if err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	evidence := ExecutionEvidence{
		TrajectorySHA256: trajectory.SHA256, ObservedSteps: stepResults, FixtureKind: "full", FixtureID: modelFixture.ID,
		ModelFixtureSHA256: modelFixture.SHA256, ExpectedModelCalls: len(modelFixture.Calls), ConsumedModelCalls: len(modelFixture.Calls),
	}
	if toolFixture == nil && replayTools == nil {
		return evidence, usage, nil
	}
	if toolFixture == nil || replayTools == nil {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("full tool fixture and replay host must be supplied together")
	}
	if err = validateToolFixture(*toolFixture); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	if replayTools.fixture.SHA256 != toolFixture.SHA256 {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("replay tool host uses a different fixture")
	}
	if err = replayTools.AssertConsumed(); err != nil {
		return ExecutionEvidence{}, Usage{}, err
	}
	toolCalls := toolFixtureCallCount(*toolFixture)
	trajectoryTools := observeTrajectoryTools(trajectory.Tools)
	if toolCalls != trajectoryTools.executions {
		return ExecutionEvidence{}, Usage{}, fmt.Errorf("tool fixture has %d executions, trajectory has %d", toolCalls, trajectoryTools.executions)
	}
	usage.ToolCalls = toolCalls
	evidence.FixtureID += "+" + toolFixture.ID
	evidence.ToolFixtureSHA256 = toolFixture.SHA256
	evidence.ExpectedToolCalls, evidence.ConsumedToolCalls = toolCalls, toolCalls
	evidence.ExpectedToolInteractions, evidence.ConsumedToolInteractions = len(toolFixture.Calls), len(toolFixture.Calls)
	return evidence, usage, nil
}

func modelFixtureUsage(fixture ModelFixture) (Usage, error) {
	usage := Usage{ModelCalls: len(fixture.Calls)}
	for index, call := range fixture.Calls {
		var raw map[string]any
		success := call.Failure == nil
		switch {
		case call.GenerateResult != nil:
			raw = call.GenerateResult.Usage
		case call.StepResult != nil:
			raw = call.StepResult.Usage
		case call.Failure != nil:
			raw = call.Failure.Usage
		}
		input, inputFound, err := usageCount(raw, "input_tokens", "prompt_tokens")
		if err != nil {
			return Usage{}, fmt.Errorf("model fixture call %d input usage: %w", index, err)
		}
		output, outputFound, err := usageCount(raw, "output_tokens", "completion_tokens")
		if err != nil {
			return Usage{}, fmt.Errorf("model fixture call %d output usage: %w", index, err)
		}
		if success && (!inputFound || !outputFound) {
			return Usage{}, fmt.Errorf("model fixture call %d successful usage is incomplete", index)
		}
		cost, _, err := usageCount(raw, "cost_micros")
		if err != nil {
			return Usage{}, fmt.Errorf("model fixture call %d cost usage: %w", index, err)
		}
		cacheRead, cacheWrite, err := cacheUsageCounts(raw)
		if err != nil {
			return Usage{}, fmt.Errorf("model fixture call %d cache usage: %w", index, err)
		}
		usage.InputTokens += input
		usage.OutputTokens += output
		usage.CacheReadTokens += cacheRead
		usage.CacheWriteTokens += cacheWrite
		usage.CostMicros += cost
	}
	return usage, nil
}

func toolFixtureCallCount(fixture ToolFixture) int {
	calls := map[string]bool{}
	for _, call := range fixture.Calls {
		if call.Operation == fixtureToolInvoke || call.Operation == fixtureToolReconcile {
			calls[call.ToolCallID] = true
		}
	}
	return len(calls)
}
