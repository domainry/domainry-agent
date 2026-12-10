package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
)

const unavailableHistory = "这条历史回复的资料来源当前无法验证，内容暂不提供。"

type sourceAuditEntry struct {
	roots []agentsdk.ConversationRunReference
	err   error
}

type sourceSnapshotEntry struct {
	snapshot persistence.ConversationSourceSnapshot
	err      error
}

type sourceSnapshotKey struct {
	reference agentsdk.ConversationRunReference
	authority agentsdk.ConversationAuthority
}

type sourceLedgerKey struct {
	conversationID string
	runID          string
}

// Explicit cross-agent releases retain their own current sharing/resource
// boundary. This audit is not used for ordinary owner history, model inputs,
// tool preflight or event pages. Its cache never outlives one scoped read.
type conversationSourceAudit struct {
	collaboration    map[string]agentsdk.ConversationCollaborationAccess
	catalog          map[string]conversationCompiledTool
	catalogErr       error
	catalogLoaded    bool
	s                conversationSourceAuditDependencies
	state            *conversationUseCaseState
	a                agentsdk.ConversationAuthority
	cache            map[string]sourceAuditEntry
	reading          map[agentsdk.ConversationRunReference]bool
	records          map[string]bool
	conversationID   string                          // model consumer; empty only for explicit user reads
	evidenceOwner    *agentsdk.ConversationAuthority // immutable ledger routing only
	productReads     map[string][]agentsdk.ConversationRunReference
	preloaded        map[sourceSnapshotKey]sourceSnapshotEntry
	contracts        map[dataaccess.ConversationContractPublicationQuery]dataaccess.ConversationContractPublicationResult
	releases         map[dataaccess.ConversationSourceReleaseQuery]dataaccess.ConversationSourceReleaseResult
	authorityResults conversationSourceAuthorityCache
	authorities      map[sourceLedgerKey]agentsdk.ConversationAuthority
	toolRecords      map[string]sourceToolAuthorizationEntry
	images           map[string][]byte
}

func (s *conversationContextUseCases) sourceAudit(a agentsdk.ConversationAuthority, conversationID ...string) *conversationSourceAudit {
	consumer := ""
	if len(conversationID) > 0 {
		consumer = conversationID[0]
	}
	return &conversationSourceAudit{collaboration: map[string]agentsdk.ConversationCollaborationAccess{}, s: s.conversationContextUseCasesDependencies, state: s.conversationUseCaseState, a: a, conversationID: consumer, cache: map[string]sourceAuditEntry{}, reading: map[agentsdk.ConversationRunReference]bool{}, records: map[string]bool{}, productReads: map[string][]agentsdk.ConversationRunReference{}, preloaded: map[sourceSnapshotKey]sourceSnapshotEntry{}, contracts: map[dataaccess.ConversationContractPublicationQuery]dataaccess.ConversationContractPublicationResult{}, releases: map[dataaccess.ConversationSourceReleaseQuery]dataaccess.ConversationSourceReleaseResult{}, authorityResults: conversationSourceAuthorityCache{}, authorities: map[sourceLedgerKey]agentsdk.ConversationAuthority{}, toolRecords: map[string]sourceToolAuthorizationEntry{}, images: map[string][]byte{}}
}

// conversationSourceAuditDependencies is the explicit cross-use-case port for
// immutable source verification. The audit cannot retain the concrete use-case
// graph, composition lifecycle, or mutable state; persistence/configuration is
// injected separately through conversationUseCaseState.
type conversationSourceAuditDependencies interface {
	ConversationDelegationExecutions(context.Context, string, agentsdk.ConversationAuthority) ([]agentsdk.ConversationExecutionPublication, error)
	Memories(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationMemory, error)
	artifactAccess(context.Context, agentsdk.ConversationAuthority, string, any) (persistence.ConversationArtifactRepository, error)
	artifactContent(context.Context, persistence.ConversationArtifactRecord, agentsdk.ConversationAuthority) (agentsdk.ConversationArtifactContent, error)
	authorize(agentsdk.ConversationAuthority) error
	authorizeCollaboration(context.Context, string, *agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) error
	authorizeCollaborationConversation(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeCollaborationConversationRecord(context.Context, agentsdk.Conversation, string, agentsdk.ConversationAuthority) error
	authorizeCollaborationID(context.Context, string, string, agentsdk.ConversationAuthority) error
	authorizeCollaborationTask(context.Context, agentsdk.ConversationTask, string, agentsdk.ConversationAuthority) error
	authorizeConversationRecord(context.Context, string, string, persistence.ConversationToolExecution, agentsdk.ConversationAuthority, map[string]conversationCompiledTool, map[string]bool, string) error
	authorizeConversationTool(context.Context, agentsdk.ConversationToolAuthorizer, agentsdk.ConversationToolRequest) (agentsdk.ConversationToolAuthorization, error)
	authorizeRegisteredConversationContextSources(context.Context, persistence.ConversationClaim, *agentsdk.ConversationContextManifest, []agentsdk.ConversationStepMessage, string, int) ([]agentsdk.ConversationRunReference, error)
	authorizeStoredToolResult(context.Context, agentsdk.ConversationToolRequest, agentsdk.ConversationToolResult) error
	beginSourceAuthorizationEvaluation(context.Context) (context.Context, func() error)
	checkConversationTaskCompletionSources(context.Context, agentsdk.ConversationTaskCompletionRecord, agentsdk.ConversationAuthority) error
	checkConversationTaskCompletionSourcesBatch(context.Context, []agentsdk.ConversationTaskCompletionRecord, agentsdk.ConversationAuthority) error
	collaborationAccess(context.Context, agentsdk.ConversationDelegation, agentsdk.ConversationAuthority) (agentsdk.ConversationCollaborationAccess, error)
	collaborationAuthorizationCollection(context.Context, []conversationCollaborationAuthorizationItem, agentsdk.ConversationAuthority) ([]agentsdk.ConversationCollaborationAuthorization, []error, error)
	collaborationRepository() (persistence.ConversationCollaborationRepository, error)
	conversationToolAvailable(context.Context, agentsdk.ConversationAuthority, string) (bool, error)
	delegationExecutionResultRecord(context.Context, string, agentsdk.ConversationResultReference, agentsdk.ConversationAuthority, *conversationSourceAudit) (persistence.ConversationToolExecution, error)
	delegationRunSourceContext(context.Context, agentsdk.ConversationRun, agentsdk.ConversationAuthority) (context.Context, error)
	delegationSourceResult(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority, agentsdk.ConversationAuthority, agentsdk.ConversationDelegationSourceRead, *conversationSourceAudit) (persistence.ConversationToolExecution, []agentsdk.ConversationRunReference, error)
	dependencyContractContext(context.Context, agentsdk.ConversationDependencyInput, agentsdk.ConversationAuthority) (context.Context, persistence.ConversationContractPublicationRecord, error)
	executionCatalog(context.Context, agentsdk.ConversationAuthority) ([]agentsdk.ConversationToolDefinition, map[string]conversationCompiledTool, error)
	externalCallContext(context.Context, time.Duration) (context.Context, context.CancelFunc)
	publishedReferenceContext(context.Context, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority) (context.Context, error)
	readConversationImage(context.Context, agentsdk.ConversationImageReference, agentsdk.ConversationAuthority) ([]byte, error)
	readDelegationExecution(context.Context, string, agentsdk.ConversationRunReference, agentsdk.ConversationAuthority, *conversationSourceAudit) (agentsdk.ConversationRun, error)
	sourceAccessContext(context.Context) (context.Context, context.CancelFunc)
	sourceAudit(agentsdk.ConversationAuthority, ...string) *conversationSourceAudit
	sourceAuthorityBatch(context.Context, []dataaccess.ConversationSourceAuthorityQuery) (context.Context, []dataaccess.ConversationSourceAuthorityResult, error)
	sourceEvaluationID(context.Context) uint64
	sourceReleaseContext(context.Context, string, string, agentsdk.ConversationAuthority, agentsdk.ConversationAuthority, []agentsdk.ConversationRunReference) (context.Context, error)
	trustedCollaborationTool(string) (agentsdk.ConversationToolDefinition, bool)
}

func (audit *conversationSourceAudit) preloadReleases(ctx context.Context, queries []dataaccess.ConversationSourceReleaseQuery) error {
	reader := audit.state.repositoryCapabilities().sources.releaseBatch
	if reader == nil || len(queries) == 0 {
		return nil
	}
	pending := make([]dataaccess.ConversationSourceReleaseQuery, 0, len(queries))
	seen := make(map[dataaccess.ConversationSourceReleaseQuery]bool, len(queries))
	for _, query := range queries {
		if _, loaded := audit.releases[query]; loaded || seen[query] {
			continue
		}
		seen[query] = true
		pending = append(pending, query)
	}
	if len(pending) == 0 {
		return nil
	}
	results, err := reader.ConversationSourceReleasesBatch(ctx, pending)
	if err != nil {
		return fmt.Errorf("read Conversation Source release batch: %w", err)
	}
	if len(results) != len(pending) {
		return conversationFailure("unavailable", "source_read_unavailable")
	}
	for index, result := range results {
		if result.Query != pending[index] {
			return conversationFailure("unavailable", "source_read_unavailable")
		}
		result.Releases = append([]persistence.ConversationSourceRelease(nil), result.Releases...)
		audit.releases[pending[index]] = result
	}
	return nil
}

// preloadPublicationMetadata resolves the whole frontier's immutable owners
// and visible publication candidates before per-reference policy evaluation.
// It does not grant access; publishedReferenceContext still validates every
// result under the exact scope. The collection prefetch only prevents that
// validation loop from issuing one authority/release query per reference.
func (audit *conversationSourceAudit) preloadPublicationMetadata(ctx context.Context, refs []agentsdk.ConversationRunReference) (context.Context, error) {
	if len(refs) == 0 {
		return ctx, nil
	}
	capabilities := audit.state.repositoryCapabilities().sources
	authorityReader := audit.state.sourceAuthorities
	if authorityReader == nil {
		authorityReader = capabilities.authorityBatch
	}
	releaseRefs := refs
	if authorityReader != nil {
		if existing, ok := ctx.Value(conversationSourceAuthorityCacheKey{}).(conversationSourceAuthorityCache); ok && len(existing) > 0 {
			for query, result := range existing {
				audit.authorityResults[query] = result
			}
		}
		ctx = context.WithValue(ctx, conversationSourceAuthorityCacheKey{}, audit.authorityResults)
		queries := make([]dataaccess.ConversationSourceAuthorityQuery, len(refs))
		for index, ref := range refs {
			queries[index] = dataaccess.ConversationSourceAuthorityQuery{Reference: ref, Authority: audit.a}
		}
		var err error
		var results []dataaccess.ConversationSourceAuthorityResult
		ctx, results, err = audit.s.sourceAuthorityBatch(ctx, queries)
		if err != nil {
			return ctx, fmt.Errorf("preload Conversation Source authority frontier: %w", err)
		}
		audit.authorityResults, _ = ctx.Value(conversationSourceAuthorityCacheKey{}).(conversationSourceAuthorityCache)
		releaseRefs = make([]agentsdk.ConversationRunReference, 0, len(refs))
		for index, result := range results {
			if result.Err == nil && result.Authority != audit.a {
				releaseRefs = append(releaseRefs, refs[index])
			}
		}
	}
	if capabilities.releaseBatch != nil && len(releaseRefs) > 0 {
		queries := make([]dataaccess.ConversationSourceReleaseQuery, len(releaseRefs))
		for index, ref := range releaseRefs {
			queries[index] = dataaccess.ConversationSourceReleaseQuery{Reference: ref, Reader: audit.a}
		}
		if err := audit.preloadReleases(ctx, queries); err != nil {
			return ctx, fmt.Errorf("preload Conversation Source release frontier: %w", err)
		}
	}
	return ctx, nil
}

// preload loads one authorization frontier in a single persistence batch.
// Snapshot reuse is deliberately narrower than authorization-result reuse:
// immutable bytes are keyed by locator plus evidence owner, while audit.cache
// still includes the complete publication and evaluation context.
func (audit *conversationSourceAudit) preload(ctx context.Context, refs []agentsdk.ConversationRunReference) error {
	if len(refs) == 0 {
		return nil
	}
	if audit.state.sourceSnapshots == nil {
		// Constructor-composed production services require this port. Keeping
		// nil as a no-op supports focused object tests that inject the single
		// repository directly without creating a fake batch implementation.
		return nil
	}
	queries := make([]dataaccess.ConversationSourceSnapshotQuery, 0, len(refs))
	keys := make([]sourceSnapshotKey, 0, len(refs))
	seen := make(map[sourceSnapshotKey]bool, len(refs))
	if len(audit.authorityResults) > 0 {
		ctx = context.WithValue(ctx, conversationSourceAuthorityCacheKey{}, audit.authorityResults)
	}
	for _, ref := range refs {
		if ref.BeforeStep < 0 || ref.BeforeStep > 257 {
			return conversationFailure("unavailable", "source_reference_invalid")
		}
		authority := audit.evidenceAuthority(ref)
		if audit.evidenceOwner == nil {
			resolved, err := audit.s.publishedReferenceContext(ctx, ref, audit.a)
			if err != nil {
				return err
			}
			if producer := releasedEvidenceAuthority(resolved, ref, audit.a); producer != audit.a {
				// Cross-authority publication checks carry per-reference context and
				// remain on the exact recursive path until the frontier scheduler is
				// able to batch by that complete context.
				continue
			}
		}
		key := sourceSnapshotKey{reference: ref, authority: authority}
		if _, loaded := audit.preloaded[key]; loaded || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
		queries = append(queries, dataaccess.ConversationSourceSnapshotQuery{Reference: ref, Authority: authority})
	}
	if len(queries) == 0 {
		return nil
	}
	results, err := audit.state.sourceSnapshots.ConversationSourceSnapshots(ctx, queries)
	if err != nil {
		return err
	}
	if len(results) != len(queries) {
		return conversationFailure("unavailable", "source_read_unavailable")
	}
	for index, result := range results {
		if result.Query != queries[index] {
			return conversationFailure("unavailable", "source_read_unavailable")
		}
		entry := sourceSnapshotEntry{snapshot: result.Snapshot, err: result.Err}
		audit.preloaded[keys[index]] = entry
		if result.Err == nil && sameConversationPrincipal(result.Snapshot.Authority, keys[index].authority) {
			audit.preloaded[sourceSnapshotKey{reference: keys[index].reference, authority: result.Snapshot.Authority}] = entry
		}
	}
	return nil
}

func (audit *conversationSourceAudit) preloadGraph(ctx context.Context, roots []agentsdk.ConversationRunReference) error {
	return newConversationSourceFrontier(audit).Preload(ctx, roots)
}

func mergeConversationSources(groups ...[]agentsdk.ConversationRunReference) []agentsdk.ConversationRunReference {
	set := map[agentsdk.ConversationRunReference]bool{}
	for _, group := range groups {
		for _, ref := range group {
			set[ref] = true
		}
	}
	out := make([]agentsdk.ConversationRunReference, 0, len(set))
	for ref := range set {
		out = append(out, ref)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ConversationID != out[j].ConversationID {
			return out[i].ConversationID < out[j].ConversationID
		}
		if out[i].RunID != out[j].RunID {
			return out[i].RunID < out[j].RunID
		}
		return out[i].BeforeStep < out[j].BeforeStep
	})
	return out
}

func (audit *conversationSourceAudit) sources(ctx context.Context, sources *agentsdk.ConversationSources) (roots []agentsdk.ConversationRunReference, err error) {
	ctx, finish := audit.s.beginSourceAuthorizationEvaluation(ctx)
	defer func() {
		if checkErr := finish(); err == nil && checkErr != nil {
			roots, err = nil, checkErr
		}
	}()
	if sources == nil {
		return nil, nil
	}
	if sources.Version != 1 || len(sources.Runs) > 256 || len(sources.Omitted) > 256 {
		return nil, conversationFailure("unavailable", "source_reference_invalid")
	}
	if err := audit.preloadGraph(ctx, sources.Runs); err != nil {
		return nil, err
	}
	for _, ref := range sources.Runs {
		part, err := audit.run(ctx, ref)
		if err != nil {
			return nil, err
		}
		roots = mergeConversationSources(roots, part)
	}
	return roots, nil
}

func sameConversationPrincipal(a, b agentsdk.ConversationAuthority) bool {
	return a.Known && b.Known && a.RuntimeID == b.RuntimeID && a.TenantID == b.TenantID && a.UserID == b.UserID
}

func (audit *conversationSourceAudit) authorizeRegisteredContexts(ctx context.Context, snapshot persistence.ConversationSourceSnapshot) error {
	if !sameConversationPrincipal(snapshot.Authority, audit.a) {
		return nil
	}
	claim := persistence.ConversationClaim{Authority: audit.a, Run: snapshot.Run}
	if snapshot.Input != nil && snapshot.Input.Context != nil {
		messages, err := conversationStepMessages(*snapshot.Input)
		if err != nil {
			return err
		}
		if _, err = audit.s.authorizeRegisteredConversationContextSources(ctx, claim, snapshot.Input.Context, messages, "reply", 0); err != nil {
			return err
		}
	}
	for _, step := range snapshot.StepContexts {
		if _, err := audit.s.authorizeRegisteredConversationContextSources(ctx, claim, step.Context, step.Messages, "step", step.Step); err != nil {
			return err
		}
	}
	return nil
}

func (audit *conversationSourceAudit) run(ctx context.Context, ref agentsdk.ConversationRunReference) (roots []agentsdk.ConversationRunReference, err error) {
	ctx, finish := audit.s.beginSourceAuthorizationEvaluation(ctx)
	defer func() {
		if checkErr := finish(); err == nil && checkErr != nil {
			roots, err = nil, checkErr
		}
	}()
	if ref.BeforeStep < 0 || ref.BeforeStep > 257 {
		return nil, conversationFailure("unavailable", "source_reference_invalid")
	}
	if len(audit.authorityResults) > 0 {
		ctx = context.WithValue(ctx, conversationSourceAuthorityCacheKey{}, audit.authorityResults)
	}
	if audit.evidenceOwner == nil {
		ctx, err = audit.s.publishedReferenceContext(ctx, ref, audit.a)
		if err != nil {
			return nil, err
		}
		if producer := releasedEvidenceAuthority(ctx, ref, audit.a); producer != audit.a {
			if err := audit.authorizeReleasedSourceRead(ctx); err != nil {
				return nil, err
			}
			child := audit.childSourceAudit()
			child.evidenceOwner = &producer
			return child.run(ctx, ref)
		}
	}
	audit.authorities[sourceLedgerKey{conversationID: ref.ConversationID, runID: ref.RunID}] = audit.evidenceAuthority(ref)
	cacheKey, err := audit.sourceCacheKey(ctx, ref)
	if err != nil {
		return nil, err
	}
	if saved, ok := audit.cache[cacheKey]; ok {
		return saved.roots, saved.err
	}
	if audit.reading[ref] {
		return nil, conversationFailure("unavailable", "source_reference_invalid")
	}
	if len(audit.cache)+len(audit.reading) >= 256 {
		return nil, conversationFailure("unavailable", "source_limit_exceeded")
	}
	audit.reading[ref] = true
	defer func() { delete(audit.reading, ref); audit.cache[cacheKey] = sourceAuditEntry{roots, err} }()
	var snapshot persistence.ConversationSourceSnapshot
	snapshotKey := sourceSnapshotKey{reference: ref, authority: audit.evidenceAuthority(ref)}
	if _, loaded := audit.preloaded[snapshotKey]; !loaded {
		if err = audit.preloadGraph(ctx, []agentsdk.ConversationRunReference{ref}); err != nil {
			return nil, err
		}
	}
	if loaded, ok := audit.preloaded[snapshotKey]; ok {
		snapshot, err = loaded.snapshot, loaded.err
	} else {
		repo := audit.state.repositoryCapabilities().sources.sources
		if repo == nil {
			return nil, conversationFailure("unavailable", "source_read_unavailable")
		}
		snapshot, err = repo.ConversationSourceSnapshot(ctx, ref, audit.evidenceAuthority(ref))
	}
	if err != nil {
		var coded *agentsdk.Error
		if audit.evidenceOwner == nil && errors.As(err, &coded) && coded.Class == "not_found" {
			releaseCtx, found, releaseErr := audit.publishedSourceContext(ctx, ref)
			if releaseErr != nil {
				return nil, releaseErr
			}
			if found {
				delete(audit.reading, ref)
				return audit.run(releaseCtx, ref)
			}
		}
		if audit.evidenceOwner != nil && *audit.evidenceOwner != audit.a && errors.As(err, &coded) && coded.Class == "not_found" {
			// Inherited provenance can cross more than two participating
			// users. Prefer this reader's exact existing publication instead
			// of assuming every different ledger belongs to the reader.
			releaseCtx, found, releaseErr := audit.publishedSourceContext(ctx, ref)
			if releaseErr != nil {
				return nil, releaseErr
			}
			if found {
				producer := releasedEvidenceAuthority(releaseCtx, ref, audit.a)
				delete(audit.reading, ref)
				child := audit.childSourceAudit()
				child.evidenceOwner = &producer
				return child.run(releaseCtx, ref)
			}
			// Inherited provenance can return to the reader's own conversation.
			// Keep the immutable ledgers separate rather than substituting the
			// producer for all participants in the source graph.
			delete(audit.reading, ref)
			child := audit.childSourceAudit()
			child.evidenceOwner = &audit.a
			return child.run(ctx, ref)
		}
		return nil, err
	}
	release, scoped := ctx.Value(conversationSourceReleaseKey{}).(conversationSourceRelease)
	if snapshot.Authority.Known && snapshot.Authority != audit.evidenceAuthority(ref) && (audit.evidenceOwner != nil || scoped && release.reader == audit.a) {
		original := snapshot.Authority
		ledger := audit.evidenceAuthority(ref)
		if err := audit.s.authorize(original); err != nil {
			return nil, err
		}
		if original.RuntimeID != ledger.RuntimeID || original.TenantID != ledger.TenantID || original.UserID != ledger.UserID {
			return nil, conversationFailure("forbidden", "execution_subject_mismatch")
		}
		// Preserve each run's proof role, including an older role first shared
		// through this submitted root's immutable provenance. Only references
		// traversed from a trusted snapshot may introduce that bounded context.
		if original != audit.a {
			releaseCtx, found, releaseErr := audit.publishedSourceContext(ctx, ref)
			if releaseErr != nil {
				return nil, releaseErr
			}
			if !found {
				parent, inherited := ctx.Value(conversationSourceParentKey{}).(agentsdk.ConversationAuthority)
				release, shared := ctx.Value(conversationSourceReleaseKey{}).(conversationSourceRelease)
				if !inherited || !shared || release.reader != audit.a || parent.RuntimeID != original.RuntimeID || parent.TenantID != original.TenantID || parent.UserID != original.UserID {
					return nil, conversationFailure("forbidden", "source_reference_not_released")
				}
				if err := audit.authorizeReleasedSourceRead(ctx); err != nil {
					return nil, err
				}
				if !release.active {
					if err := audit.s.authorizeCollaboration(delegationExecutorContext(ctx), "share", nil, release.producer); err != nil {
						return nil, err
					}
				}
				releaseCtx, releaseErr = audit.s.sourceReleaseContext(ctx, release.purpose, release.delegationID, original, audit.a, []agentsdk.ConversationRunReference{ref})
				if releaseErr != nil {
					return nil, releaseErr
				}
			}
			if releasedEvidenceAuthority(releaseCtx, ref, audit.a) != original {
				return nil, conversationFailure("forbidden", "source_reference_not_released")
			}
			ctx = releaseCtx
		}
		delete(audit.reading, ref)
		child := audit.childSourceAudit()
		child.evidenceOwner = &original
		return child.run(ctx, ref)
	}
	if err = audit.authorizeRegisteredContexts(ctx, snapshot); err != nil {
		return nil, err
	}
	if err = audit.reauthorizeSnapshotImages(ctx, snapshot); err != nil {
		return nil, err
	}
	ctx = context.WithValue(ctx, conversationSourceParentKey{}, audit.evidenceAuthority(ref))
	if snapshot.Run.BackgroundTask != nil {
		if task := snapshot.Run.BackgroundTask; task.DelegationID != "" && len(task.Requirements.Sources) > 0 {
			ctx, err = audit.s.delegationRunSourceContext(ctx, snapshot.Run, audit.a)
			if err != nil {
				return nil, err
			}
		}
		if handoff := snapshot.Run.BackgroundTask.Handoff; handoff != nil {
			refs := append([]agentsdk.ConversationRunReference{}, handoff.Runs...)
			if handoff.Source != nil {
				refs = append(refs, *handoff.Source)
			}
			if err = audit.preload(ctx, refs); err != nil {
				return nil, err
			}
			for _, ref := range refs {
				part, e := audit.run(ctx, ref)
				if e != nil {
					return nil, e
				}
				roots = mergeConversationSources(roots, part)
			}
		}
		if ref := snapshot.Run.BackgroundTask.InputSource; ref != nil {
			if err = audit.preload(ctx, []agentsdk.ConversationRunReference{*ref}); err != nil {
				return nil, err
			}
			part, err := audit.run(ctx, *ref)
			if err != nil {
				return nil, err
			}
			roots = mergeConversationSources(roots, part)
		}
		dependencyRoots, dependencyErr := audit.dependencies(ctx, snapshot.Run.BackgroundTask.Dependencies)
		if dependencyErr != nil {
			return nil, dependencyErr
		}
		roots = mergeConversationSources(roots, dependencyRoots)
		if err = audit.preload(ctx, snapshot.Run.BackgroundTask.Requirements.Sources); err != nil {
			return nil, err
		}
		for _, required := range snapshot.Run.BackgroundTask.Requirements.Sources {
			part, err := audit.run(ctx, required)
			if err != nil {
				return nil, err
			}
			roots = mergeConversationSources(roots, part)
		}
	}
	stepRefs := make([]agentsdk.ConversationRunReference, 0)
	for _, item := range snapshot.StepSources {
		if ref.BeforeStep > 0 && item.Step+1 > ref.BeforeStep {
			continue
		}
		for _, source := range item.Sources {
			if source.ConversationID != ref.ConversationID || source.RunID != ref.RunID || source.BeforeStep == 0 || ref.BeforeStep > 0 && source.BeforeStep > ref.BeforeStep {
				stepRefs = append(stepRefs, source)
			}
		}
	}
	if err = audit.preload(ctx, stepRefs); err != nil {
		return nil, err
	}
	for _, item := range snapshot.StepSources {
		if ref.BeforeStep > 0 && item.Step+1 > ref.BeforeStep {
			continue
		}
		for _, source := range item.Sources {
			// Earlier inputs/calls of this same prefix are checked below. Recursing
			// into that prefix again would turn a legitimate prior receipt into a cycle.
			if source.ConversationID == ref.ConversationID && source.RunID == ref.RunID && source.BeforeStep > 0 && (ref.BeforeStep == 0 || source.BeforeStep <= ref.BeforeStep) {
				continue
			}
			if handled, part, e := audit.earlierScopedSource(ctx, ref, snapshot, item.Step, source); handled {
				if e != nil {
					return nil, e
				}
				roots = mergeConversationSources(roots, part)
				continue
			}
			part, e := audit.run(ctx, source)
			if e != nil {
				return nil, e
			}
			roots = mergeConversationSources(roots, part)
		}
	}
	// Inspect the source Agent's configured tools while retaining current
	// owner, tool availability and underlying resource authorization checks.
	// The reader need not have selected those tools in their own Agent profile.
	ctx = context.WithValue(ctx, conversationAgentContextKey{}, snapshot.Run.Agent)
	if snapshot.Input != nil {
		requiredRoots := roots
		if snapshot.Input.Sources != nil {
			roots, err = audit.sources(ctx, snapshot.Input.Sources)
		} else {
			// Before provenance was recorded, a summary could contain any older
			// assistant reply. Conservatively inspect the original prior runs.
			roots, err = audit.history(ctx, ref.ConversationID, snapshot.Run.UserSeq-1)
		}
		if err != nil {
			return nil, err
		}
		roots = mergeConversationSources(requiredRoots, roots)
	}
	peerRefs := make([]agentsdk.ConversationRunReference, 0, len(snapshot.Peers))
	for _, message := range snapshot.Peers {
		if (ref.BeforeStep == 0 || message.ConsumedAtStep+1 <= ref.BeforeStep) && message.Source != nil {
			peerRefs = append(peerRefs, *message.Source)
		}
	}
	if err = audit.preload(ctx, peerRefs); err != nil {
		return nil, err
	}
	for _, message := range snapshot.Peers {
		if ref.BeforeStep > 0 && message.ConsumedAtStep+1 > ref.BeforeStep {
			continue
		}
		if e := audit.peerMessage(ctx, message); e != nil {
			return nil, e
		}
		if message.Source == nil {
			continue
		}
		part, e := audit.run(ctx, *message.Source)
		if e != nil {
			return nil, e
		}
		roots = mergeConversationSources(roots, part)
	}
	if err = audit.preauthorizeProductRecords(ctx, ref, snapshot.Calls); err != nil {
		return nil, err
	}
	for _, call := range snapshot.Calls {
		if ref.BeforeStep > 0 && call.Step+1 >= ref.BeforeStep {
			continue
		}
		part, e := audit.record(ctx, ref, call)
		if e != nil {
			return nil, e
		}
		roots = mergeConversationSources(roots, part)
	}
	// Public views are read before this consistent source snapshot. Completed
	// call results are immutable; later events cannot add data to that view.
	return roots, nil
}

func (audit *conversationSourceAudit) history(ctx context.Context, id string, through int64) (roots []agentsdk.ConversationRunReference, err error) {
	ctx, finish := audit.s.beginSourceAuthorizationEvaluation(ctx)
	defer func() {
		if checkErr := finish(); err == nil && checkErr != nil {
			roots, err = nil, checkErr
		}
	}()
	var after int64
	for page := 0; page < 256 && after < through; page++ {
		messages, err := audit.state.repo.History(ctx, id, after, through, 1000, audit.evidenceAuthority(agentsdk.ConversationRunReference{ConversationID: id}))
		if err != nil {
			return nil, err
		}
		if len(messages) == 0 {
			return roots, nil
		}
		refs := make([]agentsdk.ConversationRunReference, 0, len(messages)/2)
		for _, message := range messages {
			if message.Role == "assistant" && message.RunID != "" {
				refs = append(refs, agentsdk.ConversationRunReference{ConversationID: id, RunID: message.RunID})
			}
		}
		if err = audit.preloadGraph(ctx, refs); err != nil {
			return nil, err
		}
		for _, m := range messages {
			if m.Role != "assistant" || m.RunID == "" {
				continue
			}
			part, err := audit.run(ctx, agentsdk.ConversationRunReference{ConversationID: id, RunID: m.RunID})
			if err != nil {
				return nil, err
			}
			roots = mergeConversationSources(roots, part)
		}
		after = messages[len(messages)-1].Seq
	}
	if after < through {
		return nil, conversationFailure("unavailable", "source_limit_exceeded")
	}
	return roots, nil
}

type conversationHistoryReference struct {
	conversationID string
	messageID      string
	runID          string
}

// Early history tool results carried message IDs but no run ID. Resolve the
// complete immutable owner-scoped message set in one repository call, then
// preload the resulting Run source graph before traversing any item.
func (audit *conversationSourceAudit) historyReferences(ctx context.Context, references []conversationHistoryReference) ([]agentsdk.ConversationRunReference, error) {
	if len(references) == 0 {
		return nil, nil
	}
	runs := make([]agentsdk.ConversationRunReference, len(references))
	queries := make([]dataaccess.ConversationHistoryMessageQuery, 0, len(references))
	indexes := make([]int, 0, len(references))
	for index, reference := range references {
		if reference.runID != "" {
			runs[index] = agentsdk.ConversationRunReference{ConversationID: reference.conversationID, RunID: reference.runID}
			continue
		}
		queries = append(queries, dataaccess.ConversationHistoryMessageQuery{ConversationID: reference.conversationID, MessageID: reference.messageID, Authority: audit.a})
		indexes = append(indexes, index)
	}
	messages, err := newConversationHistoryMessageBatch(audit.state.repositoryCapabilities().core.historyMessages).Load(ctx, queries)
	if err != nil {
		return nil, err
	}
	for queryIndex, message := range messages {
		if message.Role != "assistant" || message.RunID == "" {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		index := indexes[queryIndex]
		runs[index] = agentsdk.ConversationRunReference{ConversationID: references[index].conversationID, RunID: message.RunID}
	}
	if err = audit.preloadGraph(ctx, mergeConversationSources(runs)); err != nil {
		return nil, err
	}
	var roots []agentsdk.ConversationRunReference
	for _, run := range runs {
		part, readErr := audit.run(ctx, run)
		if readErr != nil {
			return nil, readErr
		}
		roots = mergeConversationSources(roots, part)
	}
	return roots, nil
}

func (audit *conversationSourceAudit) historyReference(ctx context.Context, conversationID, messageID, runID string) ([]agentsdk.ConversationRunReference, error) {
	return audit.historyReferences(ctx, []conversationHistoryReference{{conversationID: conversationID, messageID: messageID, runID: runID}})
}

func (audit *conversationSourceAudit) connectedTool(ctx context.Context, key string) error {
	ready, err := audit.s.conversationToolAvailable(ctx, audit.a, key)
	if err != nil {
		return err
	}
	if !ready {
		return conversationFailure("unavailable", "tool_unavailable")
	}
	return nil
}

func (audit *conversationSourceAudit) recordCurrent(ctx context.Context, owner agentsdk.ConversationRunReference, record persistence.ConversationToolExecution) ([]agentsdk.ConversationRunReference, error) {
	if record.Result == nil || record.Result.Status != "completed" {
		return nil, nil
	}
	// A user may disable any tool, including local/personal tools. Reuse of its
	// stored output must honor the same live policy as a new invocation.
	key := mustConversationDigest([]any{owner, record.Step, record.Call.ID})
	if audit.records[key] {
		return nil, conversationFailure("unavailable", "source_reference_invalid")
	}
	audit.records[key] = true
	defer delete(audit.records, key)
	if executionCollaborationTool(record.Call.Name) {
		return audit.executionToolRecord(ctx, owner, record)
	}
	if record.Call.Name == "delegation_source_read" {
		return audit.delegationSourceToolRecord(ctx, owner, record)
	}
	if record.Call.Name == "plan_update" {
		return audit.planToolRecord(ctx, owner, record)
	}
	if handled, roots, err := audit.deliveryArtifactToolResult(ctx, owner, record); handled {
		return roots, err
	}
	if handled, roots, err := audit.deliveryTaskToolResult(ctx, owner, record); handled {
		return roots, err
	}
	if handled, roots, err := audit.deliveryHistoryToolResult(ctx, owner, record); handled {
		return roots, err
	}
	if handled, err := audit.deliveryPersonalToolResult(ctx, owner, record); handled {
		if err != nil {
			return nil, err
		}
		return []agentsdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}}, nil
	}
	if handled, err := audit.deliveryToolResult(ctx, owner, record); handled {
		if err != nil {
			return nil, err
		}
		if _, known := scheduleResultReadDefinition(record.Call.Name); known {
			return audit.scheduleToolRecord(ctx, owner, record)
		}
		return []agentsdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}}, nil
	}
	if !audit.productRecordPreauthorized(ctx, owner, record) {
		if err := audit.connectedTool(ctx, record.Call.Name); err != nil {
			return nil, err
		}
	}
	readCollaborationSource, err := audit.deliveryCollaborationSource(ctx, record)
	if err != nil {
		return nil, err
	}
	if !readCollaborationSource && selectedConversationAgent(ctx) != nil && audit.state.options.ToolHost != nil {
		request := agentsdk.ConversationToolRequest{Authority: audit.a, ConversationID: owner.ConversationID, RunID: owner.RunID, Step: record.Step, Call: record.Call, Definition: record.Definition}
		if !audit.productRecordPreauthorized(ctx, owner, record) {
			auth, err := audit.s.authorizeConversationTool(ctx, audit.state.options.ToolHost, request)
			if err != nil {
				return nil, err
			}
			if !auth.Granted {
				return nil, conversationFailure("forbidden", "tool_access_denied")
			}
		}
	}
	if _, ok := artifactTool(record.Call.Name); ok {
		return audit.artifactToolRecord(ctx, owner, record)
	}
	// Product-owned tools remain subject to current authorization when their
	// saved results are reused in history, summaries or generated documents.
	personal := false
	for _, d := range agentPersonalConversationTools() {
		personal = personal || d.Key == record.Call.Name
	}
	if !personal && (audit.state.profile != nil || len(audit.state.options.ToolDefinitions) > 0) {
		if audit.state.options.ToolHost == nil {
			return nil, conversationFailure("forbidden", "tool_access_denied")
		}
		request := agentsdk.ConversationToolRequest{Authority: audit.a, ConversationID: owner.ConversationID, RunID: owner.RunID, Step: record.Step, Call: record.Call, Definition: record.Definition}
		if err = audit.authorizeProductRecord(ctx, request, *record.Result); err != nil {
			return nil, err
		}
		if _, known := scheduleResultReadDefinition(record.Call.Name); known {
			return audit.scheduleToolRecord(ctx, owner, record)
		}
		return []agentsdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}}, nil
	}
	switch record.Call.Name {
	case "task_start", "task_get", "task_list", "task_cancel", "task_resume", "task_update", "task_review":
		return audit.taskToolRecord(ctx, owner, record)
	case "completion_submit":
		return audit.taskCompletionToolRecord(ctx, owner, record)
	case "agent_message":
		var message agentsdk.ConversationAgentMessage
		if json.Unmarshal(record.Result.Content, &message) != nil {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		if err := audit.collaborationResult(ctx, agentsdk.ConversationDelegationDetail{ConversationDelegation: agentsdk.ConversationDelegation{ID: message.DelegationID, FromAgentID: message.FromAgentID, ToAgentID: message.ToAgentID}, Messages: []agentsdk.ConversationAgentMessage{message}}); err != nil {
			return nil, err
		}
		if message.Source != nil {
			return audit.run(ctx, *message.Source)
		}
	case "delegation_disagreement":
		var page agentsdk.ConversationDisagreementHistory
		if json.Unmarshal(record.Result.Content, &page) != nil {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		if err := audit.collaborationResult(ctx, agentsdk.ConversationDelegationDetail{ConversationDelegation: agentsdk.ConversationDelegation{ID: record.Result.ResourceID, Disagreements: []agentsdk.ConversationDisagreementSummary{{ID: "recorded"}}}}); err != nil {
			return nil, err
		}
		deliveryCtx, deliveryAudit := audit.deliveryAudit(ctx, record.Result.ResourceID)
		var roots []agentsdk.ConversationRunReference
		for _, item := range page.Items {
			for _, source := range item.Sources {
				if source.ConversationID == owner.ConversationID && source.RunID == owner.RunID {
					source.BeforeStep = record.Step + 1
				}
				part, err := deliveryAudit.run(deliveryCtx, source)
				if err != nil {
					return nil, err
				}
				roots = mergeConversationSources(roots, part)
			}
		}
		return roots, nil
	case "agent_delegate", "delegation_get", "delegation_update":
		var d agentsdk.ConversationDelegationDetail
		if json.Unmarshal(record.Result.Content, &d) != nil {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		if err := audit.collaborationResult(ctx, d); err != nil {
			return nil, err
		}
		refs := []agentsdk.ConversationRunReference{}
		deliveryRefs := []agentsdk.ConversationRunReference{}
		executionRefs := []agentsdk.ConversationRunReference{}
		var roots []agentsdk.ConversationRunReference
		for _, issue := range d.Disagreements {
			deliveryRefs = append(deliveryRefs, issue.Sources...)
		}
		if d.BriefSource != nil {
			refs = append(refs, *d.BriefSource)
		}
		if d.Verification != nil {
			if d.Verification.Source != nil {
				deliveryRefs = append(deliveryRefs, *d.Verification.Source)
			}
			for _, check := range d.Verification.Checks {
				for _, receipt := range check.Receipts {
					deliveryRefs = append(deliveryRefs, agentsdk.ConversationRunReference{ConversationID: receipt.ConversationID, RunID: receipt.RunID, BeforeStep: receipt.Step + 2})
				}
			}
		}
		if d.Handoff != nil {
			refs = append(refs, d.Handoff.Runs...)
			if d.Handoff.Source != nil {
				refs = append(refs, *d.Handoff.Source)
			}
		}
		for _, assignment := range d.Assignments {
			if assignment.Source != nil {
				refs = append(refs, *assignment.Source)
			}
			if assignment.PreviousDelivery != nil {
				deliveryRefs = append(deliveryRefs, assignment.PreviousDelivery.Evidence...)
				for _, check := range assignment.PreviousDelivery.Conditions {
					for _, receipt := range check.Receipts {
						deliveryRefs = append(deliveryRefs, agentsdk.ConversationRunReference{ConversationID: receipt.ConversationID, RunID: receipt.RunID, BeforeStep: receipt.Step + 2})
					}
				}
			}
		}
		if d.InputSource != nil {
			refs = append(refs, *d.InputSource)
		}
		dependencyRoots, dependencyErr := audit.dependencies(ctx, d.Dependencies)
		if dependencyErr != nil {
			return nil, dependencyErr
		}
		roots = mergeConversationSources(roots, dependencyRoots)
		if d.Task != nil && d.Task.Result != nil && d.Task.ExecutionRunID != "" {
			executionRefs = append(executionRefs, agentsdk.ConversationRunReference{ConversationID: d.ConversationID, RunID: d.Task.ExecutionRunID})
		}
		if d.Delivery != nil {
			deliveryRefs = append(deliveryRefs, d.Delivery.Evidence...)
			for _, check := range d.Delivery.Conditions {
				for _, receipt := range check.Receipts {
					deliveryRefs = append(deliveryRefs, agentsdk.ConversationRunReference{ConversationID: receipt.ConversationID, RunID: receipt.RunID, BeforeStep: receipt.Step + 2})
				}
			}
		}
		for _, message := range d.Messages {
			if message.Source != nil {
				refs = append(refs, *message.Source)
			}
		}
		for _, ref := range refs {
			if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
				ref.BeforeStep = record.Step + 1
			}
			part, err := audit.run(ctx, ref)
			if err != nil {
				return nil, err
			}
			roots = mergeConversationSources(roots, part)
		}
		for _, ref := range executionRefs {
			if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
				ref.BeforeStep = record.Step + 1
			}
			executionCtx := ctx
			if audit.state.repositoryCapabilities().sources.authorities != nil && !readCollaborationSource {
				// The saved task projection already passed the raw execution
				// permission above. Keep that data-reading purpose for its exact
				// original run. A different original role still needs a matching
				// explicit execution publication; ownership cannot introduce it.
				executionCtx = deliverySourceContext(ctx, d.ID)
				executionCtx = context.WithValue(executionCtx, conversationPublishedSourceKey{}, conversationPublishedSource{purpose: "execution", delegationID: d.ID, roots: []agentsdk.ConversationRunReference{ref}})
			}
			if _, err := audit.childSourceAudit().run(executionCtx, ref); err != nil {
				return nil, err
			}
		}

		deliveryCtx, deliveryAudit := audit.deliveryAudit(ctx, d.ID)
		for _, ref := range deliveryRefs {
			if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
				ref.BeforeStep = record.Step + 1
			}
			part, err := deliveryAudit.run(deliveryCtx, ref)
			if err != nil {
				return nil, err
			}
			roots = mergeConversationSources(roots, part)
		}
		// Preserve the typed wrapper so later history/model reads repeat
		// each field's current permission and exact publication purpose.
		// Flattened original runs would lose the distinction above.
		if len(executionRefs) == 0 && len(deliveryRefs) == 0 {
			return roots, nil
		}
		return []agentsdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}}, nil
	case "history_search":
		var page agentsdk.ConversationHistorySearchResult
		if json.Unmarshal(record.Result.Content, &page) != nil {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		references := make([]conversationHistoryReference, 0, len(page.Items))
		for _, hit := range page.Items {
			if hit.ConversationID != audit.conversationID {
				if err := audit.authorizeExecutionSource(ctx, hit.ConversationID); err != nil {
					return nil, err
				}
			}
			if hit.Role == "assistant" {
				references = append(references, conversationHistoryReference{conversationID: hit.ConversationID, messageID: hit.MessageID, runID: hit.RunID})
			}
		}
		return audit.historyReferences(ctx, references)
	case "history_read":
		var result struct {
			ConversationID string `json:"conversation_id"`
			MessageID      string `json:"message_id"`
			RunID          string `json:"run_id"`
			Role           string `json:"role"`
		}
		if json.Unmarshal(record.Result.Content, &result) != nil {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		if result.ConversationID != audit.conversationID {
			if err := audit.authorizeExecutionSource(ctx, result.ConversationID); err != nil {
				return nil, err
			}
		}
		if result.Role == "assistant" {
			return audit.historyReference(ctx, result.ConversationID, result.MessageID, result.RunID)
		}
	case "tool_result_read":
		var args agentsdk.ConversationResultRead
		if json.Unmarshal([]byte(record.Call.Arguments), &args) != nil {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		ref := agentsdk.ConversationRunReference{ConversationID: args.Reference.ConversationID, RunID: args.Reference.RunID}
		if ref.ConversationID != audit.conversationID {
			if err := audit.authorizeExecutionSource(ctx, ref.ConversationID); err != nil {
				return nil, err
			}
		}
		repo := audit.state.repositoryCapabilities().execution.read
		if repo == nil {
			return nil, conversationFailure("unavailable", "source_read_unavailable")
		}
		original, err := repo.ReadExecutionCall(ctx, ref.ConversationID, ref.RunID, args.Reference.Step, args.Reference.CallID, audit.a)
		if err != nil {
			return nil, err
		}
		if original.Result == nil || mustConversationDigest(original.Result) != args.Reference.SHA256 {
			return nil, conversationFailure("conflict", "source_reference_invalid")
		}
		if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
			ref.BeforeStep = owner.BeforeStep
			if ref.BeforeStep > 0 && original.Step+1 >= ref.BeforeStep {
				return nil, conversationFailure("conflict", "source_reference_invalid")
			}
		}
		return audit.record(ctx, ref, original)
	case "execution_read":
		var page agentsdk.ConversationExecutionReadResult
		if json.Unmarshal(record.Result.Content, &page) != nil {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		if page.ConversationID != audit.conversationID {
			if err := audit.authorizeExecutionSource(ctx, page.ConversationID); err != nil {
				return nil, err
			}
		}
		repo := audit.state.repositoryCapabilities().execution.read
		if repo == nil || len(page.Items) > 5 {
			return nil, conversationFailure("unavailable", "source_reference_invalid")
		}
		queries := make([]dataaccess.ConversationExecutionCallQuery, len(page.Items))
		for index, item := range page.Items {
			queries[index] = dataaccess.ConversationExecutionCallQuery{
				ConversationID: page.ConversationID,
				RunID:          page.RunID,
				Step:           item.Step,
				CallID:         item.CallID,
				Authority:      audit.a,
			}
		}
		records, err := newConversationExecutionCallBatch(audit.state.repositoryCapabilities().execution.callBatch).Load(ctx, queries)
		if err != nil {
			return nil, err
		}
		var roots []agentsdk.ConversationRunReference
		for index, item := range page.Items {
			original := records[index]
			if conversationRecordHash(original) != item.RecordHash {
				return nil, conversationFailure("conflict", "source_reference_invalid")
			}
			ref := agentsdk.ConversationRunReference{ConversationID: page.ConversationID, RunID: page.RunID}
			if ref.ConversationID == owner.ConversationID && ref.RunID == owner.RunID {
				ref.BeforeStep = owner.BeforeStep
				if ref.BeforeStep > 0 && original.Step+1 >= ref.BeforeStep {
					return nil, conversationFailure("conflict", "source_reference_invalid")
				}
			}
			part, err := audit.record(ctx, ref, original)
			if err != nil {
				return nil, err
			}
			roots = mergeConversationSources(roots, part)
		}
		return roots, nil
	}
	if personal {
		return nil, nil
	}
	// Registered product tools may come from the live ToolHost catalog instead
	// of static ConversationOptions. A contract version change must not erase a
	// historical result, but the key must still exist and the host must
	// reauthorize the exact stored call/result under current policy.
	if audit.conversationID != "" && audit.state.options.ToolHost != nil {
		tool, err := audit.currentProductTool(ctx, record.Call.Name)
		if err != nil {
			return nil, err
		}
		if tool == nil {
			return nil, conversationFailure("forbidden", "tool_access_denied")
		}
		request := agentsdk.ConversationToolRequest{Authority: audit.a, ConversationID: owner.ConversationID, RunID: owner.RunID, Step: record.Step, Call: record.Call, Definition: record.Definition}
		if err = audit.authorizeProductRecord(ctx, request, *record.Result); err != nil {
			return nil, err
		}
		return []agentsdk.ConversationRunReference{{ConversationID: owner.ConversationID, RunID: owner.RunID, BeforeStep: record.Step + 2}}, nil
	}
	return nil, conversationFailure("conflict", "tool_changed")
}

func (audit *conversationSourceAudit) currentProductTool(ctx context.Context, key string) (*conversationCompiledTool, error) {
	if !audit.catalogLoaded {
		_, audit.catalog, audit.catalogErr = audit.s.executionCatalog(ctx, audit.a)
		audit.catalogLoaded = true
	}
	if audit.catalogErr != nil {
		return nil, audit.catalogErr
	}
	tool, ok := audit.catalog[key]
	if !ok {
		return nil, nil
	}
	return &tool, nil
}

func sourceAccessCode(err error) string {
	var coded *agentsdk.Error
	if errors.As(err, &coded) && strings.HasSuffix(coded.Code, "source_snapshot_changed") {
		return "source_snapshot_changed"
	}
	return "source_access_unavailable"
}

func (s *conversationContextUseCases) sourceAccessContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := s.externalCallContext(ctx, 20*time.Second)
	return withConversationCollaborationAuthorizationCache(ctx), cancel
}

func (s *conversationContextUseCases) checkRunSources(ctx context.Context, ref agentsdk.ConversationRunReference, a agentsdk.ConversationAuthority) error {
	return s.checkRunSourcesBatch(ctx, []agentsdk.ConversationRunReference{ref}, a)
}

func (s *conversationContextUseCases) checkRunSourcesBatch(ctx context.Context, refs []agentsdk.ConversationRunReference, a agentsdk.ConversationAuthority) (returnErr error) {
	if s.repositoryCapabilities().sources.sources == nil {
		return nil
	}
	refs = mergeConversationSources(refs)
	if len(refs) == 0 {
		return ctx.Err()
	}
	ctx, cancel := s.sourceAccessContext(ctx)
	defer cancel()
	ctx, finish := s.beginSourceAuthorizationEvaluation(ctx)
	defer func() { returnErr = errors.Join(returnErr, finish()) }()
	audit := s.sourceAudit(a)
	if err := audit.preloadGraph(ctx, refs); err != nil {
		return err
	}
	for _, ref := range refs {
		child := audit.childSourceAudit()
		child.conversationID = ref.ConversationID
		if _, err := child.run(ctx, ref); err != nil {
			return err
		}
	}
	return ctx.Err()
}
