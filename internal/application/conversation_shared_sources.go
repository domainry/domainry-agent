package application

import (
	"context"
	"errors"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

// A source release permits evidence traversal for deliberately submitted text.
// It carries the actual reader separately from the producer used to locate the
// immutable ledger. It never authorizes a tool invocation or a raw endpoint.
type conversationSourceReleaseKey struct{}

// Introduced only while traversing references from a server-owned snapshot.
// A submitted root does not authorize another arbitrary root of the same user.
type conversationSourceParentKey struct{}

type conversationPublishedSourceKey struct{}
type conversationSourceAuthorityCacheKey struct{}
type conversationSourceAuthorityCache map[dataaccess.ConversationSourceAuthorityQuery]dataaccess.ConversationSourceAuthorityResult

type conversationPublishedSource struct {
	purpose, delegationID string
	roots                 []sdk.ConversationRunReference
}

func (s *conversationCollaborationUseCases) sourceAuthorityBatch(ctx context.Context, queries []dataaccess.ConversationSourceAuthorityQuery) (context.Context, []dataaccess.ConversationSourceAuthorityResult, error) {
	results := make([]dataaccess.ConversationSourceAuthorityResult, len(queries))
	cache, _ := ctx.Value(conversationSourceAuthorityCacheKey{}).(conversationSourceAuthorityCache)
	next := make(conversationSourceAuthorityCache, len(cache)+len(queries))
	for query, result := range cache {
		next[query] = result
	}
	pending := make([]dataaccess.ConversationSourceAuthorityQuery, 0, len(queries))
	seen := make(map[dataaccess.ConversationSourceAuthorityQuery]bool, len(queries))
	for _, query := range queries {
		if _, loaded := next[query]; loaded || seen[query] {
			continue
		}
		seen[query] = true
		pending = append(pending, query)
	}
	if len(pending) > 0 {
		reader := s.sourceAuthorities
		if reader == nil {
			reader = s.repositoryCapabilities().sources.authorityBatch
		}
		if reader == nil {
			if point := s.repositoryCapabilities().sources.authorities; point != nil {
				if len(pending) != 1 {
					return ctx, nil, conversationFailure("unavailable", "source_read_unavailable")
				}
				query := pending[0]
				authority, err := point.ConversationSourceAuthority(ctx, query.Reference, query.Authority)
				next[query] = dataaccess.ConversationSourceAuthorityResult{Query: query, Authority: authority, Err: err}
			} else {
				for _, query := range pending {
					next[query] = dataaccess.ConversationSourceAuthorityResult{Query: query, Authority: query.Authority}
				}
			}
		} else {
			loaded, err := reader.ConversationSourceAuthorities(ctx, pending)
			if err != nil {
				return ctx, nil, err
			}
			if len(loaded) != len(pending) {
				return ctx, nil, conversationFailure("unavailable", "source_read_unavailable")
			}
			for index, result := range loaded {
				if result.Query != pending[index] {
					return ctx, nil, conversationFailure("unavailable", "source_read_unavailable")
				}
				next[pending[index]] = result
			}
		}
	}
	for index, query := range queries {
		result, loaded := next[query]
		if !loaded {
			return ctx, nil, conversationFailure("unavailable", "source_read_unavailable")
		}
		results[index] = result
	}
	return context.WithValue(ctx, conversationSourceAuthorityCacheKey{}, next), results, nil
}

func (scope conversationPublishedSource) contains(ref sdk.ConversationRunReference) bool {
	for _, root := range scope.roots {
		if sourcePrefixContains(root, ref) {
			return true
		}
	}
	return false
}

// Persisted contracts and deliveries must use their recorded publisher, not
// the relationship's original execution role. Prospective submissions have
// no such marker and remain validated before their publication transaction.
func (s *conversationCollaborationUseCases) publishedReferenceContext(ctx context.Context, ref sdk.ConversationRunReference, reader sdk.ConversationAuthority) (context.Context, error) {
	scope, ok := ctx.Value(conversationPublishedSourceKey{}).(conversationPublishedSource)
	if !ok || !scope.contains(ref) {
		return ctx, nil
	}
	// An original current-role result needs no publication, but storage
	// ownership alone never substitutes a different original role. Check this
	// before grants: withdrawal of someone else's publication cannot remove
	// the reader's ordinary access to its own exact original-role result.
	if s.repositoryCapabilities().sources.authorities != nil {
		query := dataaccess.ConversationSourceAuthorityQuery{Reference: ref, Authority: reader}
		var results []dataaccess.ConversationSourceAuthorityResult
		var err error
		ctx, results, err = s.sourceAuthorityBatch(ctx, []dataaccess.ConversationSourceAuthorityQuery{query})
		if err != nil {
			return ctx, err
		}
		result := results[0]
		if result.Err != nil {
			var coded *sdk.Error
			if !errors.As(result.Err, &coded) || coded.Class != "not_found" {
				return ctx, result.Err
			}
		} else if result.Authority == reader {
			candidate, err := s.sourceReleaseContext(ctx, scope.purpose, scope.delegationID, reader, reader, []sdk.ConversationRunReference{ref})
			if err != nil {
				return ctx, err
			}
			if err := s.sourceAudit(reader).authorizeReleasedSourceRead(candidate); err != nil {
				return ctx, err
			}
			return candidate, nil
		}
	}
	candidate, found, err := s.sourceAudit(reader).publishedSourceContext(ctx, ref)
	if err != nil {
		return ctx, err
	}
	if found {
		return candidate, nil
	}
	return ctx, conversationFailure("forbidden", "source_publisher_unverified")
}

type conversationSourceRelease struct {
	reader                sdk.ConversationAuthority
	producer              sdk.ConversationAuthority
	roots                 []sdk.ConversationRunReference
	origins               map[sdk.ConversationRunReference]sdk.ConversationAuthority
	active                bool
	purpose, delegationID string
}

func sourcePrefixContains(root, ref sdk.ConversationRunReference) bool {
	return root.ConversationID == ref.ConversationID && root.RunID == ref.RunID && (root.BeforeStep == 0 || ref.BeforeStep > 0 && ref.BeforeStep <= root.BeforeStep)
}

func releasedSourcePurpose(ctx context.Context) string {
	if result, _ := ctx.Value(conversationContractResultKey{}).(bool); result {
		return "released:contract"
	}
	if id, _ := ctx.Value(conversationDeliverySourceKey{}).(string); id != "" {
		return id
	}
	if release, ok := ctx.Value(conversationSourceReleaseKey{}).(conversationSourceRelease); ok && release.active {
		return "released:" + release.purpose
	}
	return ""
}

func (s *conversationCollaborationUseCases) sourceReleaseContext(ctx context.Context, purpose, id string, producer, reader sdk.ConversationAuthority, roots []sdk.ConversationRunReference) (context.Context, error) {
	if err := s.authorize(reader); err != nil {
		return ctx, err
	}
	if err := s.authorize(producer); err != nil {
		return ctx, err
	}
	if producer.RuntimeID != reader.RuntimeID || producer.TenantID != reader.TenantID {
		return ctx, conversationFailure("forbidden", "execution_subject_mismatch")
	}
	origins := make(map[sdk.ConversationRunReference]sdk.ConversationAuthority, len(roots))
	shared := producer != reader
	if len(roots) > 256 {
		return ctx, conversationFailure("unavailable", "source_limit_exceeded")
	}
	queries := make([]dataaccess.ConversationSourceAuthorityQuery, len(roots))
	for index, ref := range roots {
		if ref.ConversationID == "" || ref.RunID == "" || ref.BeforeStep < 0 || ref.BeforeStep > 257 {
			return ctx, conversationFailure("unavailable", "source_reference_invalid")
		}
		queries[index] = dataaccess.ConversationSourceAuthorityQuery{Reference: ref, Authority: producer}
	}
	originals := make([]sdk.ConversationAuthority, len(roots))
	if len(queries) > 0 {
		var results []dataaccess.ConversationSourceAuthorityResult
		var err error
		ctx, results, err = s.sourceAuthorityBatch(ctx, queries)
		if err != nil {
			return ctx, err
		}
		for index, result := range results {
			if result.Err != nil {
				return ctx, result.Err
			}
			originals[index] = result.Authority
		}
	}
	for index, ref := range roots {
		original := originals[index]
		if s.repositoryCapabilities().sources.authorities != nil {
			if err := s.authorize(original); err != nil {
				return ctx, err
			}
			if original.RuntimeID != producer.RuntimeID || original.TenantID != producer.TenantID || original.UserID != producer.UserID {
				return ctx, conversationFailure("forbidden", "execution_subject_mismatch")
			}
		}
		origins[ref] = original
		shared = shared || original != reader
	}
	if !shared {
		// A verified shared execution already established this exact result
		// reading scope. Retain it when traversing an original current-role
		// root, while raw receipts and prospective publication cannot create it.
		existingScope, _ := ctx.Value(conversationDeliverySourceKey{}).(string)
		if purpose != "delivery" && (purpose != "execution" || id == "" || existingScope != id) {
			ctx = deliverySourceContext(ctx, "")
		}
		// Keep the trusted publication boundary for inherited older roles.
		// Current-role roots retain ordinary execution/source checks unless
		// the exact verified execution projection already supplied a read scope.
		return context.WithValue(ctx, conversationSourceReleaseKey{}, conversationSourceRelease{reader: reader, producer: producer, roots: append([]sdk.ConversationRunReference{}, roots...), origins: origins, purpose: purpose, delegationID: id}), nil
	}
	if err := s.validateAgentSharingSubjects(ctx, reader, []string{producer.UserID}); err != nil {
		return ctx, err
	}
	if err := s.authorizeCollaboration(delegationExecutorContext(ctx), "share", nil, producer); err != nil {
		return ctx, err
	}
	checked := map[sdk.ConversationAuthority]bool{producer: true, reader: true}
	for _, original := range origins {
		if !checked[original] {
			if err := s.authorizeCollaboration(delegationExecutorContext(ctx), "share", nil, original); err != nil {
				return ctx, err
			}
			checked[original] = true
		}
	}
	if id != "" {
		op := "view"
		if purpose == "delivery" {
			op = "delivery_read"
		}
		if purpose == "message" {
			op = "communicate"
		}
		if purpose == "execution" {
			op = "execution_read"
		}
		if err := s.authorizeCollaborationID(delegationExecutorContext(ctx), id, op, reader); err != nil {
			return ctx, err
		}
	}
	if purpose != "delivery" {
		ctx = deliverySourceContext(ctx, "")
	}
	return context.WithValue(ctx, conversationSourceReleaseKey{}, conversationSourceRelease{reader: reader, producer: producer, roots: append([]sdk.ConversationRunReference{}, roots...), origins: origins, active: true, purpose: purpose, delegationID: id}), nil
}

func (audit *conversationSourceAudit) publishedSourceContext(ctx context.Context, ref sdk.ConversationRunReference) (context.Context, bool, error) {
	repo := audit.state.repositoryCapabilities().sources.releases
	if repo == nil {
		return ctx, false, nil
	}
	query := dataaccess.ConversationSourceReleaseQuery{Reference: ref, Reader: audit.a}
	if err := audit.preloadReleases(ctx, []dataaccess.ConversationSourceReleaseQuery{query}); err != nil {
		return ctx, false, err
	}
	var releases []persistence.ConversationSourceRelease
	if result, loaded := audit.releases[query]; loaded {
		if result.Err != nil {
			return ctx, false, result.Err
		}
		releases = result.Releases
	} else {
		var err error
		releases, err = repo.ConversationSourceReleases(ctx, ref, audit.a)
		if err != nil {
			return ctx, false, err
		}
	}
	var denied error
	for _, release := range releases {
		if scope, ok := ctx.Value(conversationPublishedSourceKey{}).(conversationPublishedSource); ok && scope.contains(ref) && (release.DelegationID != scope.delegationID || release.Purpose != scope.purpose) {
			continue
		}
		if !sourcePrefixContains(release.Reference, ref) || release.Producer == audit.a || release.DelegationID == "" {
			continue
		}
		if release.Purpose != "contract" && release.Purpose != "message" && release.Purpose != "delivery" && release.Purpose != "execution" {
			return ctx, false, conversationFailure("unavailable", "source_reference_invalid")
		}
		if release.Publisher == nil {
			denied = conversationFailure("forbidden", "source_publisher_unverified")
			continue
		}
		publisher := *release.Publisher
		candidate, err := audit.s.sourceReleaseContext(ctx, release.Purpose, release.DelegationID, publisher, audit.a, []sdk.ConversationRunReference{release.Reference})
		if err == nil {
			if releasedEvidenceAuthority(candidate, ref, audit.a) != release.Producer {
				return ctx, false, conversationFailure("forbidden", "execution_subject_mismatch")
			}
			return candidate, true, nil
		}
		if !collaborationDenied(err) {
			return ctx, false, err
		}
		denied = err
	}
	return ctx, false, denied
}

func (audit *conversationSourceAudit) authorizeReleasedSourceRead(ctx context.Context) error {
	if release, ok := ctx.Value(conversationSourceReleaseKey{}).(conversationSourceRelease); ok {
		if release.reader != audit.a {
			return conversationFailure("forbidden", "source_reader_mismatch")
		}
		if release.active {
			if err := audit.s.authorizeCollaboration(delegationExecutorContext(ctx), "share", nil, release.producer); err != nil {
				return err
			}
			checked := map[sdk.ConversationAuthority]bool{release.producer: true, audit.a: true}
			for _, original := range release.origins {
				if !checked[original] {
					if err := audit.s.authorizeCollaboration(delegationExecutorContext(ctx), "share", nil, original); err != nil {
						return err
					}
					checked[original] = true
				}
			}
		}
		if release.delegationID == "" {
			return nil
		} // trusted prospective admission
		op := "view"
		if release.purpose == "delivery" {
			op = "delivery_read"
		}
		if release.purpose == "message" {
			op = "communicate"
		}
		if release.purpose == "execution" {
			op = "execution_read"
		}
		return audit.s.authorizeCollaborationID(delegationExecutorContext(ctx), release.delegationID, op, audit.a)
	}
	id, _ := ctx.Value(conversationDeliverySourceKey{}).(string)
	return audit.s.authorizeCollaborationID(ctx, id, "delivery_read", audit.a)
}

func (audit *conversationSourceAudit) evidenceAuthority(ref sdk.ConversationRunReference) sdk.ConversationAuthority {
	if audit.evidenceOwner != nil {
		return *audit.evidenceOwner
	}
	return audit.a
}

func releasedEvidenceAuthority(ctx context.Context, ref sdk.ConversationRunReference, reader sdk.ConversationAuthority) sdk.ConversationAuthority {
	if release, ok := ctx.Value(conversationSourceReleaseKey{}).(conversationSourceRelease); ok && release.reader == reader {
		for _, root := range release.roots {
			if sourcePrefixContains(root, ref) {
				if original, ok := release.origins[root]; ok {
					return original
				}
				return release.producer
			}
		}
	}
	return reader
}

func (s *conversationCollaborationUseCases) sharedEvidenceAuthority(ctx context.Context, ref sdk.ConversationRunReference, a sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	ctx, err := s.publishedReferenceContext(ctx, ref, a)
	if err != nil {
		return a, err
	}
	if producer := releasedEvidenceAuthority(ctx, ref, a); producer != a {
		return producer, nil
	}
	audit := s.sourceAudit(a)
	releaseCtx, found, err := audit.publishedSourceContext(ctx, ref)
	if err != nil {
		return a, err
	}
	if found {
		return releasedEvidenceAuthority(releaseCtx, ref, a), nil
	}
	return a, nil
}

func (s *conversationCollaborationUseCases) delegationContractSourceContext(ctx context.Context, d sdk.ConversationDelegation, a sdk.ConversationAuthority) (context.Context, error) {
	if contracts := s.repositoryCapabilities().sources.contracts; contracts != nil {
		record, err := contracts.ConversationContractPublicationRecord(ctx, d.ID, max(1, d.AgreementRevision), a)
		if err != nil {
			return ctx, err
		}
		if record.Agreement.Revision != max(1, d.AgreementRevision) {
			return ctx, conversationFailure("forbidden", "contract_sources_unverified")
		}
		return context.WithValue(ctx, conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "contract", delegationID: d.ID, roots: directContractSourceReferences(record)}), nil
	}
	if d.OwnerUserID == "" {
		return ctx, nil
	}
	repo := s.repositoryCapabilities().collaboration.delegationExecution
	if repo == nil {
		if d.OwnerUserID == a.UserID {
			return ctx, nil
		}
		return ctx, conversationFailure("unavailable", "delegation_execution_unavailable")
	}
	subjects, err := repo.ConversationDelegationAuthorities(ctx, d.ID, a)
	if err != nil {
		return ctx, err
	}
	refs := append([]sdk.ConversationRunReference{}, d.Requirements.Sources...)
	if d.BriefSource != nil {
		refs = append(refs, *d.BriefSource)
	}
	if d.InputSource != nil {
		refs = append(refs, *d.InputSource)
	}
	for _, edge := range d.Dependencies {
		if edge.Source != nil {
			refs = append(refs, *edge.Source)
		}
		if edge.InputSource != nil {
			refs = append(refs, *edge.InputSource)
		}
	}
	if s.repositoryCapabilities().sources.releases != nil {
		return context.WithValue(ctx, conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "contract", delegationID: d.ID, roots: refs}), nil
	}
	return s.sourceReleaseContext(ctx, "contract", d.ID, subjects.Issuer, a, refs)
}

func (s *conversationCollaborationUseCases) delegationDeliverySourceContext(ctx context.Context, d sdk.ConversationDelegation, a sdk.ConversationAuthority) (context.Context, error) {
	ctx = deliverySourceContext(ctx, d.ID)
	if d.ExecutionSubject == nil {
		return ctx, nil
	}
	if s.repositoryCapabilities().sources.releases != nil {
		record := sdk.ConversationDeliveryRecord{}
		if d.Delivery != nil {
			record.Delivery = *d.Delivery
		}
		if d.Verification != nil {
			record.Verification = *d.Verification
		}
		return context.WithValue(ctx, conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "delivery", delegationID: d.ID, roots: record.SourceReferences()}), nil
	}
	repo := s.repositoryCapabilities().collaboration.delegationExecution
	if repo == nil {
		if d.ExecutionSubject.UserID == a.UserID {
			return ctx, nil
		}
		return ctx, conversationFailure("unavailable", "delegation_execution_unavailable")
	}
	subjects, err := repo.ConversationDelegationAuthorities(ctx, d.ID, a)
	if err != nil {
		return ctx, err
	}
	refs := []sdk.ConversationRunReference{}
	if d.Delivery != nil {
		refs = append(refs, d.Delivery.Evidence...)
		for _, claim := range d.Delivery.Conditions {
			for _, ref := range claim.Receipts {
				refs = append(refs, sdk.ConversationRunReference{ConversationID: ref.ConversationID, RunID: ref.RunID, BeforeStep: ref.Step + 2})
			}
		}
	}
	if d.Verification != nil {
		if d.Verification.Source != nil && d.Verification.ActorID == subjects.Executor.UserID {
			refs = append(refs, *d.Verification.Source)
		}
		for _, check := range d.Verification.Checks {
			for _, ref := range check.Receipts {
				refs = append(refs, sdk.ConversationRunReference{ConversationID: ref.ConversationID, RunID: ref.RunID, BeforeStep: ref.Step + 2})
			}
		}
	}
	return s.sourceReleaseContext(ctx, "delivery", d.ID, subjects.Executor, a, refs)
}

// Validate a new submission before publishing anything. The current submitter
// must own every root; immutable provenance chooses its original proof role.
// Accept/review paths instead use the already recorded executor and releases.
func (s *conversationCollaborationUseCases) proposedDeliverySourceContext(ctx context.Context, d sdk.ConversationDelegation, delivery *sdk.ConversationDelegationDelivery, a sdk.ConversationAuthority) (context.Context, error) {
	if delivery == nil {
		return ctx, nil
	}
	refs := append([]sdk.ConversationRunReference{}, delivery.Evidence...)
	for _, condition := range delivery.Conditions {
		for _, ref := range condition.Receipts {
			if ref.Step < 0 || ref.Step > 255 {
				return ctx, conversationFailure("bad_request", "result_reference_invalid")
			}
			refs = append(refs, sdk.ConversationRunReference{ConversationID: ref.ConversationID, RunID: ref.RunID, BeforeStep: ref.Step + 2})
		}
	}
	return s.sourceReleaseContext(ctx, "delivery", d.ID, a, a, mergeConversationSources(refs))
}

func (s *conversationCollaborationUseCases) messageSourceContext(ctx context.Context, m sdk.ConversationAgentMessage, a sdk.ConversationAuthority) (context.Context, error) {
	if m.Source == nil || m.SenderUserID == "" {
		return ctx, nil
	}
	producer := sdk.ConversationAuthority{Known: true, RuntimeID: a.RuntimeID, TenantID: a.TenantID, UserID: m.SenderUserID, RoleKey: m.SenderRoleKey}
	return s.sourceReleaseContext(ctx, "message", m.DelegationID, producer, a, []sdk.ConversationRunReference{*m.Source})
}
