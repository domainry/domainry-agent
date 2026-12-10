package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	application "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
	toolsdk "github.com/domainry/domainry-tools-sdk"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type allowSourceAuthorizationBatch struct{}

func registeredConversationToolDefinitions(t *testing.T, host agentsdk.ConversationToolHost) []agentsdk.ConversationToolDefinition {
	t.Helper()
	definitions, err := host.ConversationTools(t.Context(), conversationAuthority())
	if err != nil {
		t.Fatalf("read startup Conversation Tool registrations: %v", err)
	}
	return definitions
}

func (allowSourceAuthorizationBatch) AuthorizeConversationSourceRecords(_ context.Context, ids []string, requests []agentsdk.ConversationToolRequest, results []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	available := make([]bool, len(ids))
	authorizations := make([]agentsdk.ConversationToolAuthorization, len(ids))
	itemErrors := make([]error, len(ids))
	for index := range ids {
		available[index] = true
		authorizations[index].Granted = true
	}
	return append([]string(nil), ids...), available, authorizations, itemErrors, nil
}

type executionModel struct {
	mu    sync.Mutex
	calls int
	step  func(int, agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error)
}

type retryableExecutionError struct {
	details agentsdk.ConversationModelFailureDetails
}

func (e *retryableExecutionError) Error() string { return "temporary model failure" }
func (e *retryableExecutionError) Unwrap() error {
	return &agentsdk.Error{Class: "unavailable", Code: "agent.conversation." + e.details.ErrorCode, Retryable: e.details.Retryable}
}
func (e *retryableExecutionError) ConversationModelFailureDetails() agentsdk.ConversationModelFailureDetails {
	return e.details
}

type retryingExecutionModel struct {
	integrationTokenEstimator
	mu    sync.Mutex
	calls []time.Time
}

func (*retryingExecutionModel) GenerateConversation(_ context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return executionTestPlan(request)
}
func (*retryingExecutionModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "test", Protocol: "responses", Model: "reasoner", Fingerprint: "retry-model-v1"}
}
func (*retryingExecutionModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64_000, StructuredOutput: true, ProtocolContinuation: true, ReasoningEfforts: []string{"low", "high"}}
}
func (*retryingExecutionModel) ConversationModelDefaultReasoningEffort() string { return "high" }
func (*retryingExecutionModel) ConversationModelMaxOutputTokens() int           { return 4096 }
func (m *retryingExecutionModel) StreamConversationStep(_ context.Context, in agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	m.mu.Lock()
	m.calls = append(m.calls, time.Now())
	number := len(m.calls)
	m.mu.Unlock()
	if in.ModelIdentity != m.ConversationModelIdentity() || in.ReasoningEffort != "high" || in.ModelCapabilities.ContextTokenLimit != 64_000 || !in.ModelCapabilities.ProtocolContinuation {
		return agentsdk.ConversationStepResult{}, fmt.Errorf("frozen model capabilities missing")
	}
	switch number {
	case 1:
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "failed fragment"}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
		return agentsdk.ConversationStepResult{}, &retryableExecutionError{details: agentsdk.ConversationModelFailureDetails{
			Retryable: true, RetryAfter: 80 * time.Millisecond, ErrorCode: "provider_network", Usage: map[string]any{"input_tokens": 3},
		}}
	case 2:
		return agentsdk.ConversationStepResult{
			Message:      agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "call-one", Name: "create_item", Arguments: `{"title":"retry-safe"}`}}},
			FinishReason: "tool_calls", Model: "reasoner", Usage: map[string]any{"input_tokens": 8, "output_tokens": 2, "cost_micros": 100},
		}, nil
	default:
		if len(in.Messages) == 0 || in.Messages[len(in.Messages)-1].Role != "tool" || in.Messages[len(in.Messages)-1].ToolCallID != "call-one" {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("persisted tool receipt missing")
		}
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: "retry completed"}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
		return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: "retry completed"}, FinishReason: "stop", Model: "reasoner", Usage: map[string]any{"input_tokens": 4, "output_tokens": 1, "cost_micros": 50}}, nil
	}
}

func (*executionModel) GenerateConversation(_ context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return executionTestPlan(request)
}

func executionTestPlan(request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	if request.Purpose != "summary" || len(request.Messages) == 0 || !strings.Contains(request.IdempotencyKey, ":plan:") || !strings.Contains(request.IdempotencyKey, ":run-attempt:") {
		return agentsdk.ConversationModelResult{}, fmt.Errorf("unexpected text-only model call")
	}
	return agentsdk.ConversationModelResult{Content: `{"label":"Create item","steps":[{"label":"Understand request","detail":"Determine the requested item","kind":"model"},{"label":"Create item","detail":"Create the confirmed item","kind":"tool","tool":"create_item"},{"label":"Report result","detail":"Return the execution result","kind":"model"}]}`, Model: "tool-model"}, nil
}
func (*executionModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "test", Protocol: "chat_completions", Model: "tool-model", Fingerprint: "stable-test-model"}
}
func (m *executionModel) StreamConversationStep(ctx context.Context, in agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	m.mu.Lock()
	m.calls++
	number := m.calls
	m.mu.Unlock()
	out, err := m.step(number, in)
	if err != nil {
		return out, err
	}
	if out.Message.Content != "" {
		if err = emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: out.Message.Content}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
	}
	return out, nil
}
func (*executionModel) callResult(arguments string) agentsdk.ConversationStepResult {
	return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{ID: "call-one", Name: "create_item", Arguments: arguments}}}, FinishReason: "tool_calls", Model: "tool-model", Usage: map[string]any{"total_tokens": 10}}
}
func (*executionModel) answerResult(requests ...agentsdk.ConversationStepRequest) agentsdk.ConversationStepResult {
	content := "已创建事项。"
	if len(requests) > 0 {
		content = citedToolAnswer(requests[len(requests)-1], content)
	}
	return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: content}, FinishReason: "stop", Model: "tool-model", Usage: map[string]any{"total_tokens": 5}}
}

func citedToolAnswer(in agentsdk.ConversationStepRequest, content string) string {
	for index := len(in.Messages) - 1; index >= 0; index-- {
		if in.Messages[index].Role != "tool" {
			continue
		}
		var result agentsdk.ConversationToolResult
		if json.Unmarshal([]byte(in.Messages[index].Content), &result) == nil && result.Status == "completed" && len(result.Citations) > 0 && result.Citations[0].ID != "" {
			return content + " [[cite:" + result.Citations[0].ID + "]]"
		}
	}
	return content
}

type executionHost struct {
	mu                              sync.Mutex
	invokes, reconciles, authorizes int
	keys                            []string
	citations                       []toolsdk.Citation
	content                         json.RawMessage
	outputSchema                    json.RawMessage
	allowed                         bool
	uncertain                       bool
	idempotency                     string
	revokeAfterInvoke               bool
	progress                        bool
	incompleteProgress              bool
}

type rejectingBusinessIDValidator struct {
	mu    sync.Mutex
	calls int
}

func (validator *rejectingBusinessIDValidator) ValidateConversationToolArguments(_ context.Context, request agentsdk.ConversationToolRequest) error {
	validator.mu.Lock()
	validator.calls++
	validator.mu.Unlock()
	var arguments struct {
		Title string `json:"title"`
	}
	if err := json.Unmarshal([]byte(request.Call.Arguments), &arguments); err != nil {
		return fmt.Errorf("decode semantic validation arguments: %w", err)
	}
	if arguments.Title == "forged-business-id" {
		return fmt.Errorf("business object does not exist")
	}
	return nil
}

func (h *executionHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.allowed {
		return nil, nil
	}
	strategy := h.idempotency
	if strategy == "" {
		strategy = "key"
	}
	outputSchema := h.outputSchema
	if len(outputSchema) == 0 {
		outputSchema = json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`)
	}
	definition := agentsdk.ConversationToolDefinition{Key: "create_item", Version: "1", Description: "Create a personal item", InputSchema: json.RawMessage(`{"type":"object","properties":{"title":{"type":"string","minLength":1}},"required":["title"],"additionalProperties":false}`), OutputSchema: append(json.RawMessage(nil), outputSchema...), ActionKey: "items.create", Effect: "write", Idempotency: strategy, MaxOutputBytes: 1024, TimeoutMillis: 1000}
	if h.progress {
		definition.ExecutionPlan = []toolsdk.ProgressStep{{Key: "lookup", Label: "查询记录", Detail: "等待查询"}}
	}
	return []agentsdk.ConversationToolDefinition{definition}, nil
}

func (*executionHost) AuthorizeConversationSourceRecords(ctx context.Context, ids []string, requests []agentsdk.ConversationToolRequest, results []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	return (allowSourceAuthorizationBatch{}).AuthorizeConversationSourceRecords(ctx, ids, requests, results)
}

func (h *executionHost) AuthorizeConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.authorizes++
	return agentsdk.ConversationToolAuthorization{Granted: h.allowed && request.Authority.UserID == conversationAuthority().UserID, Revision: "authorization-1"}, nil
}
func (h *executionHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	if h.progress {
		if err := toolsdk.ReportProgress(ctx, toolsdk.Progress{Key: "lookup", Detail: "正在查询", Status: "started"}); err != nil {
			return agentsdk.ConversationToolResult{}, err
		}
		if !h.incompleteProgress {
			if err := toolsdk.ReportProgress(ctx, toolsdk.Progress{Key: "lookup", Detail: "查询完成", Status: "completed"}); err != nil {
				return agentsdk.ConversationToolResult{}, err
			}
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.invokes++
	if h.revokeAfterInvoke {
		h.allowed = false
	}
	h.keys = append(h.keys, request.IdempotencyKey)
	if h.uncertain {
		return agentsdk.ConversationToolResult{}, fmt.Errorf("connection lost after effect")
	}
	content := h.content
	if len(content) == 0 {
		content = json.RawMessage(`{"id":"created-id"}`)
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: append(json.RawMessage(nil), content...), ResourceID: "created-id", Citations: append([]toolsdk.Citation(nil), h.citations...)}, nil
}

func TestConversationExecutionRejectsACompletedResultWithAnIncompletePlan(t *testing.T) {
	repo := conversationRepository(t)
	host := &executionHost{allowed: true, progress: true, incompleteProgress: true}
	model := &executionModel{}
	model.step = func(_ int, _ agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		return model.callResult(`{"title":"one"}`), nil
	}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host), RunPlanningEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "incomplete-tool-progress"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create one"}, a)
	if err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, c.ID, run.ID)
	if final.Status != "failed" || final.ErrorCode != "tool_progress_incomplete" || len(final.Steps) != 1 || final.Steps[0].Calls[0].Progress[0].Status != "started" {
		t.Fatalf("run accepted an incomplete execution plan: %+v", final)
	}
}

func TestConversationExecutionKeepsEveryPublicModelResponseAcrossTools(t *testing.T) {
	repo := conversationRepository(t)
	host := &executionHost{allowed: true}
	model := &executionModel{}
	model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			out := model.callResult(`{"title":"one"}`)
			out.Message.Content = "先执行所需操作。"
			return out, nil
		}
		return model.answerResult(in), nil
	}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host), RunPlanningEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "all-public-messages"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create one"}, a)
	if err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, c.ID, run.ID)
	messages, err := service.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{}, a)
	if err != nil || final.Status != "completed" || len(messages.Items) != 3 || messages.Items[1].Content != "先执行所需操作。" || messages.Items[2].Content != "已创建事项。" || messages.Items[1].ID == messages.Items[2].ID || messages.Items[2].ID != final.AssistantMessageID {
		t.Fatalf("a tool boundary erased/duplicated a public response: final=%+v messages=%+v err=%v", final, messages, err)
	}
	events, err := service.Events(t.Context(), c.ID, run.ID, 0, 100, a)
	if err != nil {
		t.Fatal(err)
	}
	visible := 0
	for _, event := range events.Items {
		if event.Type == "step.text.delta" {
			if event.Data["public_answer"] != true || event.Data["message_id"] == "" {
				t.Fatal("normal assistant text was withheld before a tool call", event)
			}
			visible++
		}
	}
	if visible != 2 {
		t.Fatalf("expected both public generations, got %d", visible)
	}
}

func TestConversationExecutionPersistsToolProgressBeforeCompletion(t *testing.T) {
	repo := conversationRepository(t)
	host := &executionHost{allowed: true, progress: true}
	model := &executionModel{}
	model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			return model.callResult(`{"title":"one"}`), nil
		}
		return model.answerResult(in), nil
	}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host)})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "tool-progress"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create one"}, a)
	if err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, c.ID, run.ID)
	progress := final.Steps[0].Calls[0].Progress
	if len(progress) != 1 || progress[0].Status != "completed" || progress[0].Detail != "查询完成" {
		t.Fatalf("progress projection=%+v", progress)
	}
	events, err := service.Events(t.Context(), c.ID, run.ID, 0, 100, a)
	if err != nil {
		t.Fatal(err)
	}
	planItems, progressEvents := 0, 0
	for _, event := range events.Items {
		if event.Type == "tools.started" {
			raw, marshalErr := json.Marshal(event.Data)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			var batch struct {
				Items []struct {
					Stages []toolsdk.ProgressStep `json:"stages"`
				} `json:"items"`
			}
			if unmarshalErr := json.Unmarshal(raw, &batch); unmarshalErr != nil {
				t.Fatal(unmarshalErr)
			}
			for _, item := range batch.Items {
				if len(item.Stages) > 0 {
					planItems++
				}
			}
		} else if event.Type == "tool.progress" {
			progressEvents++
		}
	}
	if planItems != 1 || progressEvents != 2 {
		t.Fatalf("tool plan items=%d progress events=%d events=%+v", planItems, progressEvents, events.Items)
	}
}

func TestConversationExecutionRemovesRevokedToolsWithoutLosingCommittedReceipt(t *testing.T) {
	repo := conversationRepository(t)
	host := &executionHost{allowed: true, revokeAfterInvoke: true}
	model := &executionModel{}
	model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number > 1 {
			if len(in.Tools) != 0 {
				t.Error("revoked tool definition entered the next model input")
			}
			return model.answerResult(in), nil
		}
		return model.callResult(`{"title":"one"}`), nil
	}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host)})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "revoked-data"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create one"}, a)
	if err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, c.ID, run.ID)
	if final.Status != "completed" || final.ErrorCode != "" {
		t.Fatalf("run=%+v", final)
	}
	if len(final.Steps) != 2 || len(final.Steps[0].Calls) != 1 || final.Steps[0].Calls[0].Status != "completed" {
		t.Fatal("completed effect lost from public execution snapshot")
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.invokes != 1 {
		t.Fatal("revoked tool executed again", host.invokes)
	}
}

func TestConversationExecutionRetriesModelWithoutReplayingMessageStreamOrTool(t *testing.T) {
	recorder := tracetest.NewSpanRecorder()
	traceProvider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	previousTraceProvider := otel.GetTracerProvider()
	otel.SetTracerProvider(traceProvider)
	t.Cleanup(func() {
		_ = traceProvider.Shutdown(t.Context())
		otel.SetTracerProvider(previousTraceProvider)
	})
	repo := conversationRepository(t)
	host := &executionHost{allowed: true}
	model := &retryingExecutionModel{}
	options := application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host), MaxModelAttempts: 3, ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 200 * time.Millisecond}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	authority := conversationAuthority()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "bounded-model-retry"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	send := agentsdk.ConversationSend{ClientMessageID: "same-logical-message", Message: "create once"}
	run, err := service.Send(t.Context(), conversation.ID, send, authority)
	if err != nil {
		t.Fatal(err)
	}
	replayed, err := service.Send(t.Context(), conversation.ID, send, authority)
	if err != nil || replayed.ID != run.ID {
		t.Fatalf("logical message was enqueued twice: first=%s replay=%s err=%v", run.ID, replayed.ID, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	observedWait := false
	var lastSnapshot agentsdk.ConversationRun
	for time.Now().Before(deadline) {
		snapshot, readErr := service.Run(t.Context(), conversation.ID, run.ID, authority)
		if readErr != nil {
			t.Fatal(readErr)
		}
		lastSnapshot = snapshot
		var firstExecutionAttempt *agentsdk.ConversationModelAttempt
		for index := range snapshot.ModelAttempts {
			if snapshot.ModelAttempts[index].Step == 0 && snapshot.ModelAttempts[index].Number == 1 {
				firstExecutionAttempt = &snapshot.ModelAttempts[index]
				break
			}
		}
		if firstExecutionAttempt != nil && firstExecutionAttempt.Status == "retry_scheduled" {
			observedWait = true
			if len(snapshot.Steps) != 1 || snapshot.Steps[0].Text != "" || snapshot.Steps[0].Status != "retry_wait" || firstExecutionAttempt.ErrorCode != "provider_network" || firstExecutionAttempt.Usage["input_tokens"] != float64(3) || firstExecutionAttempt.RetryAt == nil {
				t.Fatalf("failed stream or retry evidence was not projected safely: %+v", snapshot)
			}
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	if !observedWait {
		t.Fatalf("persisted retry wait was not observable: %+v", lastSnapshot)
	}
	final := waitConversation(t, service, conversation.ID, run.ID)
	executionAttempts := 0
	for _, attempt := range final.ModelAttempts {
		if attempt.Step >= 0 {
			executionAttempts++
		}
	}
	if final.Status != "completed" || len(final.Steps) != 2 || final.Steps[1].Text != "retry completed" || executionAttempts != 3 || final.Metrics.ModelRetries != 1 {
		t.Fatalf("retry did not complete with durable attempts: %+v", final)
	}
	if len(final.ModelAttempts) == 0 || final.ModelAttempts[0].Status != "retry_scheduled" || final.ModelAttempts[0].ErrorCode != "provider_network" {
		t.Fatalf("terminal read model lost the durable retry history: %+v", final.ModelAttempts)
	}
	model.mu.Lock()
	callTimes := append([]time.Time(nil), model.calls...)
	model.mu.Unlock()
	if len(callTimes) != 3 || callTimes[1].Sub(callTimes[0]) < 60*time.Millisecond {
		t.Fatalf("Retry-After was not bounded and honored: %+v", callTimes)
	}
	host.mu.Lock()
	invokes := host.invokes
	host.mu.Unlock()
	if invokes != 1 {
		t.Fatalf("tool effect was replayed: invokes=%d", invokes)
	}
	messages, err := service.Messages(t.Context(), conversation.ID, agentsdk.ConversationMessageQuery{}, authority)
	if err != nil || len(messages.Items) != 3 || messages.Items[0].Content != "create once" || messages.Items[1].Content != "failed fragment" || messages.Items[1].Generation == nil || messages.Items[1].Generation.Status != "interrupted" || messages.Items[2].Content != "retry completed" || messages.Items[2].Generation.Status != "completed" || messages.Items[1].ID == messages.Items[2].ID {
		t.Fatalf("retry lost a public message, duplicated a user message or rewrote a previous generation: %+v err=%v", messages, err)
	}
	deadline = time.Now().Add(time.Second)
	var roots []sdktrace.ReadOnlySpan
	var models, tools []sdktrace.ReadOnlySpan
	for time.Now().Before(deadline) {
		roots, models, tools = conversationTraceSpans(recorder.Ended())
		if len(roots) == 2 && len(models) == 3 && len(tools) == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if len(roots) != 2 || len(models) != 3 || len(tools) != 1 {
		t.Fatalf("semantic trace spans roots=%d models=%d tools=%d", len(roots), len(models), len(tools))
	}
	for index, root := range roots {
		if value, _ := traceAttribute(root, "domainry.execution_id"); value != run.ID {
			t.Fatalf("root %d execution identity=%#v want=%q", index, value, run.ID)
		}
		thread, _ := traceAttribute(root, "domainry.thread_id")
		if !strings.HasPrefix(fmt.Sprint(thread), "agentthread_") || strings.Contains(fmt.Sprint(thread), conversation.ID) {
			t.Fatalf("root %d thread reference=%#v conversation=%q", index, thread, conversation.ID)
		}
	}
	for index, modelSpan := range models {
		if !traceSpanHasAgentAncestor(modelSpan, roots, recorder.Ended()) {
			t.Fatalf("model span %d is outside every Agent claim span", index)
		}
	}
	if code, _ := traceAttribute(models[0], "domainry.error.code"); code != "provider_network" {
		t.Fatalf("failed model error code=%#v", code)
	}
	if _, known := traceAttribute(models[0], "domainry.gen_ai.first_token_ms"); !known {
		t.Fatal("failed streamed attempt lost first-token evidence")
	}
	if reason, _ := traceAttribute(models[1], "domainry.finish_reason"); reason != "tool_calls" {
		t.Fatalf("tool decision finish reason=%#v", reason)
	}
	if input, _ := traceAttribute(models[1], "gen_ai.usage.input_tokens"); input != int64(8) {
		t.Fatalf("tool decision input tokens=%#v", input)
	}
	if output, _ := traceAttribute(models[1], "gen_ai.usage.output_tokens"); output != int64(2) {
		t.Fatalf("tool decision output tokens=%#v", output)
	}
	if cost, _ := traceAttribute(models[1], "gen_ai.usage.cost_usd"); cost != 0.0001 {
		t.Fatalf("tool decision cost=%#v", cost)
	}
	if reason, _ := traceAttribute(models[2], "domainry.finish_reason"); reason != "stop" {
		t.Fatalf("terminal finish reason=%#v", reason)
	}
	if name, _ := traceAttribute(tools[0], "domainry.tool.name"); name != "create_item" || !traceSpanHasAgentAncestor(tools[0], roots, recorder.Ended()) {
		t.Fatalf("tool trace name=%#v parent=%s", name, tools[0].Parent().SpanID())
	}
}

func TestConversationExecutionProjectsRequiredToolProtocolCorrectionThroughEffect(t *testing.T) {
	repo := conversationRepository(t)
	host := &executionHost{allowed: true}
	model := &executionModel{}
	model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		switch number {
		case 1:
			if !in.RequireToolCall || len(in.Tools) != 1 || in.Tools[0].Key != "create_item" {
				return agentsdk.ConversationStepResult{}, fmt.Errorf("required-Tool Plan step was not frozen exactly")
			}
			return agentsdk.ConversationStepResult{}, &retryableExecutionError{details: agentsdk.ConversationModelFailureDetails{
				Retryable: true, ErrorCode: "provider_tool_name_invalid",
			}}
		case 2:
			var correction *agentsdk.ConversationStepMessage
			for index := range in.Messages {
				if in.Messages[index].Role == "system" && strings.Contains(in.Messages[index].Content, "provider_tool_name_invalid") {
					correction = &in.Messages[index]
					break
				}
			}
			if correction == nil || !strings.Contains(correction.Content, "create_item") || !strings.Contains(correction.Content, "attempt 1") {
				return agentsdk.ConversationStepResult{}, fmt.Errorf("protocol retry did not reach the Provider input")
			}
			return agentsdk.ConversationStepResult{}, &retryableExecutionError{details: agentsdk.ConversationModelFailureDetails{
				Retryable: true, ErrorCode: "provider_tool_name_invalid",
			}}
		case 3:
			var correction *agentsdk.ConversationStepMessage
			for index := range in.Messages {
				if in.Messages[index].Role == "system" && strings.Contains(in.Messages[index].Content, "provider_tool_name_invalid") {
					correction = &in.Messages[index]
					break
				}
			}
			if correction == nil || !strings.Contains(correction.Content, "create_item") || !strings.Contains(correction.Content, "attempt 2") {
				return agentsdk.ConversationStepResult{}, fmt.Errorf("second protocol retry repeated the first correction")
			}
			return model.callResult(`{"title":"protocol-corrected"}`), nil
		default:
			return model.answerResult(in), nil
		}
	}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, application.ConversationOptions{
		ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host), MaxModelAttempts: 3,
		ModelRetryBaseDelay: time.Millisecond, ModelRetryMaxDelay: 10 * time.Millisecond, RunPlanningEnabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	authority := conversationAuthority()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "protocol-correction-effect"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create one"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, conversation.ID, run.ID)
	executionAttempts := 0
	for _, attempt := range final.ModelAttempts {
		if attempt.Step >= 0 {
			executionAttempts++
		}
	}
	if final.Status != "completed" || final.Metrics.ModelRetries != 2 || executionAttempts != 4 {
		t.Fatalf("protocol correction did not complete through the Model Effect: %+v", final)
	}
	host.mu.Lock()
	invokes := host.invokes
	host.mu.Unlock()
	if invokes != 1 {
		t.Fatalf("protocol retry replayed or omitted the Tool Effect: invokes=%d", invokes)
	}
}

func conversationTraceSpans(spans []sdktrace.ReadOnlySpan) (roots, models, tools []sdktrace.ReadOnlySpan) {
	for _, span := range spans {
		switch span.Name() {
		case "agent.conversation.run":
			roots = append(roots, span)
		case "agent.conversation.model":
			models = append(models, span)
		case "agent.conversation.tool":
			tools = append(tools, span)
		}
	}
	return roots, models, tools
}

func traceSpanHasAgentAncestor(span sdktrace.ReadOnlySpan, roots, all []sdktrace.ReadOnlySpan) bool {
	parent := span.Parent()
	for parent.IsValid() {
		for _, root := range roots {
			if parent.SpanID() == root.SpanContext().SpanID() && parent.TraceID() == root.SpanContext().TraceID() {
				return true
			}
		}
		found := false
		for _, candidate := range all {
			if candidate.SpanContext().SpanID() == parent.SpanID() && candidate.SpanContext().TraceID() == parent.TraceID() {
				parent = candidate.Parent()
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return false
}

func traceAttribute(span sdktrace.ReadOnlySpan, key string) (any, bool) {
	for _, value := range span.Attributes() {
		if string(value.Key) == key {
			return value.Value.AsInterface(), true
		}
	}
	return nil, false
}
func (h *executionHost) ReconcileConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reconciles++
	h.keys = append(h.keys, request.IdempotencyKey)
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"id":"created-id"}`), ResourceID: "created-id"}, nil
}

func TestConversationExecutionResumesAfterModelFailureWithoutRepeatingWrite(t *testing.T) {
	repo := conversationRepository(t)
	host := &executionHost{allowed: true}
	model := &executionModel{}
	model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			return model.callResult(`{"title":"发布验收"}`), nil
		}
		if number == 2 {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("temporary provider failure")
		}
		if len(in.Messages) < 2 || in.Messages[len(in.Messages)-1].Role != "tool" || in.Messages[len(in.Messages)-1].ToolCallID != "call-one" {
			t.Error("missing persisted tool result")
		}
		return model.answerResult(), nil
	}
	options := application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host)}
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { service.Close() }()
	a := conversationAuthority()
	c, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "tool-resume"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "创建发布验收事项"}, a)
	if err != nil {
		t.Fatal(err)
	}
	first := waitConversation(t, service, c.ID, run.ID)
	if first.Status != "failed" {
		t.Fatalf("expected interrupted answer %+v", first)
	}
	service.Close()
	service, err = conversationassembly.NewService(t.Context(), repo, model, a.RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Resume(t.Context(), c.ID, run.ID, a); err != nil {
		t.Fatal(err)
	}
	final := waitConversation(t, service, c.ID, run.ID)
	if final.Status != "completed" {
		t.Fatalf("resume failed %+v", final)
	}
	host.mu.Lock()
	invokes, authorizes := host.invokes, host.authorizes
	host.mu.Unlock()
	if invokes != 1 || authorizes != 2 {
		t.Fatalf("write repeated or resume authorization skipped: %d %d", invokes, authorizes)
	}
	page, err := service.Messages(t.Context(), c.ID, agentsdk.ConversationMessageQuery{}, a)
	if err != nil || len(page.Items) != 2 || page.Items[1].Content != "已创建事项。" {
		t.Fatalf("final history %+v %v", page, err)
	}
	if final.Usage["total_tokens"] != float64(15) {
		t.Fatalf("resumed step usage double-counted: %+v", final.Usage)
	}
}

func TestConversationExecutionReconcilesUnknownWritesAndReauthorizesResume(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		t.Run(fmt.Sprint("revoke=", revoke), func(t *testing.T) {
			repo := conversationRepository(t)
			host := &executionHost{allowed: true, uncertain: true}
			model := &executionModel{}
			model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
				if number == 1 {
					return model.callResult(`{"title":"one"}`), nil
				}
				return model.answerResult(), nil
			}
			service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host)})
			if err != nil {
				t.Fatal(err)
			}
			defer service.Close()
			a := conversationAuthority()
			c, _ := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "uncertain"}, a)
			run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create one"}, a)
			if err != nil {
				t.Fatal(err)
			}
			first := waitConversationState(t, service, c.ID, run.ID, "needs_reconciliation")
			if first.Interaction == nil || first.Interaction.Kind != "reconciliation" {
				t.Fatalf("unknown effect was not retained: %+v", first)
			}
			host.mu.Lock()
			host.allowed = !revoke
			host.mu.Unlock()
			if _, err = service.Resume(t.Context(), c.ID, run.ID, a); err != nil {
				t.Fatal(err)
			}
			final := waitConversation(t, service, c.ID, run.ID)
			host.mu.Lock()
			defer host.mu.Unlock()
			if host.invokes != 1 {
				t.Fatal("unknown write repeated")
			}
			if revoke {
				if host.reconciles != 0 || final.ErrorCode != "tool_access_denied" {
					t.Fatalf("revoked run executed %+v", final)
				}
			} else if host.reconciles != 1 || final.Status != "completed" || len(host.keys) != 2 || host.keys[0] != host.keys[1] {
				t.Fatalf("reconciliation lost key or failed: %+v %+v", host, final)
			}
		})
	}
}

type timedOutWriteHost struct {
	mu         sync.Mutex
	invokes    int
	reconciles int
	committed  bool
	keys       []string
}

func (*timedOutWriteHost) ConversationTools(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, error) {
	return []agentsdk.ConversationToolDefinition{{
		Key: "create_item", Version: "1", Description: "Create an item through a bounded external write",
		InputSchema:  json.RawMessage(`{"type":"object","properties":{"title":{"type":"string"}},"required":["title"],"additionalProperties":false}`),
		OutputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"],"additionalProperties":false}`),
		ActionKey:    "items.create", Effect: "write", Idempotency: "reconcile", TimeoutMillis: 5000, MaxOutputBytes: 1024,
	}}, nil
}

func (*timedOutWriteHost) AuthorizeConversationSourceRecords(ctx context.Context, ids []string, requests []agentsdk.ConversationToolRequest, results []agentsdk.ConversationToolResult) ([]string, []bool, []agentsdk.ConversationToolAuthorization, []error, error) {
	return (allowSourceAuthorizationBatch{}).AuthorizeConversationSourceRecords(ctx, ids, requests, results)
}

func (*timedOutWriteHost) AuthorizeConversationTool(context.Context, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error) {
	return agentsdk.ConversationToolAuthorization{Granted: true, Revision: "allowed-v1"}, nil
}

func (h *timedOutWriteHost) InvokeConversationTool(ctx context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	h.mu.Lock()
	h.invokes++
	h.committed = true
	h.keys = append(h.keys, request.IdempotencyKey)
	h.mu.Unlock()
	<-ctx.Done()
	return agentsdk.ConversationToolResult{}, ctx.Err()
}

func (h *timedOutWriteHost) ReconcileConversationTool(_ context.Context, request agentsdk.ConversationToolRequest) (agentsdk.ConversationToolResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reconciles++
	h.keys = append(h.keys, request.IdempotencyKey)
	if !h.committed {
		return agentsdk.ConversationToolResult{Status: "uncertain", ErrorCode: "external_result_unknown"}, nil
	}
	return agentsdk.ConversationToolResult{Status: "completed", Content: json.RawMessage(`{"id":"created-after-timeout"}`), ResourceID: "created-after-timeout"}, nil
}

func TestConversationWriteTimeoutReconcilesAfterRestartWithoutRepeatingEffect(t *testing.T) {
	repo := conversationRepository(t)
	host := &timedOutWriteHost{}
	model := &executionModel{}
	model.step = func(number int, _ agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			return model.callResult(`{"title":"timeout"}`), nil
		}
		return model.answerResult(), nil
	}
	options := conversationOptions()
	options.ToolHost = host
	options.SourceAuthorizationBatcher = host
	options.ToolDefinitions = registeredConversationToolDefinitions(t, host)
	options.ExternalCallTimeout = 50 * time.Millisecond
	service, err := conversationassembly.NewService(t.Context(), repo, model, conversationAuthority().RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { service.Close() }()
	a := conversationAuthority()
	conversation, err := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "write-timeout"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "write-timeout", Message: "create one"}, a)
	if err != nil {
		t.Fatal(err)
	}
	unknown := waitConversationState(t, service, conversation.ID, run.ID, "needs_reconciliation")
	unknownAudit := false
	for _, event := range unknown.Audit {
		unknownAudit = unknownAudit || event.Type == "tool" && event.Status == "needs_reconciliation" && event.ErrorCode == "external_result_unknown"
	}
	if len(unknown.Steps) != 1 || len(unknown.Steps[0].Calls) != 1 || unknown.Steps[0].Calls[0].Status != "needs_reconciliation" || !unknownAudit {
		t.Fatalf("write timeout was not persisted as unknown: %+v", unknown)
	}
	service.Close()
	service, err = conversationassembly.NewService(t.Context(), repo, model, a.RuntimeID, options)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = service.Resume(t.Context(), conversation.ID, run.ID, a); err != nil {
		t.Fatal(err)
	}
	final := waitConversationState(t, service, conversation.ID, run.ID, "completed")
	if final.Steps[0].Calls[0].ResourceID != "created-after-timeout" {
		t.Fatalf("reconciled receipt missing: %+v", final.Steps)
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.invokes != 1 || host.reconciles != 1 || len(host.keys) != 2 || host.keys[0] == "" || host.keys[0] != host.keys[1] {
		t.Fatalf("timed-out write replayed or changed key: invokes=%d reconciles=%d keys=%v", host.invokes, host.reconciles, host.keys)
	}
}

func TestConversationExecutionValidatesSchemaBeforeHostEffects(t *testing.T) {
	host := &executionHost{allowed: true}
	model := &executionModel{}
	model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			return model.callResult(`{"title":7,"unexpected":true}`), nil
		}
		var result agentsdk.ConversationToolResult
		if json.Unmarshal([]byte(in.Messages[len(in.Messages)-1].Content), &result) != nil || result.ErrorCode != "arguments_invalid" {
			t.Error("model did not receive validation error")
		}
		var feedback struct {
			Issues []json.RawMessage `json:"issues"`
		}
		if json.Unmarshal(result.Content, &feedback) != nil || len(feedback.Issues) == 0 {
			t.Error("model did not receive correctable schema fields")
		}
		return model.answerResult(), nil
	}
	service, err := conversationassembly.NewService(t.Context(), conversationRepository(t), model, conversationAuthority().RuntimeID, application.ConversationOptions{ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host)})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	a := conversationAuthority()
	c, _ := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "validation"}, a)
	run, err := service.Send(t.Context(), c.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create one"}, a)
	if err != nil {
		t.Fatal(err)
	}
	if final := waitConversation(t, service, c.ID, run.ID); final.Status != "completed" {
		t.Fatalf("validation feedback stopped execution %+v", final)
	}
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.invokes != 0 {
		t.Fatal("invalid input reached business effect")
	}
}

func TestConversationExecutionRejectsForgedBusinessIDBeforeAuthorizationAndEffect(t *testing.T) {
	host := &executionHost{allowed: true}
	validator := &rejectingBusinessIDValidator{}
	model := &executionModel{}
	model.step = func(number int, in agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			return model.callResult(`{"title":"forged-business-id"}`), nil
		}
		var result agentsdk.ConversationToolResult
		if json.Unmarshal([]byte(in.Messages[len(in.Messages)-1].Content), &result) != nil || result.ErrorCode != "arguments_invalid" {
			t.Error("model did not receive bounded business-semantic correction")
		}
		var feedback struct {
			Issues []struct {
				Keyword string `json:"keyword"`
			} `json:"issues"`
		}
		if json.Unmarshal(result.Content, &feedback) != nil || len(feedback.Issues) != 1 || feedback.Issues[0].Keyword != "json_or_schema" {
			t.Errorf("business-semantic rejection leaked internal details: %s", result.Content)
		}
		return model.answerResult(), nil
	}
	service, err := conversationassembly.NewService(t.Context(), conversationRepository(t), model, conversationAuthority().RuntimeID, application.ConversationOptions{
		ToolHost: host, SourceAuthorizationBatcher: host, ToolDefinitions: registeredConversationToolDefinitions(t, host), ToolArgumentValidator: validator,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	authority := conversationAuthority()
	conversation, _ := service.Create(t.Context(), agentsdk.ConversationCreate{ClientID: "semantic-validation"}, authority)
	run, err := service.Send(t.Context(), conversation.ID, agentsdk.ConversationSend{ClientMessageID: "one", Message: "Create forged object"}, authority)
	if err != nil {
		t.Fatal(err)
	}
	if final := waitConversation(t, service, conversation.ID, run.ID); final.Status != "completed" {
		t.Fatalf("semantic correction stopped execution: %+v", final)
	}
	validator.mu.Lock()
	validationCalls := validator.calls
	validator.mu.Unlock()
	host.mu.Lock()
	authorizes, invokes := host.authorizes, host.invokes
	host.mu.Unlock()
	if validationCalls != 1 || authorizes != 0 || invokes != 0 {
		t.Fatalf("forged business ID crossed validation boundary: validations=%d authorizations=%d invokes=%d", validationCalls, authorizes, invokes)
	}
}
