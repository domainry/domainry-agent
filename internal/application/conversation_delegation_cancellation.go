package application

import (
	"context"

	sdk "github.com/domainry/domainry-agent-sdk"
)

func conversationActiveDelegations(task *sdk.ConversationTaskExecution) map[string]struct{} {
	if task == nil || task.DelegationID == "" {
		return nil
	}
	ids := map[string]struct{}{task.DelegationID: {}}
	// Task dependencies are flattened before launch, so this immutable set is
	// the complete logical ancestor closure for the active run.
	for _, dependency := range task.Dependencies {
		ids[dependency.DelegationID] = struct{}{}
	}
	return ids
}

func (s *conversationCollaborationUseCases) cancelActiveDelegationRuns(_ context.Context, id string, _ sdk.ConversationAuthority) {
	s.runControl.CancelDelegation(id, errConversationDelegationCancelled)
}
