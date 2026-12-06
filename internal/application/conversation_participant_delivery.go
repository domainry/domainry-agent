package application

import (
	"context"
	"errors"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

func (s *conversationCollaborationUseCases) authorizeParticipantDeliverySharing(ctx context.Context, d sdk.ConversationDelegation, a sdk.ConversationAuthority) error {
	ctx = withConversationCollaborationAuthorizationCache(ctx)
	if err := s.authorizeCollaboration(ctx, "delivery_read", &d, a); err != nil {
		return err
	}
	repo := s.repositoryCapabilities().collaboration.deliveryVerification
	if repo == nil {
		return conversationFailure("unavailable", "collaboration_unavailable")
	}
	roots := map[sdk.ConversationRunReference]bool{}
	add := func(record sdk.ConversationDeliveryRecord) error {
		for _, ref := range record.SourceReferences() {
			roots[ref] = true
		}
		if len(roots) > 256 {
			return conversationFailure("unavailable", "source_limit_exceeded")
		}
		return nil
	}
	if d.Delivery != nil {
		record := sdk.ConversationDeliveryRecord{Delivery: *d.Delivery}
		if d.Verification != nil {
			record.Verification = *d.Verification
		}
		if err := add(record); err != nil {
			return err
		}
	}
	for before := int64(0); ; {
		history, err := repo.ConversationDeliveryHistory(ctx, d.ID, before, a)
		if err != nil {
			return err
		}
		for _, record := range history.Items {
			if err := add(record); err != nil {
				return err
			}
		}
		if history.Complete {
			break
		}
		if history.NextBefore < 1 || before > 0 && history.NextBefore >= before {
			return conversationFailure("unavailable", "source_reference_invalid")
		}
		before = history.NextBefore
	}
	references := make([]sdk.ConversationRunReference, 0, len(roots))
	for ref := range roots {
		references = append(references, ref)
	}
	references = mergeConversationSources(references)
	ownRoots := make([]sdk.ConversationRunReference, 0, len(references))
	externalRoots := append([]sdk.ConversationRunReference(nil), references...)
	if s.repositoryCapabilities().sources.authorities != nil && len(references) > 0 {
		queries := make([]dataaccess.ConversationSourceAuthorityQuery, len(references))
		for index, ref := range references {
			queries[index] = dataaccess.ConversationSourceAuthorityQuery{Reference: ref, Authority: a}
		}
		var results []dataaccess.ConversationSourceAuthorityResult
		var err error
		ctx, results, err = s.sourceAuthorityBatch(ctx, queries)
		if err != nil {
			return err
		}
		externalRoots = externalRoots[:0]
		for index, result := range results {
			if result.Err == nil {
				ownRoots = append(ownRoots, references[index])
				continue
			}
			var coded *sdk.Error
			if !errors.As(result.Err, &coded) || coded.Class != "not_found" {
				return result.Err
			}
			externalRoots = append(externalRoots, references[index])
		}
	}
	audit := s.sourceAudit(a)
	releaseQueries := make([]dataaccess.ConversationSourceReleaseQuery, len(externalRoots))
	for index, ref := range externalRoots {
		releaseQueries[index] = dataaccess.ConversationSourceReleaseQuery{Reference: ref, Reader: a}
	}
	if err := audit.preloadReleases(ctx, releaseQueries); err != nil {
		return err
	}
	publisherQueries := make([]dataaccess.ConversationSourceAuthorityQuery, 0)
	for _, query := range releaseQueries {
		result, loaded := audit.releases[query]
		if !loaded || result.Err != nil {
			continue
		}
		for _, release := range result.Releases {
			if release.Publisher != nil {
				publisherQueries = append(publisherQueries, dataaccess.ConversationSourceAuthorityQuery{Reference: release.Reference, Authority: *release.Publisher})
			}
		}
	}
	if len(publisherQueries) > 0 {
		var err error
		ctx, _, err = s.sourceAuthorityBatch(ctx, publisherQueries)
		if err != nil {
			return err
		}
	}
	authorizeRoots := func(values []sdk.ConversationRunReference, own bool) error {
		if len(values) == 0 {
			return nil
		}
		rootCtx := context.WithValue(deliverySourceContext(ctx, d.ID), conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "delivery", delegationID: d.ID, roots: values})
		if own {
			var err error
			rootCtx, err = s.sourceReleaseContext(rootCtx, "delivery", d.ID, a, a, values)
			if err != nil {
				return err
			}
		}
		_, err := audit.sources(rootCtx, &sdk.ConversationSources{Version: 1, Runs: values})
		return err
	}
	if err := authorizeRoots(ownRoots, true); err != nil {
		return err
	}
	if err := authorizeRoots(externalRoots, false); err != nil {
		return err
	}
	return nil
}

func (s *conversationCollaborationUseCases) projectParticipantDelivery(ctx context.Context, d sdk.ConversationDelegation, a sdk.ConversationAuthority, out *sdk.ConversationDelegationDetail) error {
	if d.Delivery == nil || !out.Access.DeliveryRead {
		return nil
	}
	record := sdk.ConversationDeliveryRecord{Delivery: *d.Delivery}
	if d.Verification != nil {
		record.Verification = *d.Verification
	}
	deliveryCtx := context.WithValue(deliverySourceContext(ctx, d.ID), conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "delivery", delegationID: d.ID, roots: record.SourceReferences()})
	audit := s.sourceAudit(a)
	if _, err := audit.sources(deliveryCtx, &sdk.ConversationSources{Version: 1, Runs: mergeConversationSources(record.SourceReferences())}); err != nil {
		out.DeliveryOmitted = true
		return nil
	}
	if d.Verification == nil {
		if verifier := s.repositoryCapabilities().collaboration.deliveryVerification; verifier != nil {
			report, err := verifier.PreviewConversationDeliveryVerification(deliveryCtx, d.ID, a)
			if err != nil {
				out.DeliveryOmitted = true
				return nil
			}
			d.Verification = &report
		}
	}
	if err := s.checkVerificationSources(deliveryCtx, d.Verification, a, ""); err != nil {
		out.DeliveryOmitted = true
		return nil
	}
	out.Delivery, out.Verification = d.Delivery, d.Verification
	return nil
}
