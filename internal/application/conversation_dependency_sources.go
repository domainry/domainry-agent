package application

import (
	"context"
	"errors"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	"github.com/domainry/domainry-agent/internal/execution"
)

func dependencySourceError(err error) error {
	var coded *sdk.Error
	if errors.As(err, &coded) && coded.Class == "not_found" {
		return conversationFailure("forbidden", "dependency_source_unavailable")
	}
	return err
}

func directContractSourceReferences(record persistence.ConversationContractPublicationRecord) []sdk.ConversationRunReference {
	// Dependency roots retain their upstream publication and audience.
	// They are not a new publication by the downstream contract owner.
	record.Agreement.Dependencies = nil
	return record.SourceReferences()
}

// The run freezes a flattened dependency graph, whereas the agreement stores
// its direct edges. Rebuild the graph from those exact adopted versions, never
// from today's upstream agreements, before comparing the run's frozen graph.
func (s *conversationCollaborationUseCases) admittedContractDependencies(ctx context.Context, dependencies []sdk.ConversationTaskDependency, reader sdk.ConversationAuthority) ([]sdk.ConversationTaskDependency, error) {
	if s.repositoryCapabilities().sources.contracts == nil {
		return nil, conversationFailure("unavailable", "dependency_source_unavailable")
	}
	out := []sdk.ConversationTaskDependency{}
	layer := append([]sdk.ConversationTaskDependency{}, dependencies...)
	seen := map[string]bool{}
	for len(layer) > 0 {
		current := make([]sdk.ConversationTaskDependency, 0, len(layer))
		for _, edge := range layer {
			key := mustConversationDigest([]any{edge.DelegationID, append([]string{}, edge.Fields...)})
			if seen[key] {
				continue
			}
			seen[key] = true
			if len(seen) > 256 {
				return nil, conversationFailure("forbidden", "dependency_source_unavailable")
			}
			current = append(current, edge)
			out = append(out, edge)
		}
		if len(current) == 0 {
			break
		}
		records, err := s.contractPublicationLayer(ctx, current, reader)
		if err != nil {
			return nil, err
		}
		next := make([]sdk.ConversationTaskDependency, 0)
		for index, edge := range current {
			revision := max(1, edge.AgreementRevision)
			original := records[index]
			if original.Agreement.Revision != revision || edge.BriefVersion > 0 && max(1, original.Agreement.Brief.Version) != edge.BriefVersion {
				return nil, conversationFailure("forbidden", "dependency_source_unavailable")
			}
			next = append(next, original.Agreement.Dependencies...)
		}
		layer = next
	}
	return out, nil
}

func (s *conversationCollaborationUseCases) contractPublicationLayer(ctx context.Context, edges []sdk.ConversationTaskDependency, reader sdk.ConversationAuthority) ([]persistence.ConversationContractPublicationRecord, error) {
	batch := s.contractSources
	if batch == nil {
		batch = s.repositoryCapabilities().sources.contractBatch
	}
	if batch == nil {
		return nil, conversationFailure("unavailable", "dependency_source_unavailable")
	}
	queries := make([]dataaccess.ConversationContractPublicationQuery, len(edges))
	for index, edge := range edges {
		queries[index] = dataaccess.ConversationContractPublicationQuery{DelegationID: edge.DelegationID, Revision: max(1, edge.AgreementRevision), Reader: reader}
	}
	results, err := batch.ConversationContractPublications(ctx, queries)
	if err != nil {
		return nil, err
	}
	if len(results) != len(queries) {
		return nil, conversationFailure("unavailable", "dependency_source_unavailable")
	}
	out := make([]persistence.ConversationContractPublicationRecord, len(results))
	for index, result := range results {
		if result.Query != queries[index] {
			return nil, conversationFailure("unavailable", "dependency_source_unavailable")
		}
		if result.Err != nil {
			return nil, dependencySourceError(result.Err)
		}
		out[index] = result.Record
	}
	return out, nil
}

// Older admissions may repeat the same edge because omitted and empty Fields
// had different traversal keys. Only byte-equivalent evidence may collapse;
// conflicting versions, roots or values still invalidate the frozen snapshot.
func canonicalFrozenDependencies(dependencies []sdk.ConversationTaskDependency) ([]sdk.ConversationTaskDependency, error) {
	out := []sdk.ConversationTaskDependency{}
	seen := map[string]string{}
	for _, edge := range dependencies {
		key := mustConversationDigest([]any{edge.DelegationID, append([]string{}, edge.Fields...)})
		digest := mustConversationDigest(edge)
		if prior, exists := seen[key]; exists {
			if prior != digest {
				return nil, conversationFailure("forbidden", "delegation_source_not_released")
			}
			continue
		}
		seen[key] = digest
		out = append(out, edge)
	}
	return out, nil
}

// Reading an admitted dependency checks the current upstream audience, while
// its exact original agreement selects provenance. Today's contract cannot
// silently replace the sources or field values frozen in an older run.
func (s *conversationCollaborationUseCases) dependencyContractContext(ctx context.Context, ref sdk.ConversationDependencyInput, reader sdk.ConversationAuthority) (context.Context, persistence.ConversationContractPublicationRecord, error) {
	var record persistence.ConversationContractPublicationRecord
	repo, err := s.collaborationRepository()
	if err != nil {
		return ctx, record, err
	}
	d, err := repo.ConversationDelegation(ctx, ref.DelegationID, reader)
	if err != nil {
		return ctx, record, dependencySourceError(err)
	}
	if d.SubjectExited {
		return ctx, record, conversationFailure("forbidden", "dependency_source_unavailable")
	}
	if err := s.authorizeCollaboration(ctx, "view", &d, reader); err != nil {
		return ctx, record, err
	}
	revision := max(1, ref.AgreementRevision)
	if contracts := s.repositoryCapabilities().sources.contracts; contracts != nil {
		record, err = contracts.ConversationContractPublicationRecord(ctx, d.ID, revision, reader)
		if err != nil {
			return ctx, record, dependencySourceError(err)
		}
	} else {
		if revision != max(1, d.AgreementRevision) {
			return ctx, record, conversationFailure("forbidden", "dependency_source_unavailable")
		}
		record = persistence.ConversationContractPublicationRecord{Agreement: sdk.ConversationAgreementRevision{Revision: revision, Brief: d.Brief, StructuredInput: d.StructuredInput, InputSource: d.InputSource, Source: d.BriefSource, Dependencies: d.Dependencies}, Requirements: d.Requirements}
	}
	if record.Agreement.Revision != revision || ref.BriefVersion > 0 && max(1, record.Agreement.Brief.Version) != ref.BriefVersion {
		return ctx, record, conversationFailure("forbidden", "dependency_source_unavailable")
	}
	if d.OwnerUserID == "" {
		return ctx, record, nil // Legacy host: ordinary source checks grant no new scope.
	}
	return context.WithValue(ctx, conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "contract", delegationID: d.ID, roots: directContractSourceReferences(record)}), record, nil
}

func (audit *conversationSourceAudit) preloadDependencies(ctx context.Context, dependencies []sdk.ConversationTaskDependency) error {
	if len(dependencies) == 0 || audit.s.contractSources == nil {
		return nil
	}
	queries := make([]dataaccess.ConversationContractPublicationQuery, 0, len(dependencies))
	seen := make(map[dataaccess.ConversationContractPublicationQuery]bool, len(dependencies))
	for _, edge := range dependencies {
		if edge.DelegationID == "" {
			continue
		}
		item := dataaccess.ConversationContractPublicationQuery{DelegationID: edge.DelegationID, Revision: max(1, edge.AgreementRevision), Reader: audit.a}
		if _, loaded := audit.contracts[item]; loaded || seen[item] {
			continue
		}
		seen[item] = true
		queries = append(queries, item)
	}
	if len(queries) == 0 {
		return nil
	}
	results, err := audit.s.contractSources.ConversationContractPublications(ctx, queries)
	if err != nil {
		return err
	}
	if len(results) != len(queries) {
		return conversationFailure("unavailable", "dependency_source_unavailable")
	}
	for index, result := range results {
		if result.Query != queries[index] {
			return conversationFailure("unavailable", "dependency_source_unavailable")
		}
		audit.contracts[queries[index]] = result
	}
	return nil
}

func (audit *conversationSourceAudit) dependencyContext(ctx context.Context, ref sdk.ConversationDependencyInput) (context.Context, persistence.ConversationContractPublicationRecord, error) {
	item := dataaccess.ConversationContractPublicationQuery{DelegationID: ref.DelegationID, Revision: max(1, ref.AgreementRevision), Reader: audit.a}
	if loaded, ok := audit.contracts[item]; ok {
		if loaded.Err != nil {
			return ctx, persistence.ConversationContractPublicationRecord{}, dependencySourceError(loaded.Err)
		}
		d := loaded.Delegation
		if d.SubjectExited {
			return ctx, persistence.ConversationContractPublicationRecord{}, conversationFailure("forbidden", "dependency_source_unavailable")
		}
		if err := audit.s.authorizeCollaboration(ctx, "view", &d, audit.a); err != nil {
			return ctx, persistence.ConversationContractPublicationRecord{}, err
		}
		if loaded.Record.Agreement.Revision != item.Revision || ref.BriefVersion > 0 && max(1, loaded.Record.Agreement.Brief.Version) != ref.BriefVersion {
			return ctx, persistence.ConversationContractPublicationRecord{}, conversationFailure("forbidden", "dependency_source_unavailable")
		}
		if d.OwnerUserID == "" {
			return ctx, loaded.Record, nil
		}
		return context.WithValue(ctx, conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "contract", delegationID: d.ID, roots: directContractSourceReferences(loaded.Record)}), loaded.Record, nil
	}
	return audit.s.dependencyContractContext(ctx, ref, audit.a)
}

func (audit *conversationSourceAudit) dependency(ctx context.Context, edge sdk.ConversationTaskDependency) ([]sdk.ConversationRunReference, error) {
	if edge.DelegationID != "" {
		var record persistence.ConversationContractPublicationRecord
		var err error
		if err = audit.preloadDependencies(ctx, []sdk.ConversationTaskDependency{edge}); err != nil {
			return nil, err
		}
		ctx, record, err = audit.dependencyContext(ctx, edge.ConversationDependencyInput)
		if err != nil {
			return nil, err
		}
		values, err := execution.DependencyProjection(record.Agreement.Brief, record.Agreement.StructuredInput, edge.Fields)
		if err != nil {
			return nil, err
		}
		var inputSource *sdk.ConversationRunReference
		if execution.DependencyUsesInput(edge.Fields) {
			inputSource = record.Agreement.InputSource
		}
		if mustConversationDigest(edge.Source) != mustConversationDigest(record.Agreement.Source) || mustConversationDigest(edge.InputSource) != mustConversationDigest(inputSource) || mustConversationDigest(values) != edge.Digest || len(edge.Values) > 0 && mustConversationDigest(edge.Values) != edge.Digest {
			return nil, conversationFailure("forbidden", "dependency_source_unavailable")
		}
	}
	var roots []sdk.ConversationRunReference
	for _, ref := range []*sdk.ConversationRunReference{edge.Source, edge.InputSource} {
		if ref != nil {
			part, err := audit.run(ctx, *ref)
			if err != nil {
				return nil, dependencySourceError(err)
			}
			roots = mergeConversationSources(roots, part)
		}
	}
	return roots, nil
}
