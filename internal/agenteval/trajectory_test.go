package agenteval

import (
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestModelFixtureObservationRequiresExactReadOnlyReplay(t *testing.T) {
	trajectory := testTrajectory()
	replay := agentsdk.ConversationTrajectoryReplay{
		Mode: agentsdk.ConversationReplayModelFixture, Source: trajectory.Source, TrajectorySHA256: trajectory.SHA256,
		ConsumedRequests: len(trajectory.Requests), RecordedResponses: append([]agentsdk.ConversationTrajectoryResponse(nil), trajectory.Responses...), RecordedTools: append([]agentsdk.ConversationTrajectoryTool(nil), trajectory.Tools...),
	}
	evidence, usage, err := ModelFixtureObservation(trajectory, replay, "fixture-v1")
	if err != nil {
		t.Fatal(err)
	}
	if evidence.FixtureKind != "trajectory" || evidence.ObservedSteps != 2 || evidence.ExpectedModelCalls != 2 || evidence.ConsumedModelCalls != 2 || evidence.ExpectedToolCalls != 1 || evidence.ConsumedToolCalls != 1 || evidence.ExpectedToolInteractions != 1 || evidence.ConsumedToolInteractions != 1 || evidence.ExternalProviderCalls != 0 || evidence.LocalModelCalls != 0 || usage.ModelCalls != 2 || usage.ToolCalls != 1 || usage.InputTokens != 17 || usage.OutputTokens != 6 || usage.CacheReadTokens != 7 || usage.CacheWriteTokens != 2 || usage.CostMicros != 4 {
		t.Fatalf("evidence=%+v usage=%+v", evidence, usage)
	}

	replay.RecordedResponses[1].SHA256 = strings.Repeat("b", 64)
	if _, _, err = ModelFixtureObservation(trajectory, replay, "fixture-v1"); err == nil || !strings.Contains(err.Error(), "response 1") {
		t.Fatalf("err=%v", err)
	}
}

func TestModelFixtureObservationRejectsEffectsAndPartialConsumption(t *testing.T) {
	trajectory := testTrajectory()
	replay := agentsdk.ConversationTrajectoryReplay{Mode: agentsdk.ConversationReplayModelFixture, Source: trajectory.Source, TrajectorySHA256: trajectory.SHA256, ConsumedRequests: 1, RecordedResponses: trajectory.Responses, RecordedTools: trajectory.Tools}
	if _, _, err := ModelFixtureObservation(trajectory, replay, "fixture-v1"); err == nil || !strings.Contains(err.Error(), "complete trajectory") {
		t.Fatalf("err=%v", err)
	}
	replay.ConsumedRequests = 2
	replay.EffectsExecuted = true
	if _, _, err := ModelFixtureObservation(trajectory, replay, "fixture-v1"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err=%v", err)
	}
}

func TestIsolatedEffectObservationUsesProductionTrajectoryUsage(t *testing.T) {
	trajectory := testTrajectory()
	run := testTrajectoryRun(trajectory)
	run.ModelAttempts = append([]agentsdk.ConversationModelAttempt{{Status: "retry_scheduled", ErrorCode: "provider_busy", Usage: map[string]any{"input_tokens": 3, "output_tokens": 0, "cost_micros": 2}}}, run.ModelAttempts...)
	source, err := ExternalProviderCallSource(validDigest(), 2)
	if err != nil {
		t.Fatal(err)
	}
	evidence, usage, err := IsolatedEffectObservation(trajectory, run, source)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.FixtureID != "" || evidence.ObservedSteps != 2 || evidence.ProviderCallMode != ProviderCallModeExternal || evidence.ProviderRecordSHA256 != validDigest() || evidence.ExternalProviderCalls != 2 || evidence.LocalModelCalls != 1 || evidence.LiveToolCalls != 1 || usage.ModelCalls != 3 || usage.InputTokens != 20 || usage.OutputTokens != 6 || usage.CacheReadTokens != 7 || usage.CacheWriteTokens != 2 || usage.CostMicros != 6 {
		t.Fatalf("evidence=%+v usage=%+v", evidence, usage)
	}
}

func TestIsolatedEffectObservationDistinguishesSimulatedProviderCalls(t *testing.T) {
	trajectory := testTrajectory()
	evidence, usage, err := IsolatedEffectObservation(trajectory, testTrajectoryRun(trajectory), SimulatedProviderCallSource())
	if err != nil {
		t.Fatal(err)
	}
	if evidence.ProviderCallMode != ProviderCallModeSimulated || evidence.ProviderRecordSHA256 != "" || evidence.ExternalProviderCalls != 0 || evidence.LocalModelCalls != usage.ModelCalls || usage.ModelCalls != 2 {
		t.Fatalf("evidence=%+v usage=%+v", evidence, usage)
	}
	if _, err = ExternalProviderCallSource("not-a-digest", 1); err == nil {
		t.Fatal("invalid external Provider record was accepted")
	}
}

func TestIsolatedEffectObservationPreservesTerminalFailedRequest(t *testing.T) {
	digest := validDigest()
	trajectory := agentsdk.ConversationTrajectory{
		Version: agentsdk.ConversationTrajectoryVersion, Mode: agentsdk.ConversationReplayDisplay,
		Source:    agentsdk.ConversationRunReference{ConversationID: "conversation-failed", RunID: "run-failed"},
		RunStatus: "failed", ErrorCode: "model_output_truncated", SHA256: digest,
		Requests: []agentsdk.ConversationTrajectoryRequest{{Index: 0, SHA256: digest}}, Responses: []agentsdk.ConversationTrajectoryResponse{}, Tools: []agentsdk.ConversationTrajectoryTool{},
	}
	run := agentsdk.ConversationRun{
		ID: trajectory.Source.RunID, ConversationID: trajectory.Source.ConversationID, Status: trajectory.RunStatus, ErrorCode: trajectory.ErrorCode,
		ModelAttempts: []agentsdk.ConversationModelAttempt{{Status: "failed", ErrorCode: trajectory.ErrorCode, Usage: map[string]any{"input_tokens": 41, "output_tokens": 8, "cost_micros": 17}}},
	}
	evidence, usage, err := IsolatedEffectObservation(trajectory, run, SimulatedProviderCallSource())
	if err != nil {
		t.Fatal(err)
	}
	if evidence.ObservedSteps != 0 || evidence.LocalModelCalls != 1 || usage.ModelCalls != 1 || usage.InputTokens != 41 || usage.OutputTokens != 8 || usage.CostMicros != 17 {
		t.Fatalf("evidence=%+v usage=%+v", evidence, usage)
	}
	if _, _, err = ModelFixtureObservation(trajectory, agentsdk.ConversationTrajectoryReplay{}, "failed-fixture"); err == nil || !strings.Contains(err.Error(), "completed trajectory") {
		t.Fatalf("failed trajectory was accepted as a replay fixture: %v", err)
	}
	run.ErrorCode = "provider_failed"
	if _, _, err = IsolatedEffectObservation(trajectory, run, SimulatedProviderCallSource()); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched failure code was accepted: %v", err)
	}
}

func TestTrajectoryUsageRejectsFractionalOrNegativeProviderUsage(t *testing.T) {
	trajectory := testTrajectory()
	trajectory.Responses[0].Usage["input_tokens"] = 1.5
	if _, _, err := IsolatedEffectObservation(trajectory, testTrajectoryRun(trajectory), SimulatedProviderCallSource()); err == nil || !strings.Contains(err.Error(), "non-negative integer") {
		t.Fatalf("err=%v", err)
	}
	trajectory = testTrajectory()
	trajectory.Responses[0].Usage["input_tokens"] = -1
	if _, _, err := IsolatedEffectObservation(trajectory, testTrajectoryRun(trajectory), SimulatedProviderCallSource()); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Fatalf("err=%v", err)
	}
}

func TestTrajectoryUsageRejectsConflictingProviderCacheAliases(t *testing.T) {
	trajectory := testTrajectory()
	trajectory.Responses[0].Usage["cache_read_input_tokens"] = 5
	if _, _, err := IsolatedEffectObservation(trajectory, testTrajectoryRun(trajectory), SimulatedProviderCallSource()); err == nil || !strings.Contains(err.Error(), "conflicting cache-read token aliases") {
		t.Fatalf("err=%v", err)
	}
}

func TestIsolatedEffectObservationRejectsRunUsageThatDoesNotMatchTrajectory(t *testing.T) {
	trajectory := testTrajectory()
	run := testTrajectoryRun(trajectory)
	run.ModelAttempts[0].Usage["input_tokens"] = 99
	if _, _, err := IsolatedEffectObservation(trajectory, run, SimulatedProviderCallSource()); err == nil || !strings.Contains(err.Error(), "do not match") {
		t.Fatalf("err=%v", err)
	}
}

func testTrajectory() agentsdk.ConversationTrajectory {
	digest := validDigest()
	return agentsdk.ConversationTrajectory{
		Version: agentsdk.ConversationTrajectoryVersion, Mode: agentsdk.ConversationReplayDisplay,
		Source: agentsdk.ConversationRunReference{ConversationID: "conversation-1", RunID: "run-1"}, RunStatus: "completed", SHA256: digest,
		Requests: []agentsdk.ConversationTrajectoryRequest{{Index: 0, SHA256: digest}, {Index: 1, SHA256: digest}},
		Responses: []agentsdk.ConversationTrajectoryResponse{
			{RequestIndex: 0, Usage: map[string]any{"input_tokens": float64(10), "output_tokens": float64(4), "cost_micros": float64(3), "prompt_tokens_details": map[string]any{"cached_tokens": float64(4)}}, SHA256: digest},
			{RequestIndex: 1, Usage: map[string]any{"prompt_tokens": 7, "completion_tokens": 2, "cost_micros": 1, "cache_read_input_tokens": 3, "cache_creation_input_tokens": 2}, SHA256: digest},
		},
		Tools: []agentsdk.ConversationTrajectoryTool{{Call: agentsdk.ConversationToolCall{ID: "call-1"}, Definition: agentsdk.ConversationTrajectoryToolDefinition{SHA256: digest}, SHA256: digest}},
	}
}

func testTrajectoryRun(trajectory agentsdk.ConversationTrajectory) agentsdk.ConversationRun {
	return agentsdk.ConversationRun{
		ID: trajectory.Source.RunID, ConversationID: trajectory.Source.ConversationID, Status: trajectory.RunStatus, ErrorCode: trajectory.ErrorCode,
		ModelAttempts: []agentsdk.ConversationModelAttempt{
			{Status: "completed", Usage: map[string]any{"input_tokens": float64(10), "output_tokens": float64(4), "cost_micros": float64(3), "prompt_tokens_details": map[string]any{"cached_tokens": float64(4)}}},
			{Status: "completed", Usage: map[string]any{"prompt_tokens": 7, "completion_tokens": 2, "cost_micros": 1, "cache_read_input_tokens": 3, "cache_creation_input_tokens": 2}},
		},
	}
}
