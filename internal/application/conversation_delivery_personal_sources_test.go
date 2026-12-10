package application

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-tools-sdk/timeutil"
)

type personalReceiptRepository struct {
	privatePeerSources
	persistence.ConversationExecutionReadRepository
	a                   sdk.ConversationAuthority
	record              persistence.ConversationToolExecution
	memories            []sdk.ConversationMemory
	missingConversation bool
	reads               int
}

func (r *personalReceiptRepository) Get(_ context.Context, id string, a sdk.ConversationAuthority) (sdk.Conversation, error) {
	if a != r.a || id != "producer" || r.missingConversation {
		return sdk.Conversation{}, conversationFailure("not_found", "conversation_not_found")
	}
	return sdk.Conversation{ID: id, UserID: a.UserID, TenantID: a.TenantID, RuntimeID: a.RuntimeID}, nil
}
func (r *personalReceiptRepository) ReadExecutionCall(_ context.Context, conversation, run string, step int, call string, a sdk.ConversationAuthority) (persistence.ConversationToolExecution, error) {
	r.reads++
	if a != r.a || conversation != "producer" || run != "run" || step != r.record.Step || call != r.record.Call.ID {
		return persistence.ConversationToolExecution{}, invalidPersonalReceipt()
	}
	return r.record, nil
}
func (r *personalReceiptRepository) Memories(_ context.Context, a sdk.ConversationAuthority) ([]sdk.ConversationMemory, error) {
	if a != r.a {
		return nil, invalidPersonalReceipt()
	}
	return r.memories, nil
}
func TestPersonalDeliveryReceiptsUseOriginalOwnerAndCurrentDataWithoutWriteTools(t *testing.T) {
	now := time.Date(2026, 9, 13, 1, 2, 3, 0, time.UTC)
	mem := sdk.ConversationMemory{ID: "memory", Kind: sdk.ConversationMemoryKindUserPreference, Title: "Preference", Content: "Use exact source dates", Enabled: true, Status: sdk.AgentMemoryStatusActive, Scope: sdk.ConversationMemoryScope{Kind: sdk.ConversationMemoryScopeTenant}, AppliesTo: []string{}, Revision: 1, CreatedAt: now, UpdatedAt: now}
	calc, _ := calculateConversation(calculationInput{Operation: "expression", Expression: "0.1 + 0.2"})
	clock, _ := timeutil.Resolve(timeutil.Input{Relative: "tomorrow"}, now, time.UTC, "Asia/Shanghai")
	for _, tc := range []struct {
		key, args, resource string
		value               any
	}{
		{"calculate", `{"operation":"expression","expression":"0.1 + 0.2"}`, "", calc},
		{"time_now", `{"relative_date":"tomorrow"}`, "", clock},
		{"ask_user", `{"question":"Which quarter?"}`, "", map[string]string{"answer": "Second quarter", "interaction_id": "answered"}},
		{"memory_search", `{}`, "", map[string]any{"items": []sdk.ConversationMemory{mem}, "complete": true, "next_cursor": ""}},
		{"memory_save", `{"kind":"user_preference","title":"Preference","content":"Use exact source dates","enabled":true,"status":"active","scope":"tenant","expected_revision":0}`, mem.ID, map[string]any{"memory": mem}},
		{"memory_forget", `{"id":"memory","expected_revision":1}`, mem.ID, map[string]any{"id": mem.ID, "deleted": true}},
	} {
		t.Run(tc.key, func(t *testing.T) {
			a := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
			definition, _ := personalResultReadDefinition(tc.key)
			if strings.HasPrefix(tc.key, "memory_") {
				definition, _ = sdk.PersonalConversationToolDefinition(tc.key, "3")
			}
			raw, _ := json.Marshal(tc.value)
			record := persistence.ConversationToolExecution{State: "completed", Definition: definition, Call: sdk.ConversationToolCall{ID: "call", Name: tc.key, Arguments: tc.args}, Result: &sdk.ConversationToolResult{Status: "completed", ResourceID: tc.resource, Content: raw}, IdempotencyKey: "original", CreatedAt: now, UpdatedAt: now}
			repo := &personalReceiptRepository{a: a, record: record, memories: []sdk.ConversationMemory{mem}}
			policy := &deliveryArtifactPolicy{denied: map[string]bool{}, disabled: map[string]bool{}}
			for _, d := range agentPersonalConversationTools() {
				policy.denied[d.Key] = true
			}
			executor := &deliveryReadTestHost{}
			s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: a.RuntimeID, repo: repo, options: ConversationOptions{ToolHost: &profileToolHost{base: executor, allowed: map[string]bool{}}, PersonalAuthorizer: policy, ToolAvailability: policy, CollaborationAuthorizer: fixedCollaborationTestPolicy{"view", "delivery_read"}}}})
			owner := sdk.ConversationRunReference{ConversationID: "producer", RunID: "run"}
			base := context.WithValue(t.Context(), conversationAgentContextKey{}, &sdk.ConversationAgentSnapshot{})
			ctx := deliverySourceContext(base, "released")
			if _, err := s.sourceAudit(a).record(base, owner, record); err == nil || repo.reads != 0 {
				t.Fatal("raw result used delivery policy", err)
			}
			checks := executor.executionChecks
			if _, err := s.sourceAudit(a).record(ctx, owner, record); err != nil || repo.reads != 1 || executor.executionChecks != checks {
				t.Fatal("receipt required producing execution", err)
			}
			if len(policy.requests) != 0 {
				t.Fatal("delivery read acquired execution authorization", policy.requests)
			}
			policy.disabled[tc.key] = true
			if _, err := s.sourceAudit(a).record(ctx, owner, record); err == nil {
				t.Fatal("disabled result readable")
			}
			delete(policy.disabled, tc.key)
			for _, change := range []string{"foreign-user", "foreign-tenant", "missing-conversation", "changed-arguments", "changed-result", "extra-content", "changed-definition", "changed-key"} {
				bad := record
				p := a
				copyResult := *record.Result
				bad.Result = &copyResult
				switch change {
				case "foreign-user":
					p.UserID = "foreign"
				case "foreign-tenant":
					p.TenantID = "foreign"
				case "missing-conversation":
					repo.missingConversation = true
				case "changed-arguments":
					bad.Call.Arguments = `{}`
					if bad.Call.Arguments == record.Call.Arguments {
						bad.Call.Arguments = `{"include_disabled":true}`
					}
				case "changed-result":
					copyResult.Content = json.RawMessage(`{"arbitrary":"data"}`)
				case "extra-content":
					copyResult.Content = json.RawMessage(strings.TrimSuffix(string(raw), "}") + `,"extra":"unverified"}`)
				case "changed-definition":
					bad.Definition.Version = "changed"
				case "changed-key":
					bad.IdempotencyKey = "other"
				}
				if _, err := s.sourceAudit(p).record(ctx, owner, bad); err == nil {
					t.Fatal("unverified personal receipt accepted", change)
				}
				repo.missingConversation = false
			}
			if tc.key == "memory_save" || tc.key == "memory_search" {
				repo.memories = nil
				if _, err := s.sourceAudit(a).record(ctx, owner, record); err == nil {
					t.Fatal("forgotten memory readable")
				}
				changed := mem
				changed.Enabled = false
				changed.Revision++
				repo.memories = []sdk.ConversationMemory{changed}
				if _, err := s.sourceAudit(a).record(ctx, owner, record); err == nil {
					t.Fatal("old memory survived correction/disable")
				}
			}
		})
	}
}
