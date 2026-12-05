package agenteval

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	harnessports "github.com/domainry/domainry-agent/internal/harness/ports"
)

type fixtureBaseModel struct {
	failStep bool
}

func (*fixtureBaseModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "fixture", Protocol: "responses", Model: "frontier", Fingerprint: "frontier-v1"}
}

func (*fixtureBaseModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 128000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{"high"}}
}

func (*fixtureBaseModel) ConversationModelDefaultReasoningEffort() string { return "high" }
func (*fixtureBaseModel) ConversationModelMaxOutputTokens() int           { return 8192 }

func (*fixtureBaseModel) ConversationStepInputBytes(request agentsdk.ConversationStepRequest) (int, error) {
	raw, err := json.Marshal(request)
	return len(raw), err
}

func (*fixtureBaseModel) EstimateConversationInputTokens(request agentsdk.ConversationModelRequest) (harnessports.TokenEstimate, error) {
	return fixtureModelTokenEstimate(request)
}

func (*fixtureBaseModel) EstimateConversationStepInputTokens(request agentsdk.ConversationStepRequest) (harnessports.TokenEstimate, error) {
	return fixtureModelTokenEstimate(request)
}

func fixtureModelTokenEstimate(request any) (harnessports.TokenEstimate, error) {
	raw, err := json.Marshal(request)
	if err != nil {
		return harnessports.TokenEstimate{}, err
	}
	return harnessports.NewTokenEstimate(len(raw), len(raw), false)
}

func (*fixtureBaseModel) GenerateConversation(_ context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{Content: `{"label":"plan"}`, Model: "frontier", Usage: map[string]any{"input_tokens": 11, "output_tokens": 3}}, nil
}

func (model *fixtureBaseModel) StreamConversationStep(_ context.Context, _ agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "done"}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	if model.failStep {
		return agentsdk.ConversationStepResult{}, &fixtureRetryError{}
	}
	return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "done"}, FinishReason: "stop", Model: "frontier", Usage: map[string]any{"input_tokens": 17, "output_tokens": 2}}, nil
}

type fixtureRetryError struct{}

func (*fixtureRetryError) Error() string { return "temporary failure" }
func (*fixtureRetryError) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return agentsdk.ConversationModelFailureDetails{Retryable: true, RetryAfter: 25 * time.Millisecond, ErrorCode: "provider_busy", Usage: map[string]any{"input_tokens": 5, "output_tokens": 0}}
}

type concurrentFixtureBaseModel struct {
	*fixtureBaseModel
	started chan string
	release <-chan struct{}
}

func (model *concurrentFixtureBaseModel) GenerateConversation(ctx context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	select {
	case model.started <- request.IdempotencyKey:
	case <-ctx.Done():
		return agentsdk.ConversationModelResult{}, ctx.Err()
	}
	select {
	case <-model.release:
	case <-ctx.Done():
		return agentsdk.ConversationModelResult{}, ctx.Err()
	}
	return agentsdk.ConversationModelResult{Content: request.IdempotencyKey, Model: "frontier"}, nil
}

func TestModelFixtureRecordsAndReplaysConcurrentCallsWithoutArrivalOrder(t *testing.T) {
	release := make(chan struct{})
	base := &concurrentFixtureBaseModel{fixtureBaseModel: &fixtureBaseModel{}, started: make(chan string, 2), release: release}
	recorder, err := NewRecordingModel(base)
	if err != nil {
		t.Fatal(err)
	}
	memory := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "memory"}}, Purpose: "summary", IdempotencyKey: "summary:memory", MaxOutputBytes: 4096}
	state := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "state"}}, Purpose: "summary", IdempotencyKey: "summary:state", MaxOutputBytes: 4096}
	var wait sync.WaitGroup
	callErrors := make(chan error, 2)
	for _, request := range []agentsdk.ConversationModelRequest{memory, state} {
		request := request
		wait.Add(1)
		go func() {
			defer wait.Done()
			_, callErr := recorder.GenerateConversation(t.Context(), request)
			callErrors <- callErr
		}()
	}
	started := map[string]bool{}
	for len(started) < 2 {
		select {
		case key := <-base.started:
			started[key] = true
		case <-time.After(time.Second):
			t.Fatalf("recording model serialized concurrent calls: %v", started)
		}
	}
	close(release)
	wait.Wait()
	close(callErrors)
	for callErr := range callErrors {
		if callErr != nil {
			t.Fatal(callErr)
		}
	}
	final := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "final"}}, Purpose: "summary", IdempotencyKey: "summary:final", MaxOutputBytes: 4096}
	if _, err = recorder.GenerateConversation(t.Context(), final); err != nil {
		t.Fatal(err)
	}
	fixture, err := recorder.Fixture("concurrent-model-calls")
	if err != nil {
		t.Fatal(err)
	}
	if fixture.Version != ModelFixtureVersion || len(fixture.Calls) != 3 || fixture.Calls[0].ConcurrencyGroup != 1 || fixture.Calls[1].ConcurrencyGroup != 1 || fixture.Calls[2].ConcurrencyGroup != 2 {
		t.Fatalf("fixture concurrency groups=%+v", fixture.Calls)
	}
	replay, err := NewReplayModel(fixture)
	if err != nil {
		t.Fatal(err)
	}
	// Calls inside one overlap group are identified by their request digest, not
	// by a scheduler-dependent slice position.
	for _, request := range []agentsdk.ConversationModelRequest{state, memory, final} {
		result, replayErr := replay.GenerateConversation(t.Context(), request)
		if replayErr != nil || result.Content != request.IdempotencyKey {
			t.Fatalf("replay request=%s result=%+v err=%v", request.IdempotencyKey, result, replayErr)
		}
	}
	if err = replay.AssertConsumed(); err != nil {
		t.Fatal(err)
	}
}

func TestRecordingModelReplaysAllModelBoundariesAndExactSizing(t *testing.T) {
	recorder, err := NewRecordingModel(&fixtureBaseModel{})
	if err != nil {
		t.Fatal(err)
	}
	generateRequest := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "plan this"}}, Purpose: "summary", IdempotencyKey: "run:plan", MaxOutputBytes: 4096}
	stepRequest := agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "execute"}}, ModelIdentity: recorder.ConversationModelIdentity(), ReasoningEffort: "high", IdempotencyKey: "run:step:1", MaxOutputBytes: 4096, MaxOutputTokens: 8192, MaxArgumentBytes: 4096, MaxToolCalls: 4}

	wantSize, err := recorder.ConversationStepInputBytes(stepRequest)
	if err != nil || wantSize < 1 {
		t.Fatalf("size=%d err=%v", wantSize, err)
	}
	wantGenerate, err := recorder.GenerateConversation(t.Context(), generateRequest)
	if err != nil {
		t.Fatal(err)
	}
	var wantEvents []agentsdk.ConversationModelEvent
	wantStep, err := recorder.StreamConversationStep(t.Context(), stepRequest, func(event agentsdk.ConversationModelEvent) error {
		wantEvents = append(wantEvents, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := recorder.Fixture("fixture-complete-run")
	if err != nil {
		t.Fatal(err)
	}
	if !validSHA256(fixture.SHA256) || len(fixture.Calls) != 2 || len(fixture.Sizes) != 1 || fixture.MaxOutputTokens != 8192 {
		t.Fatalf("fixture=%+v", fixture)
	}

	replay, err := NewReplayModel(fixture)
	if err != nil {
		t.Fatal(err)
	}
	gotSize, err := replay.ConversationStepInputBytes(stepRequest)
	if err != nil || gotSize != wantSize {
		t.Fatalf("size=%d want=%d err=%v", gotSize, wantSize, err)
	}
	gotGenerate, err := replay.GenerateConversation(t.Context(), generateRequest)
	if err != nil || gotGenerate.Content != wantGenerate.Content {
		t.Fatalf("generate=%+v err=%v", gotGenerate, err)
	}
	var gotEvents []agentsdk.ConversationModelEvent
	gotStep, err := replay.StreamConversationStep(t.Context(), stepRequest, func(event agentsdk.ConversationModelEvent) error {
		gotEvents = append(gotEvents, event)
		return nil
	})
	if err != nil || gotStep.Message.Content != wantStep.Message.Content || len(gotEvents) != len(wantEvents) || gotEvents[0] != wantEvents[0] {
		t.Fatalf("step=%+v events=%+v err=%v", gotStep, gotEvents, err)
	}
	if err = replay.AssertConsumed(); err != nil {
		t.Fatal(err)
	}
}

func TestReplayModelRejectsRequestDriftAndUnknownSizing(t *testing.T) {
	recorder, err := NewRecordingModel(&fixtureBaseModel{})
	if err != nil {
		t.Fatal(err)
	}
	request := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "original"}}, Purpose: "summary", IdempotencyKey: "plan", MaxOutputBytes: 4096}
	if _, err = recorder.GenerateConversation(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	fixture, err := recorder.Fixture("fixture-request-drift")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := NewReplayModel(fixture)
	if err != nil {
		t.Fatal(err)
	}
	request.Messages[0].Content = "changed"
	if _, err = replay.GenerateConversation(t.Context(), request); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err=%v", err)
	}
	if _, err = replay.ConversationStepInputBytes(agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "unknown"}}}); err == nil || !strings.Contains(err.Error(), "no recorded token estimate") {
		t.Fatalf("err=%v", err)
	}
}

func TestRecordingModelReplaysRetryableFailureAndPartialEvents(t *testing.T) {
	recorder, err := NewRecordingModel(&fixtureBaseModel{failStep: true})
	if err != nil {
		t.Fatal(err)
	}
	request := agentsdk.ConversationStepRequest{Messages: []agentsdk.ConversationStepMessage{{Role: "user", Content: "execute"}}, ModelIdentity: recorder.ConversationModelIdentity(), ReasoningEffort: "high", IdempotencyKey: "run:step:1", MaxOutputBytes: 4096, MaxOutputTokens: 8192, MaxArgumentBytes: 4096, MaxToolCalls: 4}
	var recordedEvents []agentsdk.ConversationModelEvent
	_, err = recorder.StreamConversationStep(t.Context(), request, func(event agentsdk.ConversationModelEvent) error {
		recordedEvents = append(recordedEvents, event)
		return nil
	})
	if err == nil {
		t.Fatal("expected recorded failure")
	}
	fixture, err := recorder.Fixture("fixture-retry")
	if err != nil {
		t.Fatal(err)
	}
	replay, err := NewReplayModel(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var replayedEvents []agentsdk.ConversationModelEvent
	_, err = replay.StreamConversationStep(t.Context(), request, func(event agentsdk.ConversationModelEvent) error {
		replayedEvents = append(replayedEvents, event)
		return nil
	})
	var failure agentsdk.ConversationModelFailureProvider
	if !errors.As(err, &failure) {
		t.Fatalf("err=%v", err)
	}
	details := failure.ConversationModelFailureDetails()
	if details.ErrorCode != "provider_busy" || !details.Retryable || details.RetryAfter != 25*time.Millisecond || len(recordedEvents) != 1 || len(replayedEvents) != 1 || replayedEvents[0] != recordedEvents[0] {
		t.Fatalf("details=%+v recorded=%+v replayed=%+v", details, recordedEvents, replayedEvents)
	}
	if err = replay.AssertConsumed(); err != nil {
		t.Fatal(err)
	}
}

func TestReplayModelRejectsTamperedFixture(t *testing.T) {
	recorder, err := NewRecordingModel(&fixtureBaseModel{})
	if err != nil {
		t.Fatal(err)
	}
	request := agentsdk.ConversationModelRequest{Messages: []agentsdk.ConversationModelMessage{{Role: "user", Content: "plan"}}, Purpose: "summary", IdempotencyKey: "plan", MaxOutputBytes: 4096}
	if _, err = recorder.GenerateConversation(t.Context(), request); err != nil {
		t.Fatal(err)
	}
	fixture, err := recorder.Fixture("fixture-tamper")
	if err != nil {
		t.Fatal(err)
	}
	fixture.Calls[0].GenerateResult.Content = "tampered"
	if _, err = NewReplayModel(fixture); err == nil || !strings.Contains(err.Error(), "hash is invalid") {
		t.Fatalf("err=%v", err)
	}
}
