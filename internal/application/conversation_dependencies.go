package application

import (
	"context"
	"fmt"
	"slices"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-agent/internal/execution"
)

func validateDependencyInputs(refs []sdk.ConversationDependencyInput) error {
	if len(refs) > 16 {
		return conversationFailure("bad_request", "dependencies_invalid")
	}
	seen := map[string]bool{}
	for _, ref := range refs {
		if !conversationKey(ref.DelegationID) || ref.BriefVersion < 1 || ref.AgreementRevision < 0 || seen[ref.DelegationID] {
			return conversationFailure("bad_request", "dependencies_invalid")
		}
		seen[ref.DelegationID] = true
		if _, err := execution.DependencyProjection(sdk.ConversationTaskBrief{}, nil, ref.Fields); err != nil {
			return conversationFailure("bad_request", "dependencies_invalid")
		}
	}
	return nil
}

func (s *conversationCollaborationUseCases) validateDependencySources(ctx context.Context, refs []sdk.ConversationDependencyInput, consumer string, a sdk.ConversationAuthority) error {
	if err := validateDependencyInputs(refs); err != nil {
		return err
	}
	audit := s.sourceAudit(a, consumer)
	seen := map[string]bool{}
	queue := append([]sdk.ConversationDependencyInput{}, refs...)
	for len(queue) > 0 {
		ref := queue[0]
		queue = queue[1:]
		key := mustConversationDigest(ref)
		if seen[key] {
			continue
		}
		seen[key] = true
		if len(seen) > 256 {
			return conversationFailure("bad_request", "dependencies_invalid")
		}
		itemCtx, record, err := s.dependencyContractContext(ctx, ref, a)
		if err != nil {
			return err
		}
		if record.Agreement.InputSource != nil && execution.DependencyUsesInput(ref.Fields) {
			if _, err = audit.run(itemCtx, *record.Agreement.InputSource); err != nil {
				return err
			}
		}
		if record.Agreement.Source != nil {
			if _, err = audit.run(itemCtx, *record.Agreement.Source); err != nil {
				return err
			}
		}
		if _, err := audit.dependencies(ctx, record.Agreement.Dependencies); err != nil {
			return err
		}
		for _, edge := range record.Agreement.Dependencies {
			queue = append(queue, edge.ConversationDependencyInput)
		}
	}
	return nil
}

func (s *conversationCollaborationUseCases) ConversationAgreementHistory(ctx context.Context, id string, before int64, a sdk.ConversationAuthority) (sdk.ConversationAgreementHistory, error) {
	var out sdk.ConversationAgreementHistory
	if err := s.authorizeCollaborationID(ctx, id, "view", a); err != nil {
		return out, err
	}
	repo, err := s.collaborationRepository()
	if err != nil {
		return out, err
	}
	out, err = repo.ConversationAgreementHistory(ctx, id, before, a)
	if err != nil {
		return out, err
	}
	publicationRecords := make([]persistence.ConversationContractPublicationRecord, len(out.Items))
	if len(out.Items) > 0 && s.repositoryCapabilities().sources.contracts != nil {
		batch := s.contractSources
		if batch == nil {
			batch = s.repositoryCapabilities().sources.contractBatch
		}
		if batch == nil {
			return sdk.ConversationAgreementHistory{}, conversationFailure("unavailable", "dependency_source_unavailable")
		}
		queries := make([]dataaccess.ConversationContractPublicationQuery, len(out.Items))
		for index, item := range out.Items {
			queries[index] = dataaccess.ConversationContractPublicationQuery{DelegationID: id, Revision: item.Revision, Reader: a}
		}
		publications, loadErr := newConversationContractPublicationBatch(batch).Load(ctx, queries)
		if loadErr != nil {
			return sdk.ConversationAgreementHistory{}, loadErr
		}
		for index, publication := range publications {
			publicationRecords[index] = publication.record
		}
	}
	audit := s.sourceAudit(a)
	dependencies := make([]sdk.ConversationTaskDependency, 0)
	for _, item := range out.Items {
		dependencies = append(dependencies, item.Dependencies...)
	}
	if _, err = audit.dependencies(ctx, dependencies); err != nil {
		return sdk.ConversationAgreementHistory{}, err
	}
	for index, item := range out.Items {
		itemCtx := ctx
		refs := []sdk.ConversationRunReference{}
		if len(publicationRecords) > 0 {
			refs = directContractSourceReferences(publicationRecords[index])
		}
		if len(refs) > 0 {
			itemCtx = context.WithValue(ctx, conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "contract", delegationID: id, roots: refs})
			for _, ref := range mergeConversationSources(refs) {
				if _, err = audit.run(itemCtx, ref); err != nil {
					return sdk.ConversationAgreementHistory{}, err
				}
			}
		}
		if item.Requirements != nil {
			for _, ref := range item.Requirements.Sources {
				if _, err = audit.run(itemCtx, ref); err != nil {
					return sdk.ConversationAgreementHistory{}, err
				}
			}
		}
		if item.ChangeSource != nil {
			if _, err = audit.run(itemCtx, *item.ChangeSource); err != nil {
				return sdk.ConversationAgreementHistory{}, err
			}
		}
		if item.InputSource != nil {
			if _, err = audit.run(itemCtx, *item.InputSource); err != nil {
				return sdk.ConversationAgreementHistory{}, err
			}
		}
		if item.Source != nil {
			if _, err = audit.run(itemCtx, *item.Source); err != nil {
				return sdk.ConversationAgreementHistory{}, err
			}
		}
	}
	return out, nil
}

func (s *conversationCollaborationUseCases) dependencyStates(ctx context.Context, d sdk.ConversationDelegation, a sdk.ConversationAuthority) ([]sdk.ConversationDependencyState, error) {
	collections, err := s.dependencyStateCollections(ctx, []sdk.ConversationDelegation{d}, a)
	if err != nil {
		return nil, err
	}
	return collections[0], nil
}

// dependencyStateCollections owns the list boundary for current dependency
// facts. It flattens every Task's edges, reads and authorizes bounded layers,
// then restores the per-Task shape in memory. The number of backend calls is
// determined by the collection limit, never by the number of Tasks.
func (s *conversationCollaborationUseCases) dependencyStateCollections(ctx context.Context, delegations []sdk.ConversationDelegation, a sdk.ConversationAuthority) ([][]sdk.ConversationDependencyState, error) {
	out := make([][]sdk.ConversationDependencyState, len(delegations))
	type dependencyItem struct {
		delegationIndex int
		edge            sdk.ConversationTaskDependency
	}
	items := make([]dependencyItem, 0)
	for delegationIndex, delegation := range delegations {
		out[delegationIndex] = []sdk.ConversationDependencyState{}
		for _, edge := range delegation.Dependencies {
			items = append(items, dependencyItem{delegationIndex: delegationIndex, edge: edge})
		}
	}
	if len(items) == 0 {
		return out, nil
	}
	batch := s.contractSources
	if batch == nil {
		batch = s.repositoryCapabilities().sources.contractBatch
	}
	if batch == nil {
		return nil, conversationFailure("unavailable", "dependency_source_unavailable")
	}
	const batchLimit = conversationCollaborationAuthorizationCollectionLimit
	for start := 0; start < len(items); start += batchLimit {
		end := min(start+batchLimit, len(items))
		queries := make([]dataaccess.ConversationContractPublicationQuery, end-start)
		for index, item := range items[start:end] {
			queries[index] = dataaccess.ConversationContractPublicationQuery{DelegationID: item.edge.DelegationID, Revision: max(1, item.edge.AgreementRevision), Reader: a}
		}
		publications, err := newConversationContractPublicationBatch(batch).Load(ctx, queries)
		if err != nil {
			return nil, dependencySourceError(err)
		}
		upstreams := make([]sdk.ConversationDelegation, len(publications))
		authorizationItems := make([]conversationCollaborationAuthorizationItem, len(publications))
		for index, publication := range publications {
			upstreams[index] = publication.delegation
			authorizationItems[index] = conversationCollaborationAuthorizationItem{operations: []string{"view"}, delegation: &upstreams[index]}
		}
		decisions, itemErrors, err := s.collaborationAuthorizationCollection(ctx, authorizationItems, a)
		if err != nil {
			return nil, fmt.Errorf("authorize Conversation dependency state collection: %w", err)
		}
		for index, item := range items[start:end] {
			upstream := publications[index].delegation
			if upstream.SubjectExited {
				return nil, conversationFailure("forbidden", "dependency_source_unavailable")
			}
			if itemErrors[index] != nil {
				return nil, fmt.Errorf("authorize Conversation dependency state item %d: %w", start+index, itemErrors[index])
			}
			if !slices.Contains(decisions[index].Allowed, "view") {
				return nil, conversationFailure("forbidden", "collaboration_access_denied")
			}
			state := sdk.ConversationDependencyState{DelegationID: item.edge.DelegationID, CurrentBriefVersion: upstream.Brief.Version, CurrentAgreementRevision: max(1, upstream.AgreementRevision), State: "current"}
			values, projectErr := execution.DependencyProjection(upstream.Brief, upstream.StructuredInput, item.edge.Fields)
			if projectErr != nil {
				return nil, projectErr
			}
			if mustConversationDigest(values) != item.edge.Digest {
				state.State = "changed"
			}
			for _, change := range upstream.PendingChanges {
				if change.SourceDelegationID != upstream.ID {
					state.State = "needs_review"
				}
			}
			out[item.delegationIndex] = append(out[item.delegationIndex], state)
		}
	}
	return out, nil
}
