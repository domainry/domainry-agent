package application

import (
	"context"
	"errors"
	"fmt"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
)

// reauthorizeConversationMemoryContext validates the whole frozen Memory
// snapshot as one collection immediately before a Model Effect. The adapter
// performs fixed-stage SQL reads; this method only maps per-item outcomes and
// traverses Run lineage through the existing breadth-first batch frontier.
func (s *conversationContextUseCases) reauthorizeConversationMemoryContext(ctx context.Context, claim persistence.ConversationClaim, snapshot *agentsdk.MemoryContextSnapshot) error {
	if snapshot == nil || len(snapshot.Items) == 0 {
		return nil
	}
	reader := s.repositoryCapabilities().content.memorySources
	if reader == nil {
		return conversationFailure("unavailable", "memory_source_authorization_unavailable")
	}
	owners := memoryProviderSourceOwners(conversationExternalMemoryProviders(s.options))
	lineages, err := enterprisememory.ValidateSnapshotSourcesWithOwners(ctx, reader, owners, claim.Authority, snapshot, time.Now().UTC())
	if err != nil {
		switch {
		case errors.Is(err, enterprisememory.ErrSourceRevoked):
			return conversationFailure("forbidden", "memory_source_revoked")
		case errors.Is(err, enterprisememory.ErrSourceUnverifiable):
			return conversationFailure("forbidden", "memory_source_unverifiable")
		default:
			return fmt.Errorf("authorize Conversation Memory source batch: %w", err)
		}
	}
	refs := make([]agentsdk.ConversationRunReference, 0, len(lineages))
	for _, lineage := range lineages {
		if lineage.TaskID != "" || lineage.ArtifactID != "" || lineage.ArtifactVersion != 0 || lineage.FeedbackID != "" || lineage.RunID != "" && lineage.ConversationID == "" {
			return conversationFailure("forbidden", "memory_source_unverifiable")
		}
		if lineage.RunID != "" {
			refs = append(refs, agentsdk.ConversationRunReference{ConversationID: lineage.ConversationID, RunID: lineage.RunID})
		}
	}
	if len(refs) == 0 {
		return nil
	}
	audit := s.sourceAudit(claim.Authority, claim.Run.ConversationID)
	if err = audit.preloadGraph(ctx, refs); err != nil {
		return err
	}
	for _, ref := range refs {
		if _, err = audit.run(ctx, ref); err != nil {
			return err
		}
	}
	return nil
}

func memoryProviderSourceOwners(providers []agentsdk.MemoryContextProvider) []enterprisememory.ProviderSourceOwner {
	owners := make([]enterprisememory.ProviderSourceOwner, 0, len(providers))
	for _, provider := range providers {
		if owner, ok := provider.(enterprisememory.ProviderSourceOwner); ok {
			owners = append(owners, owner)
		}
	}
	return owners
}
