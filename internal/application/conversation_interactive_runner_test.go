package application

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
)

type interactiveConversationServiceStub struct {
	createInputs []agentsdk.ConversationCreate
	sendInputs   []agentsdk.ConversationSend
	awaited      agentsdk.ConversationRun
	awaitCalls   int
	messages     agentsdk.ConversationMessagePage
}

func (s *interactiveConversationServiceStub) Create(_ context.Context, input agentsdk.ConversationCreate, _ agentsdk.ConversationAuthority) (agentsdk.Conversation, error) {
	s.createInputs = append(s.createInputs, input)
	return agentsdk.Conversation{ID: "conversation-one"}, nil
}

func (s *interactiveConversationServiceStub) Send(_ context.Context, _ string, input agentsdk.ConversationSend, _ agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	s.sendInputs = append(s.sendInputs, input)
	return agentsdk.ConversationRun{ID: "conversation-run-one", Status: "queued", UserSeq: 7}, nil
}

func (s *interactiveConversationServiceStub) AwaitTerminalRun(context.Context, string, string, agentsdk.ConversationAuthority) (agentsdk.ConversationRun, error) {
	s.awaitCalls++
	if s.awaited.ID == "" {
		return agentsdk.ConversationRun{ID: "conversation-run-one", Status: "completed", UserSeq: 7}, nil
	}
	return s.awaited, nil
}

func (s *interactiveConversationServiceStub) Messages(context.Context, string, agentsdk.ConversationMessageQuery, agentsdk.ConversationAuthority) (agentsdk.ConversationMessagePage, error) {
	return s.messages, nil
}

func TestConversationInteractiveRunnerUsesDurableConversationHarness(t *testing.T) {
	service := &interactiveConversationServiceStub{
		awaited: agentsdk.ConversationRun{ID: "conversation-run-one", Status: "completed", UserSeq: 7, Model: "evaluated-model", Usage: map[string]any{"input_tokens": 21}, Metrics: agentsdk.ConversationRunMetrics{Steps: 4, ModelCalls: 2, ModelRetries: 1, ToolCalls: 3, HumanInterventions: 1, ContextCompactions: 1}},
		messages: agentsdk.ConversationMessagePage{Items: []agentsdk.ConversationMessage{{
			Role: "assistant", RunID: "conversation-run-one",
			Content:   `{"message":"proposal prepared","structured":{"answer_value":"720"},"route":{"route_type":"proposal","target_key":"quota.topup","input":{"tool":"invoke_action","object_key":"quota_account","record_id":"account-one","data":{"amount":500}},"idempotency_key":"model-controlled"}}`,
			Citations: []agentsdk.ConversationCitation{{ID: "quota_snapshot:record-one", Source: "runtime-business", Operation: "query_records", ObjectKey: "quota_snapshot", RecordID: "record-one", Excerpt: `{"reference":"secret-source-value"}`}, {ID: "quota_snapshot:record-one"}},
		}}},
	}
	runner := NewConversationInteractiveRunner("runtime-one")
	if err := runner.Bind(service); err != nil {
		t.Fatal(err)
	}
	request := agentsdk.InteractiveRequest{
		SessionID: "external-session", IdempotencyKey: "logical-request", Message: "prepare proposal",
		Context:  agentsdk.GlobalContext{EntrypointKey: "assistant.global", AgentKey: "assistant", Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace-one", UserID: "user-one", RoleKey: "admin"}},
		Deadline: time.Now().Add(time.Second),
	}
	result, err := runner.Run(t.Context(), request)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != "completed" || result.ExternalRunID != "conversation-run-one" || result.Model != "evaluated-model" || result.Message != "proposal prepared" {
		t.Fatalf("result=%#v", result)
	}
	if result.Structured["answer_value"] != "720" || result.Route == nil || result.Route.RouteType != agentsdk.AgentRouteProposal || result.Route.TargetKey != "quota.topup" {
		t.Fatalf("structured=%#v route=%#v", result.Structured, result.Route)
	}
	if result.Route.IdempotencyKey == "" || result.Route.IdempotencyKey == "model-controlled" {
		t.Fatalf("route idempotency key was not server-bound: %#v", result.Route)
	}
	if len(result.Citations) != 1 || result.Citations[0].ID != "quota_snapshot:record-one" || result.Citations[0].Operation != "query_records" || result.Citations[0].ObjectKey != "quota_snapshot" || result.Citations[0].RecordID != "record-one" {
		t.Fatalf("citations=%#v", result.Citations)
	}
	rawResult, marshalErr := json.Marshal(result)
	if marshalErr != nil || strings.Contains(string(rawResult), "secret-source-value") || strings.Contains(string(rawResult), "runtime-business") {
		t.Fatalf("interactive citation leaked its source projection: json=%s err=%v", rawResult, marshalErr)
	}
	if result.Usage["input_tokens"] != 21 || result.Usage["steps"] != 4 || result.Usage["model_calls"] != 2 || result.Usage["model_retries"] != 1 || result.Usage["tool_calls"] != 3 || result.Usage["human_interventions"] != 1 || result.Usage["context_compactions"] != 1 {
		t.Fatalf("usage=%#v", result.Usage)
	}
	if len(service.createInputs) != 1 || service.createInputs[0].ClientID == "external-session" || service.createInputs[0].Binding == nil || service.createInputs[0].MemoryEnabled || service.createInputs[0].AgentID != "assistant" {
		t.Fatalf("create input=%#v", service.createInputs)
	}
	if len(service.sendInputs) != 1 || service.sendInputs[0].ClientMessageID == "logical-request" || service.sendInputs[0].Message != "prepare proposal" || len(service.sendInputs[0].References) != 1 || service.sendInputs[0].References[0].Kind != interactiveConversationReferenceKind {
		t.Fatalf("send input=%#v", service.sendInputs)
	}
	if service.awaitCalls != 1 {
		t.Fatalf("await calls=%d", service.awaitCalls)
	}
}

func TestConversationInteractiveRunnerPreservesPlainTextAndFailsClosed(t *testing.T) {
	plain := &interactiveConversationServiceStub{
		awaited: agentsdk.ConversationRun{ID: "conversation-run-one", Status: "completed", UserSeq: 1},
		messages: agentsdk.ConversationMessagePage{Items: []agentsdk.ConversationMessage{{
			Role: "assistant", RunID: "conversation-run-one", Content: "ordinary answer",
		}}},
	}
	runner := NewConversationInteractiveRunner("runtime-one")
	if err := runner.Bind(plain); err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(t.Context(), agentsdk.InteractiveRequest{
		SessionID: "session", IdempotencyKey: "request", Message: "question", Deadline: time.Now().Add(time.Second),
		Context: agentsdk.GlobalContext{EntrypointKey: "assistant.global", AgentKey: "assistant", Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user"}},
	})
	if err != nil || result.Message != "ordinary answer" || result.Structured != nil || result.Route != nil {
		t.Fatalf("result=%#v err=%v", result, err)
	}

	failed := &interactiveConversationServiceStub{awaited: agentsdk.ConversationRun{ID: "conversation-run-one", Status: "failed", ErrorCode: "agent.conversation.model_failed"}}
	failedRunner := NewConversationInteractiveRunner("runtime-one")
	if err := failedRunner.Bind(failed); err != nil {
		t.Fatal(err)
	}
	_, err = failedRunner.Run(t.Context(), agentsdk.InteractiveRequest{
		SessionID: "session", IdempotencyKey: "request", Message: "question", Deadline: time.Now().Add(time.Second),
		Context: agentsdk.GlobalContext{EntrypointKey: "assistant.global", AgentKey: "assistant", Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user"}},
	})
	if coded, ok := err.(interface{ ErrorCode() string }); !ok || coded.ErrorCode() != "agent.conversation.model_failed" {
		t.Fatalf("failure=%v", err)
	}
}

func TestConversationInteractiveRunnerRejectsContractViolationAfterCompletion(t *testing.T) {
	service := &interactiveConversationServiceStub{
		awaited: agentsdk.ConversationRun{ID: "conversation-run-one", Status: "completed", UserSeq: 1},
		messages: agentsdk.ConversationMessagePage{Items: []agentsdk.ConversationMessage{{
			Role: "assistant", RunID: "conversation-run-one",
			Content: `{"message":"已批准","structured":{"answer_value":"已批准"}}`,
		}}},
	}
	runner := NewConversationInteractiveRunner("runtime-one")
	if err := runner.Bind(service); err != nil {
		t.Fatal(err)
	}
	result, err := runner.Run(t.Context(), agentsdk.InteractiveRequest{
		SessionID: "session", IdempotencyKey: "request", Message: "question", Deadline: time.Now().Add(time.Second),
		Context:      agentsdk.GlobalContext{EntrypointKey: "assistant.global", AgentKey: "assistant", Principal: agentsdk.PrincipalReference{WorkspaceID: "workspace", UserID: "user"}},
		OutputSchema: map[string]any{"type": "object", "properties": map[string]any{"answer_value": map[string]any{"enum": []any{"approved"}}}, "required": []any{"answer_value"}, "additionalProperties": false},
	})
	if err == nil || result.ExternalRunID != "conversation-run-one" {
		t.Fatalf("contract violation result=%#v err=%v", result, err)
	}
	if coded, ok := err.(interface{ ErrorCode() string }); !ok || coded.ErrorCode() != "agent.interactive.conversation_output_invalid" {
		t.Fatalf("failure=%v", err)
	}
}
