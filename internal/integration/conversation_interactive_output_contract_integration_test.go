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
	if !request.RequireToolCall {
		return agentsdk.ConversationStepResult{}, model.fail("interactive terminal did not require a native tool call")
	}
	model.mu.Lock()
	model.calls++
	number := model.calls
	model.mu.Unlock()
	content := `{"message":"已批准","structured":{"answer_value":"已批准"}}`
	finishReason := "stop"
	var toolCalls []agentsdk.ConversationToolCall
	switch number {
	case 1:
		foundBusiness, foundTerminal := false, false
		for _, tool := range request.Tools {
			foundBusiness = foundBusiness || tool.Key == "create_item"
			foundTerminal = foundTerminal || tool.Key == "domainry_interactive_answer"
		}
		if !foundBusiness || !foundTerminal {
			return agentsdk.ConversationStepResult{}, model.fail("initial authorized tool catalog missing: %#v", request.Tools)
		}
	case 2:
		if len(request.Tools) != 1 || request.Tools[0].Key != "domainry_interactive_answer" || !strings.Contains(string(request.Tools[0].InputSchema), `"approved"`) {
			return agentsdk.ConversationStepResult{}, model.fail("terminal correction tools=%#v", request.Tools)
		}
		if len(request.Messages) == 0 || request.Messages[len(request.Messages)-1].Role != "system" || !strings.Contains(request.Messages[len(request.Messages)-1].Content, "HOST INTERACTIVE OUTPUT CORRECTION:") {
			return agentsdk.ConversationStepResult{}, model.fail("server-owned output correction missing: %#v", request.Messages)
		}
		content = ""
		finishReason = "tool_calls"
		toolCalls = []agentsdk.ConversationToolCall{{ID: "terminal-answer", Name: "domainry_interactive_answer", Arguments: `{"message":"已批准","structured":{"answer_value":"approved"}}`}}
	default:
		return agentsdk.ConversationStepResult{}, model.fail("interactive output correction was not bounded: call=%d", number)
	}
	if content != "" {
		if err := emit(agentsdk.ConversationModelEvent{Type: "text.delta", Delta: content}); err != nil {
			return agentsdk.ConversationStepResult{}, err
		}
	}
	return agentsdk.ConversationStepResult{Message: agentsdk.ConversationStepMessage{Role: "assistant", Content: content, ToolCalls: toolCalls}, FinishReason: finishReason, Model: "interactive-contract", Usage: map[string]any{"total_tokens": 5}}, nil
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

func TestInteractiveConversationRouteDoesNotRequireAnswerCitation(t *testing.T) {
	schema := map[string]any{
		"type": "object", "properties": map[string]any{"answer_value": map[string]any{"type": "string"}},
		"required": []any{"answer_value"}, "additionalProperties": false,
	}
	profile := agentsdk.AgentSchema{
		Key: "route-agent", Version: "1", Name: "Route Agent", Instructions: "Return an authorized route through the interactive protocol.",
		Tools: []string{"create_item"}, InteractiveOutputSchema: schema,
		ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 3, MaxToolCalls: 2, MaxOutputBytes: 4096, TimeoutSeconds: 10},
	}
	model := &executionModel{}
	model.step = func(number int, request agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if !request.RequireToolCall {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("route terminal did not require a native tool call")
		}
		if number == 1 {
			return model.callResult(`{"title":"inspect route evidence"}`), nil
		}
		terminal := ""
		for _, definition := range request.Tools {
			if strings.HasPrefix(definition.Key, "domainry_interactive_route_") && strings.Contains(definition.Description, `vendor.review`) {
				terminal = definition.Key
				break
			}
		}
		if terminal == "" {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("route terminal missing: %#v", request.Tools)
		}
		return agentsdk.ConversationStepResult{
			Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{
				ID: "route-terminal", Name: terminal,
				Arguments: `{"message":"提交异步审查任务。","reason":"用户要求异步审查","input":{"record_id":"vendor-318"}}`,
			}}},
			FinishReason: "tool_calls", Model: "tool-model", Usage: map[string]any{"total_tokens": 5},
		}, nil
	}
	host := &executionHost{allowed: true, citations: []toolsdk.Citation{{
		ID: "vendor:vendor-318", Source: "business", Operation: "read", ObjectKey: "vendor", RecordID: "vendor-318",
	}}}
	repository := conversationRepository(t)
	service, err := conversationassembly.NewService(repository, model, conversationAuthority().RuntimeID, application.ConversationOptions{
		ToolHost: host, AgentDefinitions: []agentsdk.AgentSchema{profile},
		ContextSources: application.InteractiveConversationContextSources(64 << 10),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	runner := application.NewConversationInteractiveRunner(conversationAuthority().RuntimeID)
	if err = runner.Bind(service); err != nil {
		t.Fatal(err)
	}
	authority := conversationAuthority()
	result, err := runner.Run(t.Context(), agentsdk.InteractiveRequest{
		SessionID: "interactive-route-citation", IdempotencyKey: "logical-route-request", Message: "启动异步供应商审查",
		Context: agentsdk.GlobalContext{
			ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "context-one",
			EntrypointKey: "assistant.global", AgentKey: profile.Key, RouteKey: "vendor.detail",
			AllowedTaskKeys: []string{"vendor.review"},
			Principal:       agentsdk.PrincipalReference{WorkspaceID: authority.WorkspaceID, UserID: authority.UserID, RoleKey: authority.RoleKey},
		},
		Candidates: []agentsdk.RouteCandidate{{
			RouteType: agentsdk.AgentRouteTask, TargetKey: "vendor.review", Version: "v01",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"record_id": map[string]any{"type": "string"}}, "required": []any{"record_id"}, "additionalProperties": false},
		}},
		OutputSchema: schema, Deadline: time.Now().Add(5 * time.Second),
	})
	if err != nil {
		t.Fatalf("route was rejected as an uncited direct answer: result=%#v err=%v", result, err)
	}
	if result.Status != "completed" || result.Route == nil || result.Route.RouteType != agentsdk.AgentRouteTask || result.Route.TargetKey != "vendor.review" || result.Route.TargetVersion != "v01" {
		t.Fatalf("route result=%#v", result)
	}
	if len(result.Citations) != 0 {
		t.Fatalf("uncited route projected unrelated evidence: %#v", result.Citations)
	}
	host.mu.Lock()
	invokes := host.invokes
	host.mu.Unlock()
	if invokes != 1 {
		t.Fatalf("route evidence tool calls=%d", invokes)
	}
}

func TestInteractiveConversationDerivesEvidenceFromThePersistedCitedRecord(t *testing.T) {
	schema := map[string]any{
		"type": "object", "properties": map[string]any{
			"answer_value": map[string]any{"const": "approved"},
			"evidence_ref": map[string]any{"type": "string", "minLength": 1},
		},
		"required": []any{"answer_value", "evidence_ref"}, "additionalProperties": false,
	}
	profile := agentsdk.AgentSchema{
		Key: "evidence-agent", Version: "1", Name: "Evidence Agent", Instructions: "Read and answer through the interactive protocol.",
		Tools: []string{"create_item"}, InteractiveOutputSchema: schema,
		ExecutionLimits: agentsdk.AgentExecutionLimits{MaxSteps: 3, MaxToolCalls: 2, MaxOutputBytes: 4096, TimeoutSeconds: 10},
		Config: map[string]any{"interactive_evidence_bindings": map[string]any{
			"version": 1,
			"bindings": []any{map[string]any{
				"target_field": "evidence_ref", "object_key": "change_request",
				"parts": []any{map[string]any{"field": "reference"}, map[string]any{"literal": "audit"}, map[string]any{"field": "evidence_id"}},
			}},
		}},
	}
	citation := toolsdk.Citation{ID: "business-change-204", Source: "business", Operation: "query_records", ObjectKey: "change_request", RecordID: "record-internal-204"}
	evidence := agentsdk.ConversationBusinessEvidence{
		Version: 1, Source: "business", Operation: "query_records", Input: json.RawMessage(`{"object_key":"change_request"}`),
	}
	evidence.Data, _ = json.Marshal(agentsdk.ConversationBusinessRecordPage{
		ObjectKey: "change_request",
		Items: []agentsdk.ConversationBusinessRecord{{ID: citation.RecordID, Data: map[string]json.RawMessage{
			"reference": json.RawMessage(`"CHG-204"`), "evidence_id": json.RawMessage(`"audit-204"`),
		}}},
	})
	evidenceContent, _ := json.Marshal(evidence)
	host := &executionHost{allowed: true, citations: []toolsdk.Citation{citation}, content: evidenceContent, outputSchema: json.RawMessage(`{"type":"object"}`)}
	model := &executionModel{}
	model.step = func(number int, request agentsdk.ConversationStepRequest) (agentsdk.ConversationStepResult, error) {
		if number == 1 {
			return model.callResult(`{"title":"read change"}`), nil
		}
		terminal := ""
		for _, definition := range request.Tools {
			if definition.Key == "domainry_interactive_answer" {
				terminal = definition.Key
				break
			}
		}
		if terminal == "" {
			return agentsdk.ConversationStepResult{}, fmt.Errorf("answer terminal missing")
		}
		return agentsdk.ConversationStepResult{
			Message: agentsdk.ConversationStepMessage{Role: "assistant", ToolCalls: []agentsdk.ConversationToolCall{{
				ID: "answer-terminal", Name: terminal,
				Arguments: `{"message":"变更单已批准。[[cite:business-change-204]]","structured":{"answer_value":"approved","evidence_ref":"change_request:record-internal-204:audit:audit-204"}}`,
			}}},
			FinishReason: "tool_calls", Model: "tool-model", Usage: map[string]any{"total_tokens": 5},
		}, nil
	}
	repository := conversationRepository(t)
	service, err := conversationassembly.NewService(repository, model, conversationAuthority().RuntimeID, application.ConversationOptions{
		ToolHost: host, AgentDefinitions: []agentsdk.AgentSchema{profile},
		ContextSources: application.InteractiveConversationContextSources(64 << 10), Poll: 5 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	runner := application.NewConversationInteractiveRunner(conversationAuthority().RuntimeID)
	if err = runner.Bind(service); err != nil {
		t.Fatal(err)
	}
	authority := conversationAuthority()
	result, err := runner.Run(t.Context(), agentsdk.InteractiveRequest{
		SessionID: "interactive-derived-evidence", IdempotencyKey: "derived-evidence-request", Message: "读取变更单审批状态",
		Context: agentsdk.GlobalContext{
			ContractVersion: agentsdk.GlobalAgentContextContractVersion, ContextRevision: "context-one",
			EntrypointKey: "assistant.global", AgentKey: profile.Key, RouteKey: "change.detail",
			Principal: agentsdk.PrincipalReference{WorkspaceID: authority.WorkspaceID, UserID: authority.UserID, RoleKey: authority.RoleKey},
		},
		OutputSchema: schema, Deadline: time.Now().Add(5 * time.Second),
	})
	if err != nil {
		model.mu.Lock()
		calls := model.calls
		model.mu.Unlock()
		host.mu.Lock()
		invokes := host.invokes
		host.mu.Unlock()
		t.Fatalf("derived evidence run failed: result=%#v err=%v model_calls=%d tool_invokes=%d", result, err, calls, invokes)
	}
	if result.Structured["evidence_ref"] != "change_request:CHG-204:audit:audit-204" {
		t.Fatalf("model-owned evidence reference was not replaced: %#v", result.Structured)
	}
}
