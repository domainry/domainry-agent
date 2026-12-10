package application

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"testing"

	sdk "github.com/domainry/domainry-agent-sdk"
	"github.com/domainry/domainry-agent-sdk/persistence"
	"github.com/domainry/domainry-agent/internal/dataaccess"
	enterprisememory "github.com/domainry/domainry-agent/internal/enterprise/memory"
)

type modelHistorySourceGraph struct {
	privatePeerSources
	snapshots        map[string]persistence.ConversationSourceSnapshot
	reads            int
	batchReads       int
	batchItems       int
	authorityReads   int
	authorityBatches int
	authorityItems   int
	releaseReads     int
	releaseBatches   int
	releaseItems     int
	invalidatedSteps []int
	invalidatedCodes []string
	admittedSteps    []int
	memorySourceErr  error
	memoryBatchCalls int
}

func (r *modelHistorySourceGraph) ConversationSourceReleases(context.Context, sdk.ConversationRunReference, sdk.ConversationAuthority) ([]persistence.ConversationSourceRelease, error) {
	r.releaseReads++
	return nil, fmt.Errorf("single source release read must not be used")
}

func (r *modelHistorySourceGraph) ConversationSourceReleasesBatch(_ context.Context, queries []dataaccess.ConversationSourceReleaseQuery) ([]dataaccess.ConversationSourceReleaseResult, error) {
	r.releaseBatches++
	r.releaseItems += len(queries)
	results := make([]dataaccess.ConversationSourceReleaseResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
	}
	return results, nil
}

func (r *modelHistorySourceGraph) ConversationSourceAuthority(context.Context, sdk.ConversationRunReference, sdk.ConversationAuthority) (sdk.ConversationAuthority, error) {
	r.authorityReads++
	return sdk.ConversationAuthority{}, fmt.Errorf("single source authority read must not be used")
}

func (r *modelHistorySourceGraph) ConversationSourceAuthorities(_ context.Context, queries []dataaccess.ConversationSourceAuthorityQuery) ([]dataaccess.ConversationSourceAuthorityResult, error) {
	r.authorityBatches++
	r.authorityItems += len(queries)
	results := make([]dataaccess.ConversationSourceAuthorityResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
		snapshot, exists := r.snapshots[query.Reference.RunID]
		if !exists {
			results[index].Err = conversationFailure("not_found", "run_not_found")
			continue
		}
		results[index].Authority = snapshot.Authority
	}
	return results, nil
}

func (r *modelHistorySourceGraph) ConversationMemorySources(_ context.Context, queries []enterprisememory.SourceQuery) ([]enterprisememory.SourceResult, error) {
	r.memoryBatchCalls++
	results := make([]enterprisememory.SourceResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
		if r.memorySourceErr != nil {
			results[index].Err = r.memorySourceErr
			continue
		}
		revision, err := strconv.ParseInt(query.Item.Revision, 10, 64)
		if err != nil {
			results[index].Err = err
			continue
		}
		results[index].Memory = &sdk.ConversationMemory{ID: query.Item.ID, Kind: sdk.ConversationMemoryKindUserPreference, Enabled: true, Status: sdk.AgentMemoryStatusActive, Scope: sdk.ConversationMemoryScope{Kind: sdk.ConversationMemoryScopeTenant}, Revision: revision}
	}
	return results, nil
}

func (r *modelHistorySourceGraph) InvalidateConversationInput(_ context.Context, _ persistence.ConversationClaim, step int, revision int64, code string) (bool, error) {
	if revision != 1 {
		return false, fmt.Errorf("unexpected input revision %d", revision)
	}
	r.invalidatedSteps = append(r.invalidatedSteps, step)
	r.invalidatedCodes = append(r.invalidatedCodes, code)
	return true, nil
}

func (r *modelHistorySourceGraph) AdmitConversationInput(_ context.Context, _ persistence.ConversationClaim, step int, revision int64, epoch string) (bool, error) {
	if revision != 1 || epoch == "" {
		return false, fmt.Errorf("unexpected input admission revision=%d epoch=%q", revision, epoch)
	}
	r.admittedSteps = append(r.admittedSteps, step)
	return true, nil
}

func (r *modelHistorySourceGraph) ConversationSourceSnapshot(_ context.Context, ref sdk.ConversationRunReference, a sdk.ConversationAuthority) (persistence.ConversationSourceSnapshot, error) {
	r.reads++
	snapshot, exists := r.snapshots[ref.RunID]
	if !exists || snapshot.Authority != a || snapshot.Run.ConversationID != ref.ConversationID {
		return persistence.ConversationSourceSnapshot{}, conversationFailure("forbidden", "history_owner_denied")
	}
	return snapshot, nil
}

func (r *modelHistorySourceGraph) ConversationSourceSnapshots(_ context.Context, queries []dataaccess.ConversationSourceSnapshotQuery) ([]dataaccess.ConversationSourceSnapshotResult, error) {
	r.batchReads++
	r.batchItems += len(queries)
	results := make([]dataaccess.ConversationSourceSnapshotResult, len(queries))
	for index, query := range queries {
		results[index].Query = query
		snapshot, exists := r.snapshots[query.Reference.RunID]
		if !exists || snapshot.Authority != query.Authority || snapshot.Run.ConversationID != query.Reference.ConversationID {
			results[index].Err = conversationFailure("forbidden", "history_owner_denied")
			continue
		}
		results[index].Snapshot = snapshot
	}
	return results, nil
}

func modelHistorySourceFixture(count int) (*ConversationService, *modelHistorySourceGraph, *productSourceReadProbe, sdk.ConversationAuthority, []sdk.ConversationMessage) {
	a := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
	definition := sdk.ConversationToolDefinition{Key: "crm_fixture_read", Version: "1", Effect: "read"}
	host := &productSourceReadProbe{}
	repo := &modelHistorySourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{}}
	s := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: a.RuntimeID, repo: repo, sourceSnapshots: repo, options: ConversationOptions{ToolHost: host, ToolDefinitions: []sdk.ConversationToolDefinition{definition}, SourceAuthorizationBatcher: host, BeginSourceAuthorizationScope: func(ctx context.Context) (context.Context, func() error) { return ctx, func() error { return nil } }}}})
	history := []sdk.ConversationMessage{}
	sources := []sdk.ConversationRunReference{}
	for i := 0; i < count; i++ {
		runID := fmt.Sprintf("run-%d", i)
		ref := sdk.ConversationRunReference{ConversationID: "conversation", RunID: runID}
		call := persistence.ConversationToolExecution{State: "completed", Definition: definition, Call: sdk.ConversationToolCall{ID: runID, Name: definition.Key, Arguments: `{}`}, Result: &sdk.ConversationToolResult{Status: "completed", Content: []byte(`{"value":1}`)}}
		repo.snapshots[runID] = persistence.ConversationSourceSnapshot{Authority: a, Run: sdk.ConversationRun{ID: runID, ConversationID: ref.ConversationID}, Input: &sdk.ConversationModelRequest{Sources: &sdk.ConversationSources{Version: 1, Runs: append([]sdk.ConversationRunReference(nil), sources...)}}, Calls: []persistence.ConversationToolExecution{call}}
		history = append(history, sdk.ConversationMessage{Role: "user", Content: "user correction"}, sdk.ConversationMessage{Role: "assistant", Content: "saved answer", RunID: runID, ConversationID: ref.ConversationID})
		sources = append(sources, ref)
	}
	return s, repo, host, a, history
}

func TestModelHistoryReauthorizesBusinessSourcesBeforeRelease(t *testing.T) {
	const count = 12
	s, repo, host, authority, history := modelHistorySourceFixture(count)
	starts, finishes := 0, 0
	s.options.BeginSourceAuthorizationScope = func(ctx context.Context) (context.Context, func() error) {
		starts++
		return ctx, func() error { finishes++; return nil }
	}
	roots, err := s.modelHistorySources(t.Context(), history, authority, "conversation")
	if err != nil || starts != 1 || finishes != 1 || host.results != count || host.batchCalls != 1 || repo.batchReads != 1 || repo.batchItems != count || repo.reads != 0 {
		t.Fatalf("historical source checks: err=%v starts=%d finishes=%d results=%d batch_reads=%d batch_items=%d single_reads=%d", err, starts, finishes, host.results, repo.batchReads, repo.batchItems, repo.reads)
	}
	for i, message := range history {
		if message.Role == "user" && message.Content != "user correction" {
			t.Fatal("original user message changed")
		}
		if message.Role == "assistant" && (message.Content != "saved answer" || message.AccessError != "" || len(roots[i]) != 1 || roots[i][0].RunID != message.RunID) {
			t.Fatal("historical snapshot or direct trace locator changed", i)
		}
	}
	host.err = errors.New("current record permission revoked")
	if roots, err = s.modelHistorySources(t.Context(), history, authority, "conversation"); !errors.Is(err, host.err) || roots != nil || starts != 2 || finishes != 2 || host.results != count*2 || host.batchCalls != 2 || repo.batchReads != 2 || repo.batchItems != count*2 || repo.reads != 0 {
		t.Fatal("revoked source released historical assistant text", roots, err, starts, finishes, host.results, repo.batchReads, repo.batchItems, repo.reads)
	}
}

func TestModelHistorySourceFrontierUsesOneBatchForOneTenAndHundredRuns(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("runs_%d", count), func(t *testing.T) {
			s, repo, host, authority, history := modelHistorySourceFixture(count)
			roots, err := s.modelHistorySources(t.Context(), history, authority, "conversation")
			if err != nil || repo.batchReads != 1 || repo.batchItems != count || repo.reads != 0 || repo.authorityBatches != 1 || repo.authorityItems != count || repo.authorityReads != 0 || repo.releaseBatches != 0 || repo.releaseReads != 0 || host.results != count || host.batchCalls != 1 || len(roots) != len(history) {
				t.Fatalf("count=%d err=%v batch_reads=%d batch_items=%d single_reads=%d authority_batches=%d authority_items=%d authority_single=%d release_batches=%d release_single=%d authorized=%d roots=%d", count, err, repo.batchReads, repo.batchItems, repo.reads, repo.authorityBatches, repo.authorityItems, repo.authorityReads, repo.releaseBatches, repo.releaseReads, host.results, len(roots))
			}
		})
	}
}

func TestSourceFrontierPreloadsForeignPublicationMetadataAsCollections(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("foreign_%d", count), func(t *testing.T) {
			reader := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "reader", RoleKey: "reader"}
			producer := reader
			producer.UserID, producer.RoleKey = "producer", "producer"
			repo := &modelHistorySourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{}}
			refs := make([]sdk.ConversationRunReference, count)
			for index := range refs {
				refs[index] = sdk.ConversationRunReference{ConversationID: fmt.Sprintf("conversation-%03d", index), RunID: fmt.Sprintf("run-%03d", index)}
				repo.snapshots[refs[index].RunID] = persistence.ConversationSourceSnapshot{Authority: producer}
			}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: reader.RuntimeID, repo: repo, sourceAuthorities: repo}})
			if _, err := service.sourceAudit(reader).preloadPublicationMetadata(t.Context(), refs); err != nil || repo.authorityBatches != 1 || repo.authorityItems != count || repo.authorityReads != 0 || repo.releaseBatches != 1 || repo.releaseItems != count || repo.releaseReads != 0 {
				t.Fatalf("count=%d authority=%d/%d authority_single=%d release=%d/%d release_single=%d err=%v", count, repo.authorityBatches, repo.authorityItems, repo.authorityReads, repo.releaseBatches, repo.releaseItems, repo.releaseReads, err)
			}
		})
	}
}

func TestSourceAuditBatchesNewlyDiscoveredStepFrontier(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("children_%d", count), func(t *testing.T) {
			authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
			repo := &modelHistorySourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{}}
			root := sdk.ConversationRunReference{ConversationID: "conversation", RunID: "root"}
			children := make([]sdk.ConversationRunReference, count)
			for index := range children {
				children[index] = sdk.ConversationRunReference{ConversationID: "conversation", RunID: fmt.Sprintf("child-%d", index)}
				repo.snapshots[children[index].RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: children[index].RunID, ConversationID: children[index].ConversationID}}
			}
			repo.snapshots[root.RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: root.RunID, ConversationID: root.ConversationID}, StepSources: []persistence.ConversationStepSources{{Step: 0, Sources: children}}}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repo, sourceSnapshots: repo}})
			history := []sdk.ConversationMessage{{Role: "assistant", ConversationID: root.ConversationID, RunID: root.RunID, Content: "saved answer"}}
			if _, err := service.modelHistorySources(t.Context(), history, authority, root.ConversationID); err != nil || repo.batchReads != 2 || repo.batchItems != count+1 || repo.reads != 0 {
				t.Fatalf("count=%d err=%v batch_reads=%d batch_items=%d single_reads=%d", count, err, repo.batchReads, repo.batchItems, repo.reads)
			}
		})
	}
}

func TestSourceAuditBatchesDynamicHistoryResultFrontier(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("history_results_%d", count), func(t *testing.T) {
			authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
			repo := &modelHistorySourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{}}
			root := sdk.ConversationRunReference{ConversationID: "conversation", RunID: "root"}
			page := sdk.ConversationHistorySearchResult{Complete: true}
			for index := 0; index < count; index++ {
				child := sdk.ConversationRunReference{ConversationID: root.ConversationID, RunID: fmt.Sprintf("history-child-%d", index)}
				page.Items = append(page.Items, sdk.ConversationHistoryHit{ConversationID: child.ConversationID, RunID: child.RunID, Role: "assistant"})
				repo.snapshots[child.RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: child.RunID, ConversationID: child.ConversationID}}
			}
			definition, _ := historyResultReadDefinition("history_search")
			content, err := json.Marshal(page)
			if err != nil {
				t.Fatal(err)
			}
			repo.snapshots[root.RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: root.RunID, ConversationID: root.ConversationID}, Calls: []persistence.ConversationToolExecution{{State: "completed", Definition: definition, Call: sdk.ConversationToolCall{ID: "history", Name: definition.Key, Arguments: `{"query":"saved"}`}, Result: &sdk.ConversationToolResult{Status: "completed", Content: content}}}}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repo, sourceSnapshots: repo}})
			history := []sdk.ConversationMessage{{Role: "assistant", ConversationID: root.ConversationID, RunID: root.RunID, Content: "saved answer"}}
			if _, err = service.modelHistorySources(t.Context(), history, authority, root.ConversationID); err != nil || repo.batchReads != 2 || repo.batchItems != count+1 || repo.reads != 0 {
				t.Fatalf("count=%d err=%v batch_reads=%d batch_items=%d single_reads=%d", count, err, repo.batchReads, repo.batchItems, repo.reads)
			}
		})
	}
}

func TestSourceAuditBatchesDynamicDependencyContractsPerLayer(t *testing.T) {
	for _, count := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("dependency_results_%d", count), func(t *testing.T) {
			authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
			repo := &modelHistorySourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{}}
			root := sdk.ConversationRunReference{ConversationID: "conversation", RunID: "root"}
			detail := sdk.ConversationDelegationDetail{}
			for index := 0; index < count; index++ {
				detail.Dependencies = append(detail.Dependencies, sdk.ConversationTaskDependency{ConversationDependencyInput: sdk.ConversationDependencyInput{DelegationID: fmt.Sprintf("dependency-%03d", index), AgreementRevision: 1, BriefVersion: 1}})
			}
			content, err := json.Marshal(detail)
			if err != nil {
				t.Fatal(err)
			}
			repo.snapshots[root.RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: root.RunID, ConversationID: root.ConversationID}, Calls: []persistence.ConversationToolExecution{{State: "completed", Call: sdk.ConversationToolCall{ID: "delegation", Name: "delegation_get"}, Result: &sdk.ConversationToolResult{Status: "completed", Content: content}}}}
			probe := &dependencyContractBatchProbe{}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repo, sourceSnapshots: repo, contractSources: probe}})
			if err = service.sourceAudit(authority, root.ConversationID).preloadGraph(t.Context(), []sdk.ConversationRunReference{root}); err != nil || probe.calls != 1 || len(probe.widths) != 1 || probe.widths[0] != count {
				t.Fatalf("count=%d calls=%d widths=%v err=%v", count, probe.calls, probe.widths, err)
			}
		})
	}
}

func TestSourceAuditPrefetchesBranchingGraphBreadthFirst(t *testing.T) {
	for _, width := range []int{1, 10, 100} {
		t.Run(fmt.Sprintf("width_%d", width), func(t *testing.T) {
			authority := sdk.ConversationAuthority{Known: true, RuntimeID: "runtime", TenantID: "tenant", UserID: "user", RoleKey: "reader"}
			repo := &modelHistorySourceGraph{snapshots: map[string]persistence.ConversationSourceSnapshot{}}
			root := sdk.ConversationRunReference{ConversationID: "conversation", RunID: "root"}
			children := make([]sdk.ConversationRunReference, width)
			for index := range children {
				child := sdk.ConversationRunReference{ConversationID: root.ConversationID, RunID: fmt.Sprintf("child-%d", index)}
				grandchild := sdk.ConversationRunReference{ConversationID: root.ConversationID, RunID: fmt.Sprintf("grandchild-%d", index)}
				children[index] = child
				repo.snapshots[child.RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: child.RunID, ConversationID: child.ConversationID}, StepSources: []persistence.ConversationStepSources{{Step: 0, Sources: []sdk.ConversationRunReference{grandchild}}}}
				repo.snapshots[grandchild.RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: grandchild.RunID, ConversationID: grandchild.ConversationID}}
			}
			repo.snapshots[root.RunID] = persistence.ConversationSourceSnapshot{Authority: authority, Run: sdk.ConversationRun{ID: root.RunID, ConversationID: root.ConversationID}, StepSources: []persistence.ConversationStepSources{{Step: 0, Sources: children}}}
			service := bindConversationServiceForTest(&ConversationService{conversationUseCaseState: &conversationUseCaseState{runtimeID: authority.RuntimeID, repo: repo, sourceSnapshots: repo}})
			history := []sdk.ConversationMessage{{Role: "assistant", ConversationID: root.ConversationID, RunID: root.RunID, Content: "saved answer"}}
			if _, err := service.modelHistorySources(t.Context(), history, authority, root.ConversationID); err != nil || repo.batchReads != 3 || repo.batchItems != 1+2*width || repo.reads != 0 {
				t.Fatalf("width=%d err=%v batch_reads=%d batch_items=%d single_reads=%d", width, err, repo.batchReads, repo.batchItems, repo.reads)
			}
		})
	}
}

func TestModelHistoryFinalOwnerChangeRejectsTheWholeProjection(t *testing.T) {
	s, _, _, authority, history := modelHistorySourceFixture(3)
	denied := errors.New("owner revision changed before model input release")
	s.options.BeginSourceAuthorizationScope = func(ctx context.Context) (context.Context, func() error) { return ctx, func() error { return denied } }
	roots, err := s.modelHistorySources(t.Context(), history, authority, "conversation")
	if !errors.Is(err, denied) || roots != nil {
		t.Fatal("late owner denial released model input", roots, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.modelHistorySources(ctx, history, authority, "conversation"); !errors.Is(err, context.Canceled) {
		t.Fatal("history assembly ignored cancellation", err)
	}
}

func TestFrozenModelInputRechecksSummarySourcesAtEveryBoundary(t *testing.T) {
	s, _, host, authority, _ := modelHistorySourceFixture(1)
	claim := persistence.ConversationClaim{Authority: authority, Run: sdk.ConversationRun{ID: "current-run", ConversationID: "conversation"}}
	input := sdk.ConversationModelRequest{Purpose: "reply", Sources: &sdk.ConversationSources{Version: 1, Runs: []sdk.ConversationRunReference{{ConversationID: "conversation", RunID: "run-0"}}}}
	if err := s.authorizeConversationModelInput(t.Context(), claim, input); err != nil {
		t.Fatal(err)
	}
	host.err = conversationFailure("forbidden", "tool_access_denied")
	if err := s.authorizeConversationModelInput(t.Context(), claim, input); !errors.Is(err, host.err) {
		t.Fatalf("frozen summary source bypassed current revocation: %v", err)
	}
	repo := s.repo.(*modelHistorySourceGraph)
	if len(repo.invalidatedSteps) != 1 || repo.invalidatedSteps[0] != -1 || len(repo.invalidatedCodes) != 1 || repo.invalidatedCodes[0] != "tool_access_denied" {
		t.Fatalf("revoked input was not durably invalidated: steps=%v codes=%v", repo.invalidatedSteps, repo.invalidatedCodes)
	}
}

func TestModelEffectPrepareValidatesWithoutPersistingInputAdmission(t *testing.T) {
	s, repo, _, authority, _ := modelHistorySourceFixture(1)
	claim := persistence.ConversationClaim{Authority: authority, Run: sdk.ConversationRun{ID: "current-run", ConversationID: "conversation", Attempt: 1}}
	input := sdk.ConversationModelRequest{Purpose: "reply", Sources: &sdk.ConversationSources{Version: 1, Runs: []sdk.ConversationRunReference{{ConversationID: "conversation", RunID: "run-0"}}}}
	if err := validateConversationModelInput(s.conversationContextUseCases, t.Context(), claim, input); err != nil {
		t.Fatal(err)
	}
	if len(repo.admittedSteps) != 0 {
		t.Fatalf("Effect Prepare persisted Provider release: steps=%v", repo.admittedSteps)
	}
	if err := s.authorizeConversationModelInput(t.Context(), claim, input); err != nil {
		t.Fatal(err)
	}
	if len(repo.admittedSteps) != 1 || repo.admittedSteps[0] != -1 {
		t.Fatalf("Effect Invoke did not persist exactly one Provider release: steps=%v", repo.admittedSteps)
	}
}

func TestFrozenModelInputRechecksMemorySourcesAsOneBatchAndInvalidatesOnRevocation(t *testing.T) {
	s, repo, _, authority, _ := modelHistorySourceFixture(0)
	claim := persistence.ConversationClaim{Authority: authority, Run: sdk.ConversationRun{ID: "memory-run", ConversationID: "conversation", Attempt: 1}}
	item := sdk.MemoryContextItem{
		ID: "memory-one", ProviderKey: sdk.AgentMemoryProviderPersonal, Revision: "3", Status: sdk.AgentMemoryStatusActive,
		Source: sdk.AgentMemorySource{ProviderKey: sdk.AgentMemoryProviderPersonal, SourceID: "memory-one", SourceRevision: "3"},
	}
	input := sdk.ConversationModelRequest{Purpose: "reply", MemoryContext: &sdk.MemoryContextSnapshot{ID: "snapshot", Items: []sdk.MemoryContextItem{item}}}
	if err := s.authorizeConversationModelInput(t.Context(), claim, input); err != nil || repo.memoryBatchCalls != 1 {
		t.Fatalf("current Memory snapshot rejected or not batched: calls=%d err=%v", repo.memoryBatchCalls, err)
	}
	repo.memorySourceErr = conversationFailure("forbidden", "memory_source_revoked")
	if err := s.authorizeConversationModelInput(t.Context(), claim, input); err == nil || repo.memoryBatchCalls != 2 {
		t.Fatalf("revoked Memory snapshot reached model: calls=%d err=%v", repo.memoryBatchCalls, err)
	}
	if len(repo.invalidatedSteps) != 1 || repo.invalidatedSteps[0] != -1 || repo.invalidatedCodes[0] != "memory_source_revoked" {
		t.Fatalf("revoked Memory input was not invalidated: steps=%v codes=%v", repo.invalidatedSteps, repo.invalidatedCodes)
	}
}
