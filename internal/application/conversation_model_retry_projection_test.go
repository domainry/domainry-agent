package application

import (
	"strings"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/harness"
)

func modelRetryProjectionState(t *testing.T, errorCode string) harness.State {
	t.Helper()
	kernel := harness.NewStateMachineKernel()
	state, err := harness.NewState("model-retry-projection")
	if err != nil {
		t.Fatal(err)
	}
	advance := func(signal harness.Signal) {
		t.Helper()
		decision, advanceErr := kernel.Advance(state, signal)
		if advanceErr != nil {
			t.Fatal(advanceErr)
		}
		state = decision.Transition.After
	}
	advance(harness.StartSignal{Sequence: 1, OccurredAt: 1})
	operation, err := harness.NewEffectOperation(harness.EffectOperationSpec{Scope: "conversation.model", Kind: "execution", RunAttempt: 1, Step: 0, Attempt: 1})
	if err != nil {
		t.Fatal(err)
	}
	input, err := harness.FreezeInputSnapshot("test.model-request", 1, map[string]any{"attempt": 1})
	if err != nil {
		t.Fatal(err)
	}
	request := harness.EffectRequest{
		ID: "model-attempt-1", IdempotencyKey: "model-retry-projection:1", Kind: harness.EffectKindModel,
		HandlerKey: "model", HandlerVersion: "1", Operation: &operation, Input: input,
	}
	advance(harness.DispatchSignal{Sequence: 2, OccurredAt: 2, Requests: []harness.EffectRequest{request}})
	advance(harness.EffectStartedSignal{Sequence: 3, OccurredAt: 3, EffectID: request.ID})
	failureResult, err := harness.FreezeInputSnapshot("enterprise.conversation.model-failure", 1, map[string]any{
		"error_code": errorCode, "retryable": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	receipt, err := harness.NewEffectReceipt(harness.EffectReceiptSpec{Result: failureResult})
	if err != nil {
		t.Fatal(err)
	}
	failure, err := harness.NewEffectFailure(harness.FailureClassRetryable, "provider_failed")
	if err != nil {
		t.Fatal(err)
	}
	advance(harness.EffectSettledSignal{Sequence: 4, OccurredAt: 4, EffectID: request.ID, Outcome: harness.EffectOutcomeFailed, Receipt: &receipt, Failure: &failure})
	return state
}

func TestConversationModelRetryProjectionAddsBoundedProviderOnlyCorrection(t *testing.T) {
	input := agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{
			{Role: "system", Content: "frozen policy"},
			{Role: "user", Content: "publish the report", ContextSourceKey: "principal"},
		},
		Tools:           []agentsdk.ConversationToolDefinition{{Key: "publish_report"}},
		RequireToolCall: true,
		Context: &agentsdk.ConversationContextManifest{Version: 1, Sources: []agentsdk.ConversationContextSourceReference{{
			Key: "principal", MessageIndex: 1,
		}}},
		ContextWindow: &agentsdk.ConversationContextWindow{LimitBytes: 4096, InputBytes: 100},
		Compaction:    &agentsdk.ConversationContextCompaction{Version: 1, BeforeBytes: 200, AfterBytes: 100},
	}
	updateConversationContextHashes(&input)
	originalStable, originalDynamic := input.Context.StablePrefixHash, input.Context.DynamicHash

	projected, corrected, err := (conversationModelRetryProjection{
		correctionOrdinal: 1,
		errorCode:         "provider_tool_name_invalid",
		toolKey:           "publish_report",
	}).Apply(input)
	if err != nil {
		t.Fatal(err)
	}
	if !corrected || len(projected.Messages) != len(input.Messages)+1 || len(input.Messages) != 2 {
		t.Fatalf("retry correction did not preserve the frozen input: corrected=%t projected=%d original=%d", corrected, len(projected.Messages), len(input.Messages))
	}
	correction := projected.Messages[1]
	if correction.Role != "system" || !strings.Contains(correction.Content, "attempt 1") || !strings.Contains(correction.Content, "provider_tool_name_invalid") || !strings.Contains(correction.Content, "publish_report") {
		t.Fatalf("retry correction omitted the stable failure or exact Tool identity: %+v", correction)
	}
	if projected.Messages[2].ContextSourceKey != "principal" || projected.Context.Sources[0].MessageIndex != 2 || input.Context.Sources[0].MessageIndex != 1 {
		t.Fatalf("retry correction did not preserve Context source coordinates: projected=%+v original=%+v", projected.Context.Sources, input.Context.Sources)
	}
	if projected.Context == input.Context || input.Context.StablePrefixHash != originalStable || input.Context.DynamicHash != originalDynamic {
		t.Fatal("retry correction mutated the frozen Context manifest")
	}
	projected.ContextWindow.InputBytes++
	projected.Compaction.AfterBytes++
	if input.ContextWindow.InputBytes != 100 || input.Compaction.AfterBytes != 100 {
		t.Fatal("retry correction aliased the frozen Context sizing metadata")
	}
	if projected.Context.StablePrefixHash == originalStable || projected.Context.DynamicHash != originalDynamic {
		t.Fatal("retry correction did not rebind the host control prefix while preserving dynamic Context")
	}
}

func TestConversationModelRetryProjectionUsesSettledFailureReceipt(t *testing.T) {
	input := agentsdk.ConversationStepRequest{
		Messages:        []agentsdk.ConversationStepMessage{{Role: "user", Content: "publish"}},
		Tools:           []agentsdk.ConversationToolDefinition{{Key: "publish_report"}},
		RequireToolCall: true,
	}
	projection, err := newConversationModelRetryProjection(modelRetryProjectionState(t, "provider_tool_name_invalid"), agentsdk.ConversationModelAttempt{
		RunAttempt: 1, Step: 0, Number: 2,
	}, input)
	if err != nil {
		t.Fatal(err)
	}
	if projection.correctionOrdinal != 1 {
		t.Fatalf("first retry correction ordinal=%d", projection.correctionOrdinal)
	}
	projected, corrected, err := projection.Apply(input)
	if err != nil || !corrected || len(projected.Messages) != 2 || !strings.Contains(projected.Messages[0].Content, "provider_tool_name_invalid") {
		t.Fatalf("settled failure receipt did not produce a protocol correction: corrected=%t input=%+v err=%v", corrected, projected, err)
	}
}

func TestConversationModelRetryProjectionOnlyCorrectsRequiredToolProtocolFailures(t *testing.T) {
	protocolCodes := []string{
		"provider_protocol_invalid", "provider_tool_finish_invalid", "provider_tool_call_count_invalid",
		"provider_tool_name_invalid", "provider_tool_mixed_content", "provider_tool_call_shape_invalid",
		"provider_tool_arguments_invalid", "provider_tool_required_ignored", "provider_stream_tool_identity_invalid",
	}
	for _, code := range protocolCodes {
		if !conversationModelProtocolRetryError(code) {
			t.Fatalf("protocol failure %q was not classified for correction", code)
		}
	}
	for _, code := range []string{"provider_busy", "provider_timeout", "provider_network", "model_output_truncated", ""} {
		if conversationModelProtocolRetryError(code) {
			t.Fatalf("transport or terminal failure %q was incorrectly classified for prompt correction", code)
		}
	}

	input := agentsdk.ConversationStepRequest{
		Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "publish"}},
		Tools:    []agentsdk.ConversationToolDefinition{{Key: "publish_report"}},
	}
	required := input
	required.RequireToolCall = true
	if _, corrected, err := (conversationModelRetryProjection{errorCode: "provider_tool_name_invalid", toolKey: "publish_report"}).Apply(required); err == nil || corrected || !strings.Contains(err.Error(), "correction identity") {
		t.Fatalf("invalid correction identity was not rejected precisely: corrected=%t err=%v", corrected, err)
	}
	if _, corrected, err := (conversationModelRetryProjection{correctionOrdinal: 1, errorCode: "provider_tool_name_invalid", toolKey: "publish_report"}).Apply(input); err == nil || corrected {
		t.Fatalf("optional Tool request accepted a required-Tool correction: corrected=%t err=%v", corrected, err)
	}
}

func TestConversationModelRetryProjectionEscalatesRepeatedCorrection(t *testing.T) {
	input := agentsdk.ConversationStepRequest{
		Messages:        []agentsdk.ConversationStepMessage{{Role: "user", Content: "publish"}},
		Tools:           []agentsdk.ConversationToolDefinition{{Key: "publish_report"}},
		RequireToolCall: true,
		Context:         &agentsdk.ConversationContextManifest{Version: 1},
	}
	updateConversationContextHashes(&input)
	first, corrected, err := (conversationModelRetryProjection{
		correctionOrdinal: 1, errorCode: "provider_tool_finish_invalid", toolKey: "publish_report",
	}).Apply(input)
	if err != nil || !corrected {
		t.Fatalf("first correction: corrected=%t err=%v", corrected, err)
	}
	second, corrected, err := (conversationModelRetryProjection{
		correctionOrdinal: 2, errorCode: "provider_tool_finish_invalid", toolKey: "publish_report",
	}).Apply(input)
	if err != nil || !corrected {
		t.Fatalf("second correction: corrected=%t err=%v", corrected, err)
	}
	if first.Messages[0].Content == second.Messages[0].Content || !strings.Contains(first.Messages[0].Content, "attempt 1") || !strings.Contains(second.Messages[0].Content, "attempt 2") {
		t.Fatalf("repeated corrections were not ordinally distinct: first=%q second=%q", first.Messages[0].Content, second.Messages[0].Content)
	}
	if first.Context.StablePrefixHash == second.Context.StablePrefixHash || input.Messages[0].Role != "user" {
		t.Fatal("ordinal correction did not rebind the Provider-visible Context without mutating the frozen input")
	}
}
