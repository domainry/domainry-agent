package application

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

type sourceAuthorityBatchProbe struct {
	persistence.ConversationRepository
	authority                           sdk.ConversationAuthority
	batchCalls, batchItems, singleCalls int
}

func (p *sourceAuthorityBatchProbe) ConversationSourceAuthority(context.Context, sdk.ConversationRunReference, sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	p.singleCalls++
	return p.authority, nil
}

func (p *sourceAuthorityBatchProbe) ConversationSourceAuthorities(_ context.Context, queries []dataaccess.ConversationSourceAuthorityQuery) ([]dataaccess.ConversationSourceAuthorityResult, error) {
	p.batchCalls++
	p.batchItems += len(queries)
	results := make([]dataaccess.ConversationSourceAuthorityResult, len(queries))
	for index, query := range queries {
		results[index] = dataaccess.ConversationSourceAuthorityResult{Query: query, Authority: p.authority}
	}
	return results, nil
}

func TestSourceReleaseBatchesImmutableAuthorityLookup(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("roots_%d", count), func(t *testing.T) {
			authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "owner", RoleKey: "owner"}
			probe := &sourceAuthorityBatchProbe{authority: authority}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: probe, sourceAuthorities: probe}})
			roots := make([]sdk.ConversationRunReference, count)
			for index := range roots {
				roots[index] = sdk.ConversationRunReference{ConversationID: fmt.Sprintf("conversation-%d", index), RunID: fmt.Sprintf("run-%d", index)}
			}
			if _, err := service.sourceReleaseContext(t.Context(), "contract", "", authority, authority, roots); err != nil || probe.batchCalls != 1 || probe.batchItems != count || probe.singleCalls != 0 {
				t.Fatalf("count=%d err=%v batch_calls=%d batch_items=%d single_calls=%d", count, err, probe.batchCalls, probe.batchItems, probe.singleCalls)
			}
		})
	}
}

func TestCurrentRoleExecutionReleasePreservesOnlyTheAlreadyVerifiedDelegationReadScope(t *testing.T) {
	owner := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "owner", RoleKey: "owner-role"}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: owner.RuntimeID}})
	root := sdk.ConversationRunReference{ConversationID: "original", RunID: "run"}
	for _, test := range []struct {
		name, purpose, delegation, existingScope, want string
	}{
		{"verified own shared execution", "execution", "delegation", "delegation", "delegation"},
		{"raw collaboration receipt", "execution", "delegation", "", ""},
		{"different delegation scope", "execution", "delegation", "another-delegation", ""},
		{"prospective execution publication", "execution", "", "delegation", ""},
		{"prospective contract", "contract", "delegation", "delegation", ""},
		{"message is not execution publication", "message", "delegation", "delegation", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, err := s.sourceReleaseContext(deliverySourceContext(t.Context(), test.existingScope), test.purpose, test.delegation, owner, owner, []sdk.ConversationRunReference{root})
			if err != nil || releasedSourcePurpose(ctx) != test.want || releasedEvidenceAuthority(ctx, root, owner) != owner {
				t.Fatal("verified source reading scope was lost or manufactured", releasedSourcePurpose(ctx), err)
			}
			if release, ok := ctx.Value(conversationSourceReleaseKey{}).(conversationSourceRelease); !ok || release.active {
				t.Fatal("same-role reading manufactured a cross-subject sharing grant")
			}
		})
	}
}

func TestSourceReleaseUsesProducerOnlyForImmutableEvidenceAndKeepsActualDataReader(t *testing.T) {
	producer := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "producer", RoleKey: "producer-role"}
	reader := producer
	reader.UserID, reader.RoleKey = "reader", "reader-role"
	owner := sdk.ConversationRunReference{ConversationID: "producer", RunID: "run", BeforeStep: 2}
	policy := &executionBindingTestPolicy{deniedRole: "denied-role"}
	availability := &deliveryArtifactPolicy{denied: map[string]bool{}, disabled: map[string]bool{}}
	definition, _ := personalResultReadDefinition("calculate")
	args := `{"operation":"expression","expression":"0.1 + 0.2"}`
	value, err := calculateConversation(calculationInput{Operation: "expression", Expression: "0.1 + 0.2"})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(value)
	now := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC)
	record := persistence.ConversationToolExecution{State: "completed", Definition: definition, Call: sdk.ConversationToolCall{ID: "call", Name: "calculate", Arguments: args}, Result: &sdk.ConversationToolResult{Status: "completed", Content: raw}, IdempotencyKey: "original", CreatedAt: now, UpdatedAt: now}
	repo := &personalReceiptRepository{a: producer, record: record}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, repo: repo, options: ConversationOptions{CollaborationAuthorizer: policy, PersonalAuthorizer: availability, ToolAvailability: availability}}})
	ctx, err := s.sourceReleaseContext(t.Context(), "contract", "", producer, reader, []sdk.ConversationRunReference{owner})
	if err != nil {
		t.Fatal(err)
	}
	audit := s.sourceAudit(reader)
	audit.evidenceOwner = &producer
	if handled, err := audit.deliveryPersonalToolResult(ctx, owner, record); !handled || err != nil || repo.reads != 1 || audit.a != reader {
		t.Fatal("released calculation was not independently checked with the real reader", handled, err, repo.reads)
	}
	policy.deniedRole = producer.RoleKey
	if err := audit.authorizeReleasedSourceRead(ctx); !collaborationDenied(err) {
		t.Fatal("revoked producer sharing permission survived", err)
	}
	other := reader
	other.UserID = "unrelated"
	if err := s.sourceAudit(other).authorizeReleasedSourceRead(ctx); !collaborationDenied(err) {
		t.Fatal("source scope could be reused by a different reader", err)
	}
}

type sameUserRoleSourceGraph struct {
	persistence.ConversationRepository
	snapshots map[string]persistence.ConversationSourceSnapshot
	reads     map[string][]sdk.ConversationAuthority
}

type publisherRoleSourceGraph struct {
	sameUserRoleSourceGraph
	persistence.ConversationCollaborationRepository
	release persistence.ConversationSourceRelease
	extra   []persistence.ConversationSourceRelease
}

func (r *publisherRoleSourceGraph) ConversationDelegation(context.Context, string, sdk.ConversationAuthority) (sdk.ConversationDelegation, error) {
	return sdk.ConversationDelegation{ID: r.release.DelegationID, OwnerUserID: r.release.Producer.UserID}, nil
}

func (r *publisherRoleSourceGraph) ConversationSourceReleases(context.Context, sdk.ConversationRunReference, sdk.ConversationAuthority) ([]persistence.ConversationSourceRelease, error) {
	return append([]persistence.ConversationSourceRelease{r.release}, r.extra...), nil
}

func TestSourceReleasePersistentPublisherRoleRecheckedSeparatelyFromOriginalProof(t *testing.T) {
	reader := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
	publisher, original := reader, reader
	publisher.RoleKey, original.RoleKey = "publishing-role", "old-proof-role"
	root := sdk.ConversationRunReference{ConversationID: "source", RunID: "old-run", BeforeStep: 2}
	r := &publisherRoleSourceGraph{release: persistence.ConversationSourceRelease{DelegationID: "delegation", Purpose: "contract", Reference: root, Producer: original, Publisher: &publisher}}
	r.snapshots = map[string]persistence.ConversationSourceSnapshot{root.RunID: {Authority: original}}
	r.reads = map[string][]sdk.ConversationAuthority{}
	policy := &executionBindingTestPolicy{deniedRole: "revoked"}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, repo: r, options: ConversationOptions{CollaborationAuthorizer: policy}}})
	ctx, found, err := s.sourceAudit(reader).publishedSourceContext(t.Context(), root)
	if err != nil || !found || releasedEvidenceAuthority(ctx, root, reader) != original {
		t.Fatal("publisher replaced immutable proof identity", found, err)
	}
	for _, role := range []string{publisher.RoleKey, original.RoleKey} {
		policy.deniedRole = role
		if _, found, err := s.sourceAudit(reader).publishedSourceContext(t.Context(), root); found || !collaborationDenied(err) {
			t.Fatal("revoked publication role survived persisted release", role, found, err)
		}
		if err := s.sourceAudit(reader).authorizeReleasedSourceRead(ctx); !collaborationDenied(err) {
			t.Fatal("publisher was lost after creating a reading context", role, err)
		}
	}
	policy.deniedRole = "revoked"
	r.release.Publisher = nil
	if _, found, err := s.sourceAudit(reader).publishedSourceContext(t.Context(), root); found || !collaborationDenied(err) {
		t.Fatal("an unknown legacy publisher granted access", found, err)
	}
	known := r.release
	known.Publisher = &publisher
	r.extra = []persistence.ConversationSourceRelease{known}
	if _, found, err := s.sourceAudit(reader).publishedSourceContext(t.Context(), root); err != nil || !found {
		t.Fatal("explicit publication did not restore an unverified legacy source", found, err)
	}
	policy.deniedRole = publisher.RoleKey
	if _, found, err := s.sourceAudit(reader).publishedSourceContext(t.Context(), root); found || !collaborationDenied(err) {
		t.Fatal("legacy row bypassed a known publisher's revocation", found, err)
	}
}

func TestOwnRoleDeliveryPublicationRequiresCurrentPublisherAndReaderPermission(t *testing.T) {
	actor := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "original-executor"}
	reader := actor
	reader.RoleKey = "later-manager"
	root := sdk.ConversationRunReference{ConversationID: "execution", RunID: "delivering-run", BeforeStep: 2}
	r := &publisherRoleSourceGraph{release: persistence.ConversationSourceRelease{DelegationID: "delegation", Purpose: "delivery", Reference: root, Producer: actor, Publisher: &actor}}
	r.snapshots = map[string]persistence.ConversationSourceSnapshot{root.RunID: {Authority: actor}}
	r.reads = map[string][]sdk.ConversationAuthority{}
	policy := &executionBindingTestPolicy{deniedRole: "revoked"}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: actor.RuntimeID, repo: r, options: ConversationOptions{CollaborationAuthorizer: policy}}})
	ctx := context.WithValue(t.Context(), conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "delivery", delegationID: r.release.DelegationID, roots: []sdk.ConversationRunReference{root}})
	granted, err := s.publishedReferenceContext(ctx, root, reader)
	if err != nil || releasedEvidenceAuthority(granted, root, reader) != actor {
		t.Fatal("submitted own-role delivery lost its actual publisher", err)
	}
	for _, revoked := range []sdk.ConversationAuthority{actor, reader} {
		policy.deniedRole = revoked.RoleKey
		if _, err := s.publishedReferenceContext(ctx, root, reader); !collaborationDenied(err) {
			t.Fatal("persisted delivery proof bypassed current role withdrawal", revoked, err)
		}
		if err := s.sourceAudit(reader).authorizeReleasedSourceRead(granted); !collaborationDenied(err) {
			t.Fatal("read context retained withdrawn publication rights", revoked, err)
		}
	}
	policy.deniedRole = "revoked"
	r.release.Publisher = nil
	if _, err := s.publishedReferenceContext(ctx, root, reader); !collaborationDenied(err) {
		t.Fatal("an unknown publisher authorized the later reading role", err)
	}
	if _, err := s.publishedReferenceContext(ctx, root, actor); err != nil {
		t.Fatal("missing publication removed ordinary exact-role source access", err)
	}
}

func TestPublishedSourceContextUsesExactPublicationPurposeAndActualRole(t *testing.T) {
	reader := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
	original, publisher, admitted := reader, reader, reader
	original.RoleKey, publisher.RoleKey, admitted.RoleKey = "old-proof", "actual-publisher", "admission-role"
	root := sdk.ConversationRunReference{ConversationID: "source", RunID: "old-run", BeforeStep: 2}
	r := &publisherRoleSourceGraph{release: persistence.ConversationSourceRelease{DelegationID: "delegation", Purpose: "delivery", Reference: root, Producer: original}}
	r.snapshots = map[string]persistence.ConversationSourceSnapshot{root.RunID: {Authority: original}}
	r.reads = map[string][]sdk.ConversationAuthority{}
	policy := &executionBindingTestPolicy{deniedRole: admitted.RoleKey}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, repo: r, options: ConversationOptions{CollaborationAuthorizer: policy}}})
	ctx := context.WithValue(t.Context(), conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "delivery", delegationID: r.release.DelegationID, roots: []sdk.ConversationRunReference{root}})
	if _, err := s.publishedReferenceContext(ctx, root, reader); !collaborationDenied(err) {
		t.Fatal("persisted context inferred an unknown publisher from admission", err)
	}
	known := r.release
	known.Publisher, known.Purpose = &publisher, "contract"
	r.extra = []persistence.ConversationSourceRelease{known}
	if _, err := s.publishedReferenceContext(ctx, root, reader); !collaborationDenied(err) {
		t.Fatal("a contract grant replaced a delivery publication", err)
	}
	r.extra[0].Purpose = "delivery"
	resolved, err := s.publishedReferenceContext(ctx, root, reader)
	if err != nil || releasedEvidenceAuthority(resolved, root, reader) != original {
		t.Fatal("frozen admission role replaced the actual publisher", err)
	}
	policy.deniedRole = publisher.RoleKey
	if _, err := s.publishedReferenceContext(ctx, root, reader); !collaborationDenied(err) {
		t.Fatal("persisted context bypassed publication-role revocation", err)
	}
	policy.deniedRole = admitted.RoleKey
	r.extra[0].DelegationID = "another-delegation"
	if _, err := s.publishedReferenceContext(ctx, root, reader); !collaborationDenied(err) {
		t.Fatal("another delegation replaced the required publication", err)
	}
}

func (r *sameUserRoleSourceGraph) ConversationSourceSnapshot(_ context.Context, ref sdk.ConversationRunReference, a sdk.ConversationAuthority) (persistence.ConversationSourceSnapshot, error) {
	r.reads[ref.RunID] = append(r.reads[ref.RunID], a)
	return r.snapshots[ref.RunID], nil
}

func (r *sameUserRoleSourceGraph) ConversationSourceAuthority(_ context.Context, ref sdk.ConversationRunReference, _ sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	snapshot, ok := r.snapshots[ref.RunID]
	if !ok {
		return sdk.ConversationAuthority{}, conversationFailure("not_found", "run_not_found")
	}
	return snapshot.Authority, nil
}

func (r *sameUserRoleSourceGraph) ConversationSourceAuthorities(_ context.Context, queries []dataaccess.ConversationSourceAuthorityQuery) ([]dataaccess.ConversationSourceAuthorityResult, error) {
	results := make([]dataaccess.ConversationSourceAuthorityResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
		snapshot, ok := r.snapshots[query.Reference.RunID]
		if !ok {
			results[index].Err = conversationFailure("not_found", "run_not_found")
			continue
		}
		results[index].Authority = snapshot.Authority
	}
	return results, nil
}

func TestSourceReleaseSameUserGraphRestoresEachRunsOriginalRoleWithoutWideningScope(t *testing.T) {
	reader := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "same-user", RoleKey: "reader-role"}
	producer := reader
	producer.RoleKey = "professional-role"
	root := sdk.ConversationRunReference{ConversationID: "delivery", RunID: "professional-run", BeforeStep: 3}
	input := sdk.ConversationRunReference{ConversationID: "contract", RunID: "issuer-run", BeforeStep: 2}
	repo := &sameUserRoleSourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{
		root.RunID:  {Authority: producer, StepSources: []persistence.ConversationStepSources{{Step: 0, Sources: []sdk.ConversationRunReference{input}}}},
		input.RunID: {Authority: reader},
	}, reads: map[string][]sdk.ConversationAuthority{}}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, repo: repo, options: ConversationOptions{CollaborationAuthorizer: &executionBindingTestPolicy{deniedRole: "unassigned-role"}}}})
	ctx, err := s.sourceReleaseContext(t.Context(), "contract", "", producer, reader, []sdk.ConversationRunReference{root})
	if err != nil {
		t.Fatal(err)
	}
	audit := s.sourceAudit(reader)
	if _, err := audit.run(ctx, root); err != nil {
		t.Fatal(err)
	}
	reads := repo.reads[input.RunID]
	if len(reads) != 2 || reads[0] != producer || reads[1] != reader || audit.a != reader {
		t.Fatal("producer role propagated into the issuer's own source run", reads)
	}
	old := reader
	old.RoleKey = "older-role"
	repo.snapshots[input.RunID] = persistence.ConversationSourceSnapshot{Authority: old}
	if _, err := s.sourceAudit(reader).run(ctx, root); err != nil {
		t.Fatal("trusted inherited source could not be shared under its currently authorized original role", err)
	}
	// The inherited grant is created only while walking a server-owned parent.
	direct := s.sourceAudit(reader)
	direct.evidenceOwner = &producer
	if _, err := direct.run(ctx, input); !collaborationDenied(err) {
		t.Fatal("a shared root authorized an unrelated direct reference", err)
	}
	for _, change := range []string{"unassigned-role", "wrong-user", "wrong-tenant"} {
		t.Run(change, func(t *testing.T) {
			original := reader
			switch change {
			case "unassigned-role":
				original.RoleKey = "unassigned-role"
			case "wrong-user":
				original.UserID = "unrelated"
			case "wrong-tenant":
				original.TenantID = "foreign"
			}
			repo.snapshots[input.RunID] = persistence.ConversationSourceSnapshot{Authority: original}
			if _, err := s.sourceAudit(reader).run(ctx, root); !collaborationDenied(err) {
				t.Fatal("source traversal used a revoked or foreign proof identity", change, err)
			}
		})
	}
}

func TestSourceReleaseFirstSharingOfMixedOldRoleRootsUsesEachImmutableAuthority(t *testing.T) {
	reader := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "same-user", RoleKey: "current-role"}
	first, second := reader, reader
	first.RoleKey, second.RoleKey = "old-report-role", "old-analysis-role"
	refs := []sdk.ConversationRunReference{{ConversationID: "report", RunID: "old-report", BeforeStep: 3}, {ConversationID: "analysis", RunID: "old-analysis", BeforeStep: 2}, {ConversationID: "current", RunID: "current-run", BeforeStep: 1}}
	repo := &sameUserRoleSourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{
		refs[0].RunID: {Authority: first}, refs[1].RunID: {Authority: second}, refs[2].RunID: {Authority: reader},
	}, reads: map[string][]sdk.ConversationAuthority{}}
	policy := &executionBindingTestPolicy{deniedRole: "unassigned-role"}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, repo: repo, options: ConversationOptions{CollaborationAuthorizer: policy}}})
	ctx, err := s.sourceReleaseContext(t.Context(), "contract", "", reader, reader, refs)
	if err != nil {
		t.Fatal(err)
	}
	for i, original := range []sdk.ConversationAuthority{first, second, reader} {
		if got := releasedEvidenceAuthority(ctx, refs[i], reader); got != original {
			t.Fatal("mixed root inherited the publisher's current role", i, got)
		}
		if _, err := s.sourceAudit(reader).run(ctx, refs[i]); err != nil {
			t.Fatal(err)
		}
		if reads := repo.reads[refs[i].RunID]; len(reads) != 1 || reads[0] != original {
			t.Fatal("root did not use its own immutable proof identity", i, reads)
		}
	}
	outside := refs[0]
	outside.BeforeStep++
	if got := releasedEvidenceAuthority(ctx, outside, reader); got != reader {
		t.Fatal("old role scope expanded beyond its submitted prefix", got)
	}
	for _, revoked := range []sdk.ConversationAuthority{first, second, reader} {
		policy.deniedRole = revoked.RoleKey
		if _, err := s.sourceReleaseContext(t.Context(), "contract", "", reader, reader, refs); !collaborationDenied(err) {
			t.Fatal("first sharing ignored a revoked publisher or original role", revoked, err)
		}
		if err := s.sourceAudit(reader).authorizeReleasedSourceRead(ctx); !collaborationDenied(err) {
			t.Fatal("an existing mixed-role context retained a revoked grant", revoked, err)
		}
	}
	policy.deniedRole = "unassigned-role"
	for _, change := range []string{"user", "tenant", "runtime", "unknown"} {
		foreign := first
		switch change {
		case "user":
			foreign.UserID = "unrelated"
		case "tenant":
			foreign.TenantID = "unrelated"
		case "runtime":
			foreign.RuntimeID = "unrelated"
		case "unknown":
			foreign.Known = false
		}
		repo.snapshots[refs[0].RunID] = persistence.ConversationSourceSnapshot{Authority: foreign}
		if _, err := s.sourceReleaseContext(t.Context(), "contract", "", reader, reader, refs); !collaborationDenied(err) {
			t.Fatal("source authority port supplied an untrusted root identity", change, err)
		}
	}
}

func TestSourceReleaseCurrentRoleRootCanFirstShareInheritedOldRoleWithoutGrantingRawScope(t *testing.T) {
	reader := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "same-user", RoleKey: "current-role"}
	old := reader
	old.RoleKey = "old-role"
	root := sdk.ConversationRunReference{ConversationID: "current", RunID: "current-run", BeforeStep: 2}
	inherited := sdk.ConversationRunReference{ConversationID: "old", RunID: "old-run", BeforeStep: 2}
	repo := &sameUserRoleSourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{
		root.RunID: {Authority: reader, StepSources: []persistence.ConversationStepSources{{Sources: []sdk.ConversationRunReference{inherited}}}}, inherited.RunID: {Authority: old},
	}, reads: map[string][]sdk.ConversationAuthority{}}
	policy := &executionBindingTestPolicy{deniedRole: "unassigned-role"}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, repo: repo, options: ConversationOptions{CollaborationAuthorizer: policy}}})
	ctx, err := s.sourceReleaseContext(t.Context(), "contract", "", reader, reader, []sdk.ConversationRunReference{root})
	if err != nil {
		t.Fatal(err)
	}
	if releasedSourcePurpose(ctx) != "" || releasedEvidenceAuthority(ctx, inherited, reader) != reader {
		t.Fatal("current-role root granted an independent read scope before inherited authorization")
	}
	if _, err := s.sourceAudit(reader).run(ctx, root); err != nil {
		t.Fatal("same-role root could not introduce its old-role provenance", err)
	}
	reads := repo.reads[inherited.RunID]
	if len(reads) != 2 || reads[0] != reader || reads[1] != old {
		t.Fatal("inherited original role was not restored", reads)
	}
	policy.deniedRole = old.RoleKey
	if _, err := s.sourceAudit(reader).run(ctx, root); !collaborationDenied(err) {
		t.Fatal("old-role first sharing ignored current original-role denial", err)
	}
	policy.deniedRole = reader.RoleKey
	if _, err := s.sourceAudit(reader).run(ctx, root); !collaborationDenied(err) {
		t.Fatal("inherited first sharing ignored the current publisher's sharing denial", err)
	}
	if err := s.sourceAudit(reader).authorizeReleasedSourceRead(ctx); err != nil {
		t.Fatal("inactive same-role provenance introduced an unrelated sharing requirement", err)
	}
}

func TestSourceReleasePrefixCannotExpandToUnpublishedRunOrSteps(t *testing.T) {
	reader := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader"}
	producer := reader
	producer.UserID = "producer"
	root := sdk.ConversationRunReference{ConversationID: "source", RunID: "run", BeforeStep: 3}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, options: ConversationOptions{CollaborationAuthorizer: sharingSubjectTestPolicy{}}}})
	ctx, err := s.sourceReleaseContext(t.Context(), "contract", "", producer, reader, []sdk.ConversationRunReference{root})
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []sdk.ConversationRunReference{{ConversationID: "source", RunID: "run", BeforeStep: 0}, {ConversationID: "source", RunID: "run", BeforeStep: 4}, {ConversationID: "other", RunID: "run", BeforeStep: 2}, {ConversationID: "source", RunID: "other", BeforeStep: 2}} {
		if got := releasedEvidenceAuthority(ctx, ref, reader); got != reader {
			t.Fatal("unpublished evidence acquired producer's record ownership", ref, got)
		}
	}
	if got := releasedEvidenceAuthority(ctx, sdk.ConversationRunReference{ConversationID: "source", RunID: "run", BeforeStep: 2}, reader); got != producer {
		t.Fatal("published prefix did not locate producer's evidence", got)
	}
	foreign := producer
	foreign.TenantID = "other-tenant"
	if _, err := s.sourceReleaseContext(t.Context(), "contract", "", foreign, reader, []sdk.ConversationRunReference{root}); !collaborationDenied(err) {
		t.Fatal("cross-tenant source release admitted", err)
	}
	foreign.UserID = reader.UserID
	if _, err := s.sourceReleaseContext(t.Context(), "contract", "", foreign, reader, []sdk.ConversationRunReference{root}); !collaborationDenied(err) {
		t.Fatal("same user bypassed source tenant boundary", err)
	}
}

func TestSourceReleaseSameUserDifferentRolesPreservesOriginalProofAndCurrentReader(t *testing.T) {
	producer := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "same-user", RoleKey: "professional-role"}
	reader := producer
	reader.RoleKey = "reader-role"
	policy := &executionBindingTestPolicy{deniedRole: "unassigned-role"}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, options: ConversationOptions{CollaborationAuthorizer: policy}}})
	root := sdk.ConversationRunReference{ConversationID: "source", RunID: "run", BeforeStep: 3}
	ctx, err := s.sourceReleaseContext(t.Context(), "contract", "", producer, reader, []sdk.ConversationRunReference{root})
	if err != nil {
		t.Fatal(err)
	}
	if releasedSourcePurpose(ctx) == "" || releasedEvidenceAuthority(ctx, root, reader) != producer {
		t.Fatal("same user's different role lost original proof identity")
	}
	if err := s.sourceAudit(reader).authorizeReleasedSourceRead(ctx); err != nil {
		t.Fatal(err)
	}
	wrongRole := reader
	wrongRole.RoleKey = "other-role"
	if err := s.sourceAudit(wrongRole).authorizeReleasedSourceRead(ctx); !collaborationDenied(err) {
		t.Fatal("server read context could be reused under another role", err)
	}
	message := sdk.ConversationAgentMessage{SenderUserID: producer.UserID, SenderRoleKey: producer.RoleKey, Source: &root}
	messageCtx, err := s.messageSourceContext(t.Context(), message, reader)
	if err != nil || releasedEvidenceAuthority(messageCtx, root, reader) != producer {
		t.Fatal("same-user message discarded the sender role", err)
	}
	policy.deniedRole = producer.RoleKey
	if err := s.sourceAudit(reader).authorizeReleasedSourceRead(ctx); !collaborationDenied(err) {
		t.Fatal("same user bypassed revoked producer sharing", err)
	}
	if _, err := s.messageSourceContext(t.Context(), message, reader); !collaborationDenied(err) {
		t.Fatal("same-user sender role revocation was ignored", err)
	}
}
