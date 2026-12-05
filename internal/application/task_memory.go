package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	agentsdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/modulehost"
	agentpersistence "github.com/domainry/domainry-agent-sdk/persistence"
	agentmodel "github.com/domainry/domainry-agent-sdk/state"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
	"github.com/domainry/domainry-agent/internal/observability"
)

// taskMemoryCoordinator owns Task Memory provider composition, ranking,
// snapshot freezing and candidate submission. Task execution consumes this as
// one capability instead of owning a second mutable Memory registry.
type taskMemoryCoordinator struct {
	state       agentpersistence.AgentTaskStateService
	memoryState agentpersistence.AgentTaskMemoryStateService

	mu        sync.RWMutex
	host      modulehost.TaskHost
	providers []agentsdk.MemoryContextProvider
	ranker    agentsdk.MemoryContextRanker
	sources   enterprisememory.SourceBatchReader
	runtimeID string
}

func newTaskMemoryCoordinator(state agentpersistence.AgentTaskStateService) *taskMemoryCoordinator {
	return newTaskMemoryCoordinatorWithPorts(state, compileTaskExecutionPorts(state, nil))
}

func newTaskMemoryCoordinatorWithPorts(state agentpersistence.AgentTaskStateService, ports taskExecutionPorts) *taskMemoryCoordinator {
	return &taskMemoryCoordinator{state: state, memoryState: ports.memoryState}
}

func (coordinator *taskMemoryCoordinator) ConfigureProviders(providers []agentsdk.MemoryContextProvider, runtimeID string) error {
	if coordinator == nil || len(providers) == 0 || strings.TrimSpace(runtimeID) == "" {
		return fmt.Errorf("Agent task memory provider is incomplete")
	}
	owned := append([]agentsdk.MemoryContextProvider(nil), providers...)
	for _, provider := range owned {
		if provider == nil {
			return fmt.Errorf("Agent task memory provider is incomplete")
		}
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if len(coordinator.providers) != 0 || coordinator.runtimeID != "" {
		return fmt.Errorf("Agent task memory providers are already configured")
	}
	for _, provider := range owned {
		if source, ok := provider.(interface {
			MemorySourceBatchReader() enterprisememory.SourceBatchReader
		}); ok {
			reader := source.MemorySourceBatchReader()
			if reader != nil && coordinator.sources != nil && coordinator.sources != reader {
				return fmt.Errorf("Agent task memory source reader is ambiguous")
			}
			if reader != nil {
				coordinator.sources = reader
			}
		}
	}
	coordinator.providers, coordinator.runtimeID = owned, strings.TrimSpace(runtimeID)
	return nil
}

func (coordinator *taskMemoryCoordinator) ConfigureRanker(ranker agentsdk.MemoryContextRanker) {
	if coordinator == nil {
		return
	}
	coordinator.mu.Lock()
	coordinator.ranker = ranker
	coordinator.mu.Unlock()
}

func (coordinator *taskMemoryCoordinator) BindHost(host modulehost.TaskHost) error {
	if coordinator == nil || host == nil {
		return fmt.Errorf("Agent task Memory host is incomplete")
	}
	coordinator.mu.Lock()
	defer coordinator.mu.Unlock()
	if coordinator.host != nil {
		return fmt.Errorf("Agent task Memory host is already bound")
	}
	coordinator.host = host
	return nil
}

func memoryHistoryQueries(value string) []string {
	terms := memoryTerms(value)
	sort.SliceStable(terms, func(i, j int) bool { return len([]rune(terms[i])) > len([]rune(terms[j])) })
	out := []string{}
	seen := map[string]bool{}
	appendQuery := func(value string) {
		value = strings.TrimSpace(value)
		key := strings.ToLower(value)
		if value == "" || len([]rune(value)) < 2 || len(value) > 256 || seen[key] || len(out) == 4 {
			return
		}
		seen[key] = true
		out = append(out, value)
	}
	for _, term := range terms {
		runes := []rune(term)
		if len(runes) <= 24 {
			appendQuery(term)
			continue
		}
		appendQuery(string(runes[:8]))
		appendQuery(string(runes[len(runes)/2-4 : len(runes)/2+4]))
		appendQuery(string(runes[len(runes)-8:]))
	}
	return out
}

func historyQueryRelevance(value string) float64 {
	return min(0.85, 0.45+float64(min(16, len([]rune(value))))/40)
}

func effectiveMemoryPreference(policy agentsdk.AgentMemoryPolicy, preference agentsdk.AgentMemoryPreference) (read, create bool) {
	if !policy.Enabled {
		return false, false
	}
	switch strings.TrimSpace(preference.Mode) {
	case "", agentsdk.AgentMemoryPreferenceInherit:
		return policy.ReferenceSaved || policy.ReferenceHistory || len(policy.ProviderKeys) != 0, policy.CandidateMode != "" && policy.CandidateMode != agentsdk.AgentMemoryCandidateDisabled
	case agentsdk.AgentMemoryPreferenceDisabled:
		return false, false
	case agentsdk.AgentMemoryPreferenceReferenceOnly:
		return true, false
	case agentsdk.AgentMemoryPreferenceReferenceAndCreate:
		return true, policy.CandidateMode != "" && policy.CandidateMode != agentsdk.AgentMemoryCandidateDisabled
	default:
		return false, false
	}
}

func effectiveMemoryContextRequest(request agentsdk.MemoryContextRequest) agentsdk.MemoryContextRequest {
	request.Policy.RetrievalMode = agentsdk.EffectiveAgentMemoryRetrievalMode(request.Policy, request.Preference)
	return request
}

func taskMemoryQuery(task agentsdk.AgentTaskDefinition, input map[string]any) (string, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("encode Task memory query input: %w", err)
	}
	query := strings.TrimSpace(task.Name + "\n" + task.Description + "\n" + task.Instruction + "\n" + string(raw))
	if len(query) > 8192 {
		query = query[:8192]
	}
	return query, nil
}

func (coordinator *taskMemoryCoordinator) Resolve(ctx context.Context, run agentmodel.AgentTaskRun, authorization modulehost.TaskAuthorization) (out *agentsdk.MemoryContextSnapshot, returnErr error) {
	return coordinator.ResolveAt(ctx, run, authorization, memoryAttemptID(run.ID, run.Attempt), time.Now().UTC().UnixMilli())
}

func (coordinator *taskMemoryCoordinator) ResolveAt(ctx context.Context, run agentmodel.AgentTaskRun, authorization modulehost.TaskAuthorization, attemptID string, frozenAt int64) (out *agentsdk.MemoryContextSnapshot, returnErr error) {
	policy := authorization.Task.Memory
	read, _ := effectiveMemoryPreference(policy, run.MemoryPreference)
	if !read {
		return nil, nil
	}
	if attemptID != memoryAttemptID(run.ID, run.Attempt) || frozenAt <= 0 {
		return nil, fmt.Errorf("Agent task Memory snapshot coordinate is invalid")
	}
	if run.MemoryContext != nil {
		if _, err := enterprisememory.ToHarnessSnapshot(*run.MemoryContext, attemptID); err != nil {
			return nil, fmt.Errorf("validate frozen Agent task Memory snapshot: %w", err)
		}
		if err := coordinator.validateSnapshotSources(ctx, run, authorization, run.MemoryContext); err != nil {
			return nil, err
		}
		return run.MemoryContext, nil
	}
	ctx, retrievalSpan := observability.StartRetrieval(ctx, "agent.task.memory.retrieve", run.ID, run.Attempt)
	defer func() {
		code := ""
		if returnErr != nil {
			code = errorCode(returnErr, "agent.task.memory_resolution_failed")
		}
		observability.Finish(retrievalSpan, "", code, returnErr)
	}()
	query, err := taskMemoryQuery(authorization.Task, run.Input)
	if err != nil {
		return nil, err
	}
	coordinator.mu.RLock()
	runtimeID := coordinator.runtimeID
	coordinator.mu.RUnlock()
	request := agentsdk.MemoryContextRequest{
		Consumer: agentsdk.AgentMemoryConsumerTask, RuntimeID: runtimeID, TenantID: run.TenantID,
		UserID: authorization.Principal.UserID, RoleKey: authorization.Principal.RoleKey, AuthorizationRevision: authorization.Principal.AuthorizationRevision,
		ProjectID: run.MemoryPreference.ProjectID, TaskID: run.ID, RunID: run.ID,
		Query: query, Policy: policy, Preference: run.MemoryPreference,
	}
	request = effectiveMemoryContextRequest(request)
	providers := coordinator.contextProviders()
	snapshot, err := resolveMemorySnapshotWithHarness(ctx, request, attemptID, providers, coordinator.contextRanker(), time.UnixMilli(frozenAt).UTC())
	if err != nil {
		return nil, fmt.Errorf("resolve Agent task Memory pipeline: %w", err)
	}
	if err = coordinator.validateSnapshotSources(ctx, run, authorization, &snapshot); err != nil {
		return nil, err
	}
	state := coordinator.memoryState
	if state == nil {
		return nil, unavailable("agent.task.memory_state_unavailable")
	}
	frozen, err := state.FreezeMemoryContext(ctx, run, run.Lease.Owner, run.Lease.FencingToken, snapshot)
	if err != nil {
		return nil, err
	}
	return frozen.MemoryContext, nil
}

func (coordinator *taskMemoryCoordinator) validateSnapshotSources(ctx context.Context, run agentmodel.AgentTaskRun, authorization modulehost.TaskAuthorization, snapshot *agentsdk.MemoryContextSnapshot) error {
	coordinator.mu.RLock()
	reader, runtimeID := coordinator.sources, coordinator.runtimeID
	coordinator.mu.RUnlock()
	if reader == nil {
		return fmt.Errorf("Agent task Memory source authorization: %w", enterprisememory.ErrSourceValidationUnavailable)
	}
	authority := agentsdk.ConversationAuthority{
		Known: true, RuntimeID: runtimeID, TenantID: run.TenantID,
		UserID: authorization.Principal.UserID, RoleKey: authorization.Principal.RoleKey,
	}
	lineages, err := enterprisememory.ValidateSnapshotSourcesWithOwners(ctx, reader, memoryProviderSourceOwners(coordinator.contextProviders()), authority, snapshot, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("authorize Agent task Memory sources: %w", err)
	}
	// Task/Artifact/Conversation lineage authorization is owned by the
	// corresponding Enterprise service. Until an owner proves it current as a
	// collection, fail closed; never silently trust the saved Memory wrapper.
	if len(lineages) != 0 {
		return fmt.Errorf("authorize Agent task Memory derived lineage: %w", enterprisememory.ErrSourceUnverifiable)
	}
	return nil
}

func (coordinator *taskMemoryCoordinator) contextRanker() agentsdk.MemoryContextRanker {
	coordinator.mu.RLock()
	configured, host := coordinator.ranker, coordinator.host
	coordinator.mu.RUnlock()
	if ranker, ok := host.(agentsdk.MemoryContextRanker); ok {
		return ranker
	}
	return configured
}

func (coordinator *taskMemoryCoordinator) contextProviders() []agentsdk.MemoryContextProvider {
	coordinator.mu.RLock()
	configured := append([]agentsdk.MemoryContextProvider(nil), coordinator.providers...)
	host := coordinator.host
	coordinator.mu.RUnlock()
	providers := configured
	if registry, ok := host.(agentsdk.MemoryContextProviderRegistry); ok {
		for _, provider := range registry.MemoryContextProviders() {
			if provider != nil {
				providers = append(providers, provider)
			}
		}
	} else if provider, ok := host.(agentsdk.MemoryContextProvider); ok {
		providers = append(providers, provider)
	}
	return providers
}

func (coordinator *taskMemoryCoordinator) SubmitCandidates(ctx context.Context, run agentmodel.AgentTaskRun, authorization modulehost.TaskAuthorization, candidates []agentsdk.AgentMemoryCandidate) ([]agentsdk.AgentMemoryCandidateReceipt, error) {
	_, create := effectiveMemoryPreference(authorization.Task.Memory, run.MemoryPreference)
	if !create || len(candidates) == 0 {
		return nil, nil
	}
	coordinator.mu.RLock()
	runtimeID, configured, host := coordinator.runtimeID, append([]agentsdk.MemoryContextProvider(nil), coordinator.providers...), coordinator.host
	coordinator.mu.RUnlock()
	query, err := taskMemoryQuery(authorization.Task, run.Input)
	if err != nil {
		return nil, err
	}
	request := agentsdk.AgentMemoryCandidateRequest{
		Context: agentsdk.MemoryContextRequest{
			Consumer: agentsdk.AgentMemoryConsumerTask, RuntimeID: runtimeID, TenantID: run.TenantID,
			UserID: authorization.Principal.UserID, RoleKey: authorization.Principal.RoleKey, AuthorizationRevision: authorization.Principal.AuthorizationRevision,
			ProjectID: run.MemoryPreference.ProjectID, TaskID: run.ID, RunID: run.ID,
			Query: query, Policy: authorization.Task.Memory, Preference: run.MemoryPreference,
		},
		Candidates: append([]agentsdk.AgentMemoryCandidate(nil), candidates...),
	}
	request.Context = effectiveMemoryContextRequest(request.Context)
	sinks := []agentsdk.AgentMemoryCandidateSink{}
	for _, provider := range configured {
		if sink, ok := provider.(agentsdk.AgentMemoryCandidateSink); ok {
			sinks = append(sinks, sink)
		}
	}
	if registry, ok := host.(agentsdk.MemoryContextProviderRegistry); ok {
		for _, provider := range registry.MemoryContextProviders() {
			if provider == nil {
				continue
			}
			if sink, ok := provider.(agentsdk.AgentMemoryCandidateSink); ok {
				sinks = append(sinks, sink)
			}
		}
	} else if sink, ok := host.(agentsdk.AgentMemoryCandidateSink); ok {
		sinks = append(sinks, sink)
	}
	return submitMemoryCandidatesWithHarness(ctx, request, sinks)
}

func validMemoryCandidateReceipts(receipts []agentsdk.AgentMemoryCandidateReceipt, candidateIDs map[string]bool) bool {
	seen := make(map[string]bool, len(receipts))
	for _, receipt := range receipts {
		if !candidateIDs[receipt.CandidateID] || seen[receipt.CandidateID] || len(receipt.MemoryID) > 256 || len(receipt.Revision) > 128 || len(receipt.Reason) > 512 {
			return false
		}
		seen[receipt.CandidateID] = true
		switch receipt.Disposition {
		case agentsdk.AgentMemoryCandidateDuplicate, agentsdk.AgentMemoryCandidateAutoApproved, agentsdk.AgentMemoryCandidateReviewRequired:
			if strings.TrimSpace(receipt.MemoryID) == "" || strings.TrimSpace(receipt.Revision) == "" {
				return false
			}
		case agentsdk.AgentMemoryCandidateNotSubmitted, agentsdk.AgentMemoryCandidateFailed:
			if receipt.MemoryID != "" || receipt.Revision != "" || strings.TrimSpace(receipt.Reason) == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func validateTaskMemoryCandidates(candidates []agentsdk.AgentMemoryCandidate, run agentmodel.AgentTaskRun, policy agentsdk.AgentMemoryPolicy) bool {
	if len(candidates) > 8 || policy.CandidateMode == "" || policy.CandidateMode == agentsdk.AgentMemoryCandidateDisabled {
		return len(candidates) == 0
	}
	seen := map[string]bool{}
	for _, candidate := range candidates {
		if !conversationKey(candidate.ID) || seen[candidate.ID] || !conversationText(candidate.Title, 128, true) || !conversationText(candidate.Content, 512, true) || !finiteUnit(candidate.Confidence) || len(candidate.AppliesTo) > 16 || strings.TrimSpace(candidate.Source.ProviderKey) == "" || strings.TrimSpace(candidate.Source.SourceID) == "" || len(candidate.Source.ProviderKey) > 128 || len(candidate.Source.SourceID) > 512 || len(candidate.Source.SourceRevision) > 128 || len(candidate.Source.Kind) > 128 || len(candidate.Source.URI) > 2048 || candidate.Source.CapturedAt.IsZero() {
			return false
		}
		seen[candidate.ID] = true
		for _, topic := range candidate.AppliesTo {
			if !conversationText(topic, 64, true) {
				return false
			}
		}
		if _, err := json.Marshal(candidate); err != nil {
			return false
		}
		switch candidate.Kind {
		case agentsdk.ConversationMemoryKindUserPreference:
			if run.MemoryPreference.ProjectOnly || candidate.Scope != agentsdk.ConversationMemoryScopeTenant || candidate.ScopeID != "" {
				return false
			}
		case agentsdk.ConversationMemoryKindProjectFact:
			projectScope := candidate.Scope == agentsdk.ConversationMemoryScopeProject && run.MemoryPreference.ProjectID != "" && candidate.ScopeID == run.MemoryPreference.ProjectID
			tenantScope := candidate.Scope == agentsdk.ConversationMemoryScopeTenant && candidate.ScopeID == "" && !run.MemoryPreference.ProjectOnly
			if (!projectScope && !tenantScope) || !candidate.RequiresReview {
				return false
			}
		case agentsdk.ConversationMemoryKindTaskContext:
			if candidate.Scope != agentsdk.ConversationMemoryScopeTask || candidate.ScopeID != run.ID || !candidate.RequiresReview {
				return false
			}
		default:
			return false
		}
		if policy.CandidateMode == agentsdk.AgentMemoryCandidateReview && !candidate.RequiresReview {
			return false
		}
	}
	return true
}

func boundedMemoryRankContext(parent context.Context) (context.Context, context.CancelFunc, bool) {
	timeout := 5 * time.Second
	if deadline, ok := parent.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 2*time.Second {
			return nil, func() {}, false
		}
		timeout = min(timeout, remaining-time.Second)
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	return ctx, cancel, true
}

func memoryRankKey(providerKey, memoryID, revision string) string {
	return providerKey + "\x00" + memoryID + "\x00" + revision
}

func finiteUnit(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 1
}

func memoryLexicalRelevance(item agentsdk.MemoryContextItem, query string) float64 {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return 0
	}
	haystack := strings.ToLower(item.Title + "\n" + item.Content + "\n" + strings.Join(item.AppliesTo, "\n"))
	for _, topic := range item.AppliesTo {
		topic = strings.ToLower(strings.TrimSpace(topic))
		if topic != "" && (strings.Contains(query, topic) || strings.Contains(topic, query)) {
			return 1
		}
	}
	if title := strings.ToLower(strings.TrimSpace(item.Title)); title != "" && (strings.Contains(query, title) || strings.Contains(title, query)) {
		return 0.9
	}
	words := memoryTerms(query)
	matched := 0
	for _, word := range words {
		if len([]rune(word)) >= 2 && strings.Contains(haystack, word) {
			matched++
		}
	}
	if matched > 0 {
		return min(0.8, float64(matched)/float64(max(2, len(words)))+0.2)
	}
	runes := []rune(query)
	for index := 0; index+3 <= len(runes); index++ {
		fragment := string(runes[index : index+3])
		if strings.IndexFunc(fragment, unicode.IsLetter) >= 0 && strings.Contains(haystack, fragment) {
			return 0.25
		}
	}
	return 0
}

func memoryTerms(value string) []string {
	return strings.FieldsFunc(value, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

func memoryPromptProjection(item agentsdk.MemoryContextItem) map[string]any {
	return map[string]any{
		"id": item.ID, "provider": item.ProviderKey, "revision": item.Revision, "kind": item.Kind, "scope": item.Scope,
		"title": item.Title, "content": item.Content, "applies_to": item.AppliesTo, "uncertainty": item.Uncertainty,
		"valid_from": item.ValidFrom, "valid_until": item.ValidUntil, "source": item.Source,
	}
}

func hashText(value string) string { return hashBytes([]byte(value)) }
func hashBytes(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func clamp01(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}
