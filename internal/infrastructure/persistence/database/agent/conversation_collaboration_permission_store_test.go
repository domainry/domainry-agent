package agent

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func delegationPermissionFixture(t *testing.T, definition sdk.ConversationToolDefinition, key string) (*ConversationStore, sdk.ConversationAuthority, persistence.ConversationDelegationAdmission) {
	t.Helper()
	store, _ := openAgentStore(t)
	repo := newTestConversationStore(t, store)
	a := conversationTestAuthority()
	agent, err := repo.WriteConversationAgent(t.Context(), "", sdk.ConversationAgentWrite{
		ClientID: key + "-receiver", Name: "Reviewer", Instructions: "Review the assigned scope",
		ModelKey: "default", Enabled: true, MaxConcurrent: 1,
	}, a)
	if err != nil {
		t.Fatal(err)
	}
	source, err := repo.Create(t.Context(), sdk.ConversationCreate{ClientID: key + "-source"}, a)
	if err != nil {
		t.Fatal(err)
	}
	run, err := repo.Enqueue(t.Context(), source.ID, sdk.ConversationSend{ClientMessageID: key + "-run", Message: "Delegate one bounded review"}, a)
	if err != nil {
		t.Fatal(err)
	}
	claim, found, err := repo.Claim(t.Context(), a.RuntimeID, key+"-worker", time.Minute)
	if err != nil || !found || claim.Run.ID != run.ID {
		t.Fatalf("claim %+v found=%t err=%v", claim, found, err)
	}
	brief := sdk.ConversationTaskBrief{
		Version: 1, Goal: "Review the report", Deliverable: "Findings", Audience: "Manager",
		Constraints: []string{"Use only the assigned report"}, CompletionConditions: []string{"Return checked findings"}, Assumptions: []string{},
		ExplicitFields: []string{"goal", "constraints", "completion_conditions"}, InferredFields: []string{"deliverable", "audience", "assumptions"},
	}
	budget := sdk.ConversationTaskBudget{MaxSteps: 4, MaxToolCalls: 6, MaxOutputBytes: 8192, TimeoutSeconds: 300}
	request := sdk.ConversationDelegationCreate{
		ClientID: key + "-delegation", ConversationID: source.ID, AgentID: agent.ID,
		Purpose: "Independent review", Brief: brief, Input: "Review only the assigned report", Budget: budget,
	}
	var arguments map[string]json.RawMessage
	if err = unmarshalDurableJSON(conversationJSON(request), &arguments); err != nil {
		t.Fatal(err)
	}
	delete(arguments, "client_id")
	delete(arguments, "conversation_id")
	call := sdk.ConversationToolCall{ID: key + "-call", Name: definition.Key, Arguments: string(conversationJSON(arguments))}
	input := executionStoreInput()
	input.Tools = []sdk.ConversationToolDefinition{definition}
	if _, _, err = repo.ExecutionStep(t.Context(), claim, 0, &input); err != nil {
		t.Fatal(err)
	}
	if err = repo.CompleteExecutionStep(t.Context(), claim, 0, sdk.ConversationStepResult{
		FinishReason: "tool_calls", Message: sdk.ConversationStepMessage{Role: "assistant", ToolCalls: []sdk.ConversationToolCall{call}},
	}); err != nil {
		t.Fatal(err)
	}
	confirmation, err := repo.WaitExecution(t.Context(), claim, persistence.ConversationWait{
		Step: 0, CallID: call.ID, Kind: "confirmation", Question: "Approve this bounded delegation?",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = repo.RespondExecution(t.Context(), source.ID, run.ID, sdk.ConversationInteractionResponse{
		InteractionID: confirmation.ID, ClientID: key + "-approve", ExpectedRevision: confirmation.Revision, Decision: "approve",
	}, a); err != nil {
		t.Fatal(err)
	}
	claim, found, err = repo.Claim(t.Context(), a.RuntimeID, key+"-confirmed-worker", time.Minute)
	if err != nil || !found {
		t.Fatalf("confirmed claim %+v found=%t err=%v", claim, found, err)
	}
	ledger, _, err := repo.BeginExecutionTool(t.Context(), claim, 0, call.ID, sdk.ConversationToolAuthorization{Granted: true})
	if err != nil {
		t.Fatal(err)
	}
	request.ToolRequest = &sdk.ConversationToolRequest{
		Authority: a, ConversationID: source.ID, RunID: run.ID, Step: 0, Call: call, Definition: definition,
		IdempotencyKey: ledger.IdempotencyKey, LeaseOwner: claim.Owner, Fence: claim.Fence,
	}
	return repo, a, persistence.ConversationDelegationAdmission{
		Request: request, FromAgentID: "default", SourceAgent: sdk.ConversationAgentSnapshot{ID: "default"},
		Agent: sdk.ConversationAgentSnapshot{ID: agent.ID, Revision: agent.Revision},
		Task:  sdk.ConversationTask{Goal: brief.Goal, SourceConversationID: source.ID, Budget: budget},
	}
}

func TestDelegationTransactionAcceptsOnlyCanonicalBudgetSpecialization(t *testing.T) {
	limits := sdk.ConversationTaskBudget{MaxSteps: 4, MaxToolCalls: 6, MaxOutputBytes: 8192, TimeoutSeconds: 300}
	definitions, err := sdk.ConversationCollaborationToolsForTaskBudget(limits)
	if err != nil {
		t.Fatal(err)
	}
	var specialized sdk.ConversationToolDefinition
	for _, definition := range definitions {
		if definition.Key == "agent_delegate" {
			specialized = definition
		}
	}
	if specialized.Key == "" {
		t.Fatal("missing specialized delegation tool")
	}

	t.Run("canonical specialization", func(t *testing.T) {
		repo, authority, admission := delegationPermissionFixture(t, specialized, "canonical")
		delegation, err := repo.CreateConversationDelegation(t.Context(), admission, authority)
		if err != nil || delegation.ID == "" {
			t.Fatalf("canonical specialized delegation rejected: %+v %v", delegation, err)
		}
	})

	t.Run("widened specialization", func(t *testing.T) {
		widened := specialized
		widened.InputSchema = bytes.Replace(widened.InputSchema, []byte(`"max_steps":{"maximum":4`), []byte(`"max_steps":{"maximum":33`), 1)
		if bytes.Equal(widened.InputSchema, specialized.InputSchema) {
			t.Fatal("test did not widen delegation schema")
		}
		repo, authority, admission := delegationPermissionFixture(t, widened, "widened")
		_, err := repo.CreateConversationDelegation(t.Context(), admission, authority)
		requireConversationCode(t, err, "tool_access_denied")
	})
}
