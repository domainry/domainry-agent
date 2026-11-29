package integration_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	application "github.com/domainry/domainry-agent/internal/application"
	conversationassembly "github.com/domainry/domainry-agent/internal/composition/conversation"
)

type interactiveOutputContractModel struct {
	mu    sync.Mutex
	calls int
	last  string
}

func (model *interactiveOutputContractModel) fail(message string, arguments ...any) error {
	err := fmt.Errorf(message, arguments...)
	model.mu.Lock()
	model.last = err.Error()
	model.mu.Unlock()
	return err
}

func (model *interactiveOutputContractModel) GenerateConversation(_ context.Context, request agentsdk.ConversationModelRequest) (agentsdk.ConversationModelResult, error) {
	return agentsdk.ConversationModelResult{}, model.fail("unexpected text-only model call: purpose=%s key=%s", request.Purpose, request.IdempotencyKey)
}

func (*interactiveOutputContractModel) ConversationModelIdentity() agentsdk.ConversationModelIdentity {
	return agentsdk.ConversationModelIdentity{Provider: "test", Protocol: "responses", Model: "interactive-contract", Fingerprint: "interactive-contract-v1"}
}

func (*interactiveOutputContractModel) ConversationModelCapabilities() agentsdk.ConversationModelCapabilities {
	return agentsdk.ConversationModelCapabilities{ContextTokenLimit: 64_000, StructuredOutput: true, ProtocolContinuation: true}
}

func (model *interactiveOutputContractModel) StreamConversationStep(_ context.Context, request agentsdk.ConversationStepRequest, emit func(agentsdk.ConversationModelEvent) error) (agentsdk.ConversationStepResult, error) {
	model.mu.Lock()
	model.calls++
	number := model.calls
	model.mu.Unlock()
	content := `{"message":"已批准","structured":{"answer_value":"已批准"}}`
	switch number {
	case 1:
		found := false
		for _, tool := range request.Tools {
			found = found || tool.Key == "create_item"
		}
		if !found {
			return agentsdk.ConversationStepResult{}, model.fail("initial authorized tool catalog missing: %#v", request.Tools)
		}
	case 2:
		if len(request.Tools) != 0 {
			return agentsdk.ConversationStepResult{}, model.fail("format-only correction retained tools: %#v", request.Tools)
		}
		if len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Role != "system" || !strings.Contains(request.Messages[len(request.Messages)-1].Content, "HOST INTERACTIVE OUTPUT CORRECTION:") || !strings.Contains(request.Messages[len(request.Messages)-1].Content, `"approved"`) {
			return agentsdk.ConversationStepResult{}, model.fail("server-owned output correction missing: %#v", request.Messages)
		}
		content = `{"message":"已批准","structured":{"answer_value":"approved"}}`
	default:
		return agentsdk.ConversationStepResult{}, model.fail("interactive output correction was not bounded: call=%d", number)
	}
	if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: content}); err != nil {
		return agentsdk.ConversationStepResult{}, err
	}
	return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: content}, FinishReason: "stop", Model: "interactive-contract", Usage: map[string]any{"total_tokens": 5}}, nil
}

func TestInteractiveConversationRepairsOneStructuredOutputViolationWithoutTools(t *testing.T) {
	schema := map[string]any{
		"type": "object", "properties": map[string]any{"answer_value": map[string]any{"enum": []any{"approved"}}},
		"required": []any{"answer_value"}, "additionalProperties": false,
	}
	profile := agentsdk.AgentSchema{
		Key: "contract-agent", Version: "1", Name: "Contract Agent", Instructions: "Answer through the interactive protocol.",
		Tools: []string{"create_item"}, InteractiveOutputSchema: schema,
		ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 3, MaxToolCalls: 2, MaxOutputBytes: 4096, TimeoutSeconds: 10},
	}
	repository := conversationRepository(t)
	model := &interactiveOutputContractModel{}
	host := &executionHost{allowed: true}
	service, err := conversationassembly.NewService(repository, model, conversationAuthority().RuntimeID, application.ConversationOptions{
		ToolHost: host, AgentDefinitions: []agentsdk.AgentSchema{profile},
		ContextSources: application.InteractiveConversationContextSources(64 << 10),
	})
	if err != nil {
		model.mu.Lock()
		last := model.last
		model.mu.Unlock()
		t.Fatalf("service error=%v model error=%s", err, last)
	}
	defer service.Close()
	runner := application.NewConversationInteractiveRunner(conversationAuthority().RuntimeID)
	if err = runner.Bind(service); err != nil {
		t.Fatal(err)
	}
	authority := conversationAuthority()
	result, err := runner.Run(t.Context(), agentsdk.InteractiveRequest{
		SessionID: "interactive-output-contract", IdempotencyKey: "logical-request", Message: "读取审批状态",
		Context: agentsdk.GlobalContext{
			ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "context-one",
			EntrypointKey: "assistant.global", AgentKey: profile.Key, RouteKey: "change.detail",
			Principal: agentsdk.PrincipalReference{WorkspaceID: authority.WorkspaceID, UserID: authority.UserID, RoleKey: authority.RoleKey},
		},
		OutputSchema: schema, Deadline: time.Now().Add(5 * time.Second),
	})
	if err != nil {
		model.mu.Lock()
		last := model.last
		model.mu.Unlock()
		t.Fatalf("run error=%v result=%#v model error=%s", err, result, last)
	}
	if result.Status != "completed" || result.Structured["answer_value"] != "approved" || result.Message != "已批准" {
		t.Fatalf("corrected result=%#v", result)
	}
	if fmt.Sprint(result.Usage["interactive_output_recovery_attempts"]) != "1" || result.Usage["model_calls"] != 2 {
		t.Fatalf("recovery usage=%#v", result.Usage)
	}
	model.mu.Lock()
	calls := model.calls
	model.mu.Unlock()
	if calls != 2 || host.invokes != 0 {
		t.Fatalf("calls=%d tool invocations=%d", calls, host.invokes)
	}
}
