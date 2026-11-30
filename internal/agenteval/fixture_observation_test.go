package agenteval

import (
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

func TestFullFixtureObservationCountsEveryModelBoundaryAndUniqueToolCall(t *testing.T) {
	recordingModel, err := NewRecordingModel(&fixtureBaseModel{})
	if err != nil {
		t.Fatal(err)
	}
	generateRequest := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "plan this"}}, Purpose: "summary", IdempotencyKey: "run:plan", MaxOutputBytes: 4096}
	stepRequest := agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "execute"}}, ModelIdentity: recordingModel.ConversationModelIdentity(), ReasoningEffort: "high", IdempotencyKey: "run:step:1", MaxOutputBytes: 4096, MaxOutputTokens: 8192, MaxArgumentBytes: 4096, MaxToolCalls: 4}
	if _, err = recordingModel.GenerateConversation(t.Context(), generateRequest); err != nil {
		t.Fatal(err)
	}
	if _, err = recordingModel.StreamConversationStep(t.Context(), stepRequest, func(event agentsdk.ConversationModelEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	modelFixture, err := recordingModel.Fixture("complete-model")
	if err != nil {
		t.Fatal(err)
	}
	replayModel, err := NewReplayModel(modelFixture)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = replayModel.GenerateConversation(t.Context(), generateRequest); err != nil {
		t.Fatal(err)
	}
	if _, err = replayModel.StreamConversationStep(t.Context(), stepRequest, func(event agentsdk.ConversationModelEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}

	baseTools := &fixtureToolHost{}
	recordingTools, err := NewRecordingToolHost(baseTools)
	if err != nil {
		t.Fatal(err)
	}
	definition := mustToolDefinition(t, baseTools)
	request := testToolRequest(definition, "call-1")
	if _, err = recordingTools.AuthorizeConversationTool(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if _, err = recordingTools.InvokeConversationTool(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if _, err = recordingTools.ReconcileConversationTool(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	toolFixture, err := recordingTools.Fixture("complete-tools")
	if err != nil {
		t.Fatal(err)
	}
	replayTools, err := NewReplayToolHost(toolFixture)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = replayTools.ReconcileConversationTool(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if _, err = replayTools.InvokeConversationTool(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	if _, err = replayTools.AuthorizeConversationTool(t.Context(), request); err != nil {
		t.Fatal(err)
	}

	trajectory := testTrajectory()
	trajectory.Requests = trajectory.Requests[:1]
	trajectory.Responses = trajectory.Responses[:1]
	evidence, usage, err := FullFixtureObservation(trajectory, modelFixture, replayModel, &toolFixture, replayTools)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.FixtureKind != "full" || evidence.ObservedSteps != 1 || evidence.ExpectedModelCalls != 2 || evidence.ConsumedModelCalls != 2 || evidence.ExpectedToolCalls != 1 || evidence.ConsumedToolCalls != 1 || evidence.ExpectedToolInteractions != 3 || evidence.ConsumedToolInteractions != 3 || !validSHA256(evidence.ModelFixtureSHA256) || !validSHA256(evidence.ToolFixtureSHA256) {
		t.Fatalf("evidence=%+v", evidence)
	}
	if usage.ModelCalls != 2 || usage.ToolCalls != 1 || usage.InputTokens != 28 || usage.OutputTokens != 5 {
		t.Fatalf("usage=%+v", usage)
	}
}
