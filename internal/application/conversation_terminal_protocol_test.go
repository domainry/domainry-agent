package application

import (
	"encoding/json"
	"errors"
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func TestConversationTerminalProtocolsValidatePlainBackgroundStructuredAndRoute(t *testing.T) {
	plain, err := compileConversationTerminalProtocol(agentsdk.ConversationStepRequest{}, agentsdk.ConversationRun{})
	if err != nil {
		t.Fatal(err)
	}
	if kind, err := plain.Validate(agentsdk.ConversationModelResult{Content: "done"}); err != nil || kind != conversationTerminalPlain {
		t.Fatalf("plain kind=%q err=%v", kind, err)
	}
	background, err := compileConversationTerminalProtocol(agentsdk.ConversationStepRequest{}, agentsdk.ConversationRun{BackgroundTask: &agentsdk.ConversationTaskExecution{}})
	if err != nil {
		t.Fatal(err)
	}
	if kind, err := background.Validate(agentsdk.ConversationModelResult{Content: "completed"}); err != nil || kind != conversationTerminalBackground {
		t.Fatalf("background kind=%q err=%v", kind, err)
	}

	schema := map[string]any{
		"type": "object", "properties": map[string]any{"status": map[string]any{"type": "string"}},
		"required": []any{"status"}, "additionalProperties": false,
	}
	input := interactiveTerminalTestInput(t, agentsdk.InteractiveRequest{OutputSchema: schema, Candidates: []agentsdk.RouteCandidate{{RouteType: agentsdk.AgentRouteTask, TargetKey: "review"}}})
	run := agentsdk.ConversationRun{Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{InteractiveOutputSchema: schema}}}
	interactive, err := compileConversationTerminalProtocol(input, run)
	if err != nil {
		t.Fatal(err)
	}
	if kind, err := interactive.Validate(agentsdk.ConversationModelResult{Content: `{"message":"done","structured":{"status":"ready"}}`}); err != nil || kind != conversationTerminalStructured {
		t.Fatalf("structured kind=%q err=%v", kind, err)
	}
	if kind, err := interactive.Validate(agentsdk.ConversationModelResult{Content: `{"message":"handoff","route":{"route_type":"agent_task","target_key":"review","input":{}}}`}); err != nil || kind != conversationTerminalRoute {
		t.Fatalf("route kind=%q err=%v", kind, err)
	}
	if _, err := interactive.Validate(agentsdk.ConversationModelResult{Content: `{"message":"done","structured":{"status":7}}`}); !errors.Is(err, errInteractiveConversationOutputInvalid) {
		t.Fatalf("invalid structured terminal error=%v", err)
	}
	if _, err := plain.Validate(agentsdk.ConversationModelResult{}); err == nil {
		t.Fatal("empty plain terminal was accepted")
	}
}

func TestTaskCompletionTerminalPolicyStopsOnVerifiedDurableReceipt(t *testing.T) {
	source := agentsdk.ConversationRunReference{ConversationID: "conversation", RunID: "run", BeforeStep: 3}
	completion := agentsdk.ConversationTaskCompletionRecord{
		Revision: 1,
		Submission: agentsdk.ConversationTaskCompletionSubmission{
			AgreementRevision: 3, Summary: "Verified current agreement", Source: &source,
		},
		Verification: agentsdk.ConversationDeliveryVerification{AgreementRevision: 3, Ready: true},
	}
	raw, err := json.Marshal(map[string]any{"completion": completion})
	if err != nil {
		t.Fatal(err)
	}
	claim := persistence.ConversationClaim{Run: agentsdk.ConversationRun{
		ID: "run", ConversationID: "conversation",
		BackgroundTask: &agentsdk.ConversationTaskExecution{TaskID: "task", CompletionMode: agentsdk.ConversationTaskCompletionModeAssessed, AgreementRevision: 3},
	}}
	step := persistence.ConversationExecutionStep{Number: 2}
	call := agentsdk.ConversationToolCall{ID: "submit", Name: "completion_submit"}
	result := agentsdk.ConversationToolResult{Status: "completed", ResourceID: "task", Content: raw}

	content, selected, err := (conversationTaskCompletionTerminalPolicy{}).Select(claim, step, []agentsdk.ConversationToolCall{call}, []agentsdk.ConversationToolResult{result})
	if err != nil || !selected || content != completion.Submission.Summary {
		t.Fatalf("content=%q selected=%t err=%v", content, selected, err)
	}

	completion.Verification.Ready = false
	raw, err = json.Marshal(map[string]any{"completion": completion})
	if err != nil {
		t.Fatal(err)
	}
	result.Content = raw
	if _, selected, err = (conversationTaskCompletionTerminalPolicy{}).Select(claim, step, []agentsdk.ConversationToolCall{call}, []agentsdk.ConversationToolResult{result}); err != nil || selected {
		t.Fatalf("unverified completion selected=%t err=%v", selected, err)
	}
}

func TestInteractiveTerminalProtocolRejectsCapabilityShapedOutputNotBoundByProtocol(t *testing.T) {
	input := interactiveTerminalTestInput(t, agentsdk.InteractiveRequest{})
	run := agentsdk.ConversationRun{Agent: &agentsdk.ConversationAgentSnapshot{Profile: agentsdk.AgentSchema{}}}
	protocol, err := compileConversationTerminalProtocol(input, run)
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{
		`{"message":"done","structured":{"grant":"admin"}}`,
		`{"message":"done","route":{"route_type":"unknown","target_key":"admin","input":{}}}`,
		`{"message":"done","route":{"route_type":"agent_task","target_key":"admin"}}`,
		`{"message":"done","route":{"route_type":"agent_task","target_key":"admin","input":{}}}`,
	} {
		if _, err := protocol.Validate(agentsdk.ConversationModelResult{Content: content}); !errors.Is(err, errInteractiveConversationOutputInvalid) {
			t.Fatalf("unbound terminal capability was accepted content=%s err=%v", content, err)
		}
	}
}

func TestConversationTerminalResultPolicyOwnsCitationEnforcement(t *testing.T) {
	citation := agentsdk.ConversationCitation{ID: "record-one", ObjectKey: "account", RecordID: "one"}
	run := agentsdk.ConversationRun{Steps: []agentsdk.ConversationStepView{{Calls: []agentsdk.ConversationToolView{{Status: "completed", Citations: []agentsdk.ConversationCitation{citation}}}}}}
	policy := conversationTerminalResultPolicy{}
	if _, err := policy.Validate(agentsdk.ConversationStepRequest{}, run, "answer without marker"); conversationModelFailureCode(err, "") != "answer_citation_required" {
		t.Fatalf("uncited result policy error=%v", err)
	}
	if kind, err := policy.Validate(agentsdk.ConversationStepRequest{}, run, "answer [[cite:record-one]]"); err != nil || kind != conversationTerminalPlain {
		t.Fatalf("cited result kind=%q err=%v", kind, err)
	}
	run.BackgroundTask = &agentsdk.ConversationTaskExecution{}
	if kind, err := policy.Validate(agentsdk.ConversationStepRequest{}, run, "background complete"); err != nil || kind != conversationTerminalBackground {
		t.Fatalf("background result kind=%q err=%v", kind, err)
	}
}
