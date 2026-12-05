package application

import (
	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
)

// conversationTaskDirectCompletionConstraint recognizes assessed background
// work whose frozen capability set contains no business Effect, dependency,
// handoff, source requirement, existing durable plan, or Skill loader. In that
// narrow boundary, plan_update cannot produce evidence or advance the task;
// completion_submit is the only meaningful action. Exact-choice providers get
// a one-Tool catalog, while auto-only providers retain their frozen catalog so
// an unexpected call can still cross normal server-side validation.
type conversationTaskDirectCompletionConstraint struct {
	required bool
}

func newConversationTaskDirectCompletionConstraint(claim persistence.ConversationClaim, definitions []agentsdk.ConversationToolDefinition) (conversationTaskDirectCompletionConstraint, error) {
	task := claim.Run.BackgroundTask
	if task == nil || task.CompletionMode != agentsdk.ConversationTaskCompletionModeAssessed || task.DelegationID != "" || task.FollowUp != nil ||
		task.Handoff != nil || task.PlanVersion != 0 || len(task.ToolScope) != 0 || len(task.Dependencies) != 0 || len(task.Requirements.Sources) != 0 || claim.Run.Plan != nil {
		return conversationTaskDirectCompletionConstraint{}, nil
	}
	completionFound := false
	for _, definition := range definitions {
		switch definition.Key {
		case "completion_submit":
			completionFound = true
		case "plan_update":
		default:
			return conversationTaskDirectCompletionConstraint{}, nil
		}
	}
	if !completionFound {
		// A host without the internal completion protocol is a legitimate
		// comparison or restricted runtime. It does not gain a capability here.
		return conversationTaskDirectCompletionConstraint{}, nil
	}
	return conversationTaskDirectCompletionConstraint{required: true}, nil
}

func (constraint conversationTaskDirectCompletionConstraint) requiresTool() bool {
	return constraint.required
}

func (constraint conversationTaskDirectCompletionConstraint) executionTools(definitions []agentsdk.ConversationToolDefinition, exactChoice bool) ([]agentsdk.ConversationToolDefinition, error) {
	if !constraint.required || !exactChoice {
		return definitions, nil
	}
	for _, definition := range definitions {
		if definition.Key == "completion_submit" {
			return []agentsdk.ConversationToolDefinition{definition}, nil
		}
	}
	return nil, conversationFailure("conflict", "task_completion_schema_invalid")
}
