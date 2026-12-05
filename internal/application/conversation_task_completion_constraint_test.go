package application

import (
	"testing"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

func directCompletionClaim() persistence.ConversationClaim {
	return persistence.ConversationClaim{Run: agentsdk.ConversationRun{BackgroundTask: &agentsdk.ConversationTaskExecution{
		TaskID: "task", CompletionMode: agentsdk.ConversationTaskCompletionModeAssessed,
	}}}
}

func TestDirectTaskCompletionConstraintNarrowsExactChoiceCatalog(t *testing.T) {
	t.Parallel()

	definitions := []agentsdk.ConversationToolDefinition{{Key: "plan_update"}, {Key: "completion_submit"}}
	constraint, err := newConversationTaskDirectCompletionConstraint(directCompletionClaim(), definitions)
	if err != nil || !constraint.requiresTool() {
		t.Fatalf("constraint=%+v err=%v", constraint, err)
	}
	exact, err := constraint.executionTools(definitions, true)
	if err != nil || len(exact) != 1 || exact[0].Key != "completion_submit" {
		t.Fatalf("exact catalog=%+v err=%v", exact, err)
	}
	auto, err := constraint.executionTools(definitions, false)
	if err != nil || len(auto) != 2 {
		t.Fatalf("auto-only catalog=%+v err=%v", auto, err)
	}
}

func TestDirectTaskCompletionConstraintDoesNotOverrideWorkCapabilities(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		claim       persistence.ConversationClaim
		definitions []agentsdk.ConversationToolDefinition
	}{
		{name: "business Tool", claim: directCompletionClaim(), definitions: []agentsdk.ConversationToolDefinition{{Key: "record_read"}, {Key: "completion_submit"}}},
		{name: "durable task plan", claim: func() persistence.ConversationClaim {
			claim := directCompletionClaim()
			claim.Run.BackgroundTask.PlanVersion = 1
			return claim
		}(), definitions: []agentsdk.ConversationToolDefinition{{Key: "plan_update"}, {Key: "completion_submit"}}},
		{name: "run plan", claim: func() persistence.ConversationClaim {
			claim := directCompletionClaim()
			claim.Run.Plan = &agentsdk.ConversationRunPlan{Key: "run-plan"}
			return claim
		}(), definitions: []agentsdk.ConversationToolDefinition{{Key: "plan_update"}, {Key: "completion_submit"}}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			constraint, err := newConversationTaskDirectCompletionConstraint(test.claim, test.definitions)
			if err != nil || constraint.requiresTool() {
				t.Fatalf("constraint=%+v err=%v", constraint, err)
			}
			got, err := constraint.executionTools(test.definitions, true)
			if err != nil || len(got) != len(test.definitions) {
				t.Fatalf("catalog=%+v err=%v", got, err)
			}
		})
	}
}
